package trader

// Layer-2 gate replay (R3c): re-run the pure gate decisions
// (DecideFreshness, DecideEntryPre, DecideEntryPost, DecideClose) from
// the gate inputs recorded in decision_log.gate_json and check that the
// same intent classification, reason code and order plan come out.
//
// The replay is staged exactly like the live gate: an input is only
// required from the record when evaluation actually reaches it, and an
// input recorded beyond a short-circuit point is itself a mismatch.
// Inputs the record does not carry (older records without the R3a
// entities, a guard that could not report its input) classify the
// decision input_missing; nothing is guessed or parsed back out of a
// message string.
//
// What is not re-executed: the order-row creation (the recorded result
// is used; the replay creates nothing), the working-entry resolution
// and the send itself (layer 3). For a send the gate decided on, the
// recorded intent must be one of the outcomes that send can produce;
// the client order ID is recomputed and matched against the recorded
// order list, and the order plan (side, units, limit price and wait)
// is compared with the record.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/shopspring/decimal"
)

// gateProblem is one finding of the gate replay: a missing recorded
// input, or a mismatch between the replayed gate and the record.
type gateProblem struct {
	missing bool
	detail  string
}

type recordedOrder struct {
	id      string
	settle  string
	side    string
	units   decimal.Decimal
	created bool
}

type gateDeployment struct {
	id, name, broker, symbol, timeframe, entryOrder string
	units, maxSpread                                decimal.Decimal
	enabled                                         bool
	limitWait                                       time.Duration
}

// gateReplay accumulates one decision's gate verification.
type gateReplay struct {
	sess            StrategySession
	d               DecisionRecord
	sig             strategy.Signal
	bar             strategy.Bar
	pos             *strategy.Position
	revisionDiffers bool

	gate   map[string]any
	dep    gateDeployment
	orders []recordedOrder

	problems     []gateProblem
	intentClass  string
	intentReason string
	pendingExit  string

	expected      map[string]recordedOrder
	lastCreated   string
	sectionsUsed  map[string]bool
	barTimeframe  string
	barSymbol     string
	configChecked bool
}

func (g *gateReplay) missingf(format string, args ...any) {
	g.problems = append(g.problems, gateProblem{true, fmt.Sprintf(format, args...)})
}

func (g *gateReplay) mismatchf(format string, args ...any) {
	g.problems = append(g.problems, gateProblem{false, fmt.Sprintf(format, args...)})
}

// setIntent mirrors Runner.setIntent's rank rule on the simulated intent.
func (g *gateReplay) setIntent(class, reason string) {
	if intentRank[class] > intentRank[g.intentClass] {
		g.intentClass, g.intentReason = class, reason
	}
}

func (g *gateReplay) intentFromEffects(effects []gateEffect) {
	for _, e := range effects {
		if e.Kind == effectSetIntent {
			g.setIntent(e.IntentClass, e.IntentReason)
		}
	}
}

// verifyGateReplay replays the layer-2 gate of one decision whose
// layer-1 signal already reproduced. It returns the gate class, whether
// the gate matched, and a detail string (empty on a match).
func verifyGateReplay(sess StrategySession, d DecisionRecord, sig strategy.Signal, bar strategy.Bar, pos *strategy.Position, revisionDiffers bool) (ReplayClass, bool, string) {
	g := &gateReplay{
		sess: sess, d: d, sig: sig, bar: bar, pos: pos,
		revisionDiffers: revisionDiffers,
		expected:        map[string]recordedOrder{},
		sectionsUsed:    map[string]bool{},
	}
	g.run()

	class := ReplayMatch
	var details []string
	seenMismatch := false
	for _, p := range g.problems {
		details = append(details, p.detail)
		switch {
		case p.missing && !seenMismatch:
			// A missing input found before any divergence is a gap in
			// the record. One found after the replayed gate already
			// diverged from the recorded path is a consequence of that
			// divergence (the live gate short-circuited before reading
			// it), so it does not reclassify the mismatch.
			class = ReplayInputMissing
		case !p.missing:
			seenMismatch = true
			if class == ReplayMatch && g.revisionDiffers {
				class = ReplayCodeChange
			} else if class == ReplayMatch {
				class = ReplayNondeterminism
			}
		}
	}
	return class, class == ReplayMatch, strings.Join(details, "; ")
}

func (g *gateReplay) run() {
	if g.d.Action == string(strategy.Hold) {
		// No gate record is kept for HOLD; the only gate outcomes are
		// hold itself and a strategy error (which also signals HOLD).
		if g.d.GateJSON != "" {
			g.mismatchf("HOLD decision carries a gate record")
		}
		switch g.d.IntentClass {
		case "hold", "strategy_error":
			g.intentClass, g.intentReason = g.d.IntentClass, g.d.IntentReason
		default:
			g.mismatchf("HOLD decision has intent %s/%s", g.d.IntentClass, g.d.IntentReason)
			g.intentClass, g.intentReason = g.d.IntentClass, g.d.IntentReason
		}
		return
	}

	if g.d.GateJSON == "" {
		g.missingf("gate_json is empty for a %s decision", g.d.Action)
		return
	}
	var gate map[string]any
	if err := json.Unmarshal([]byte(g.d.GateJSON), &gate); err != nil {
		g.missingf("gate_json does not parse: %v", err)
		return
	}
	g.gate = gate
	if !g.parseGateHead() {
		return
	}
	g.parseOrders()

	// Freshness (DecideFreshness), then the working-entry resolution
	// outcome, then routing into close and/or open sections.
	if g.d.IntentClass == "strategy_error" {
		dec := DecideFreshness(FreshnessInput{
			DeploymentName: g.dep.name, Action: g.sig.Action,
			StrategyErr: errors.New(g.d.IntentReason), StrategyErrReported: true,
		})
		g.intentFromEffects(dec.Effects)
		g.expectNoSectionsOrOrders("strategy error")
		g.finish()
		return
	}
	now, ok := gateTime(g.gate, "now")
	if !ok {
		g.missingf("gate now is not recorded")
		return
	}
	batchIndex, okI := gateInt(g.gate, "batch_index")
	batchCount, okC := gateInt(g.gate, "batch_count")
	maxAgeNS, okA := gateInt(g.gate, "max_signal_age_ns")
	if !okI || !okC || !okA {
		g.missingf("gate batch position or max_signal_age_ns is not recorded")
		return
	}
	barLen, err := market.Timeframe(g.barTimeframe).Duration()
	if err != nil {
		g.missingf("bar timeframe %q cannot be replayed: %v", g.barTimeframe, err)
		return
	}
	fresh := DecideFreshness(FreshnessInput{
		DeploymentName: g.dep.name, Action: g.sig.Action,
		BarOpenTime: g.d.BarTime, BarLen: barLen,
		Index: batchIndex, BatchLen: batchCount,
		MaxSignalAge: time.Duration(maxAgeNS), Now: &now,
	})
	if ageNS, ok := gateInt(g.gate, "bar_age_ns"); !ok {
		g.missingf("gate bar_age_ns is not recorded")
	} else if time.Duration(ageNS) != fresh.Age {
		g.mismatchf("bar_age_ns recorded %d, replayed %d", ageNS, int64(fresh.Age))
	}
	if recordedFresh, ok := gateBool(g.gate, "fresh"); !ok {
		g.missingf("gate fresh is not recorded")
	} else if recordedFresh != fresh.Fresh {
		g.mismatchf("fresh recorded %v, replayed %v", recordedFresh, fresh.Fresh)
	}
	if fresh.Outcome == freshnessStale {
		g.intentFromEffects(fresh.Effects)
		g.expectNoSectionsOrOrders("stale signal")
		g.finish()
		return
	}
	if fresh.Outcome != freshnessProceed {
		g.mismatchf("freshness replay outcome %d for a non-HOLD, non-error decision", fresh.Outcome)
		return
	}

	effectivePos := g.pos
	if outcome := g.checkWorking(); outcome == "error" {
		g.expectNoSectionsOrOrders("check_working error")
		g.finish()
		return
	} else if outcome == "filled" {
		// The waiting entry filled while resolving: the position the
		// gate routed on is the filled entry's, not the recorded view
		// (which was taken before the resolution).
		if side, ok := g.workingTargetSide(); ok {
			effectivePos = &strategy.Position{Side: side}
		}
	}

	tag := fmt.Sprintf("%d", g.d.BarTime.Unix())
	switch g.sig.Action {
	case strategy.Exit:
		if effectivePos == nil {
			g.setIntent("skipped", "exit_without_position")
		} else {
			g.replayClose(tag, effectivePos.Side, false)
		}
	case strategy.EnterLong, strategy.EnterShort:
		side := broker.SideBuy
		if g.sig.Action == strategy.EnterShort {
			side = broker.SideSell
		}
		switch {
		case effectivePos != nil && positionBrokerSide(effectivePos.Side) == side:
			g.setIntent("skipped", "already_holding_same_side")
		case effectivePos != nil:
			// Reversal: close first; the open section exists only if
			// the close actually filled.
			outcome := g.replayClose(tag, effectivePos.Side, true)
			switch outcome {
			case "filled":
				g.replayEntry("open", tag, side, false)
				g.replayFallback(tag, side)
			case "not_filled":
				g.setIntent("skipped", "close_did_not_happen")
			}
		default:
			g.replayEntry("open", tag, side, false)
			g.replayFallback(tag, side)
		}
	default:
		g.mismatchf("action %s is not routable", g.sig.Action)
	}
	g.finish()
}

// parseGateHead reads the gate record's head: deployment, pendingExit
// around the decision, and the bar identity from input_json.
func (g *gateReplay) parseGateHead() bool {
	depMap, ok := gateMap(g.gate["deployment"])
	if !ok {
		g.missingf("gate deployment is not recorded")
		return false
	}
	dep := gateDeployment{}
	dep.id, _ = gateString(depMap, "id")
	dep.name, _ = gateString(depMap, "name")
	dep.broker, _ = gateString(depMap, "broker")
	dep.symbol, _ = gateString(depMap, "symbol")
	dep.timeframe, _ = gateString(depMap, "timeframe")
	dep.entryOrder, _ = gateString(depMap, "entry_order")
	dep.enabled, _ = gateBool(depMap, "enabled")
	var okU, okS bool
	dep.units, okU = gateDecimal(depMap, "units")
	dep.maxSpread, okS = gateDecimal(depMap, "max_spread")
	if waitNS, ok := gateInt(depMap, "limit_wait_ns"); ok {
		dep.limitWait = time.Duration(waitNS)
	}
	if dep.id == "" || dep.broker == "" || dep.symbol == "" || !okU || !okS {
		g.missingf("gate deployment record is incomplete")
		return false
	}
	g.dep = dep
	if dep.id != g.d.DeploymentID {
		g.mismatchf("gate deployment %s != decision deployment %s", dep.id, g.d.DeploymentID)
	}
	before, okB := gateString(g.gate, "pending_exit_before")
	after, okA := gateString(g.gate, "pending_exit_after")
	if !okB || !okA {
		// R3a fields; older records cannot verify the deferral state.
		g.missingf("pending_exit_before/after are not recorded")
		return false
	}
	g.pendingExit = before
	_ = after // compared in finish, from the record again

	var input map[string]any
	if err := json.Unmarshal([]byte(g.d.InputJSON), &input); err == nil {
		if barMap, ok := gateMap(input["bar"]); ok {
			g.barTimeframe, _ = gateString(barMap, "timeframe")
			g.barSymbol, _ = gateString(barMap, "symbol")
		}
	}
	if g.barTimeframe == "" {
		g.barTimeframe = dep.timeframe
	}
	if g.barSymbol != "" && g.barSymbol != dep.symbol {
		g.mismatchf("bar symbol %s != deployment symbol %s", g.barSymbol, dep.symbol)
	}
	if g.barTimeframe != dep.timeframe {
		g.mismatchf("bar timeframe %s != deployment timeframe %s", g.barTimeframe, dep.timeframe)
	}
	return true
}

func (g *gateReplay) parseOrders() {
	raw, present := g.gate["orders"]
	if !present {
		return
	}
	list, ok := raw.([]any)
	if !ok {
		g.missingf("gate orders is not a list")
		return
	}
	for _, item := range list {
		m, ok := gateMap(item)
		if !ok {
			g.missingf("gate order entry is not an object")
			continue
		}
		o := recordedOrder{}
		o.id, _ = gateString(m, "client_order_id")
		o.settle, _ = gateString(m, "settle_type")
		o.side, _ = gateString(m, "side")
		o.units, _ = gateDecimal(m, "units")
		o.created, _ = gateBool(m, "created")
		if o.id == "" {
			g.missingf("gate order entry has no client_order_id")
			continue
		}
		g.orders = append(g.orders, o)
	}
}

func (g *gateReplay) section(name string) (map[string]any, bool) {
	m, ok := gateMap(g.gate[name])
	if ok {
		g.sectionsUsed[name] = true
	}
	return m, ok
}

func (g *gateReplay) expectNoSectionsOrOrders(what string) {
	for _, name := range []string{"close", "open", "open_fallback"} {
		if _, present := g.gate[name]; present {
			g.mismatchf("%s, but a %s gate section is recorded", what, name)
		}
	}
	if len(g.orders) > 0 {
		g.mismatchf("%s, but %d orders are recorded", what, len(g.orders))
	}
}

// checkWorking verifies the recorded working-entry resolution outcome
// and returns it. The resolution itself is layer 3 and is not
// re-executed; an error outcome must match the recorded intent.
func (g *gateReplay) checkWorking() string {
	cw, ok := gateMap(g.gate["check_working"])
	if !ok {
		g.missingf("check_working outcome is not recorded")
		return ""
	}
	workingEntry, okW := gateBool(g.gate, "working_entry")
	targetPresent, okT := gateBool(cw, "target_present")
	outcome, okO := gateString(cw, "outcome")
	if !okW || !okT || !okO {
		g.missingf("check_working record is incomplete")
		return ""
	}
	if workingEntry != targetPresent {
		g.mismatchf("working_entry recorded %v but check_working target_present %v", workingEntry, targetPresent)
	}
	switch outcome {
	case "none", "continued", "cancelled", "filled":
		if targetPresent && outcome == "none" {
			g.mismatchf("check_working outcome none with a target present")
		}
	case "error":
		msg, _ := gateString(cw, "error")
		if msg == "" {
			g.missingf("check_working error outcome has no error recorded")
		}
		g.setIntent("error", "check_working: "+msg)
	default:
		g.mismatchf("check_working outcome %q is not a known classification", outcome)
	}
	return outcome
}

func (g *gateReplay) workingTargetSide() (strategy.Side, bool) {
	cw, _ := gateMap(g.gate["check_working"])
	target, ok := gateMap(cw["target"])
	if !ok {
		g.missingf("check_working filled but its target is not recorded")
		return "", false
	}
	side, _ := gateString(target, "side")
	switch broker.Side(side) {
	case broker.SideBuy:
		return strategy.Long, true
	case broker.SideSell:
		return strategy.Short, true
	}
	g.mismatchf("check_working target side %q", side)
	return "", false
}

// acceptSendIntent checks the recorded intent against the outcomes a
// decided send can produce (layer 3, taken from the record), simulates
// it, and returns the outcome: an order_placed reason,
// "broker_rejected", or "" when an earlier order_placed intent already
// stands and this send's outcome is not visible in the final intent.
func (g *gateReplay) acceptSendIntent(what string, allowed map[string]bool) string {
	if intentRank[g.intentClass] >= intentRank["order_placed"] {
		return ""
	}
	class, reason := g.d.IntentClass, g.d.IntentReason
	switch {
	case class == "order_placed" && allowed[reason]:
		g.setIntent(class, reason)
		return reason
	case class == "rejected" && strings.HasPrefix(reason, "broker_rejected: "):
		g.setIntent(class, reason)
		return "broker_rejected"
	default:
		g.mismatchf("%s: gate decided to send but recorded intent is %s/%s", what, class, reason)
		g.setIntent(class, reason)
		return ""
	}
}

// expectOrder registers the order a section reaching order-row creation
// must have recorded, and returns the recorded create result. The
// client order ID is recomputed from deployment, bar tag and action.
func (g *gateReplay) expectOrder(section map[string]any, secName, clientOrderID, settle string, side broker.Side, units decimal.Decimal) (*createOrderFetch, bool) {
	g.expected[clientOrderID] = recordedOrder{id: clientOrderID, settle: settle, side: string(side), units: units}
	for _, o := range g.orders {
		if o.id != clientOrderID {
			continue
		}
		if o.settle != settle || o.side != string(side) || !o.units.Equal(units) {
			g.mismatchf("%s order %s recorded as %s %s %s, replayed plan is %s %s %s",
				secName, o.id, o.settle, o.side, o.units, settle, side, units)
		}
		if o.created {
			g.lastCreated = o.id
		}
		if _, present := section["create_order_error"]; present {
			g.mismatchf("%s: create_order_error recorded beside a recorded order row", secName)
		}
		return &createOrderFetch{Created: o.created}, true
	}
	if msg, present := gateString(section, "create_order_error"); present {
		return &createOrderFetch{Err: errors.New(msg)}, true
	}
	g.missingf("%s: order %s is not in the recorded order list and no create_order_error is recorded", secName, clientOrderID)
	return nil, false
}

// replayClose replays one close section. It returns the close outcome
// for routing: "filled" (position gone), "not_filled" (returned
// without error, position remains), or "error" / a send outcome that
// returned an error to the caller, so no open follows.
func (g *gateReplay) replayClose(tag string, posSide strategy.Side, reversal bool) string {
	sec, ok := g.section("close")
	if !ok {
		g.missingf("close gate section is not recorded")
		return "error"
	}
	reason, _ := gateString(sec, "reason")
	if reason == "" {
		g.missingf("close reason is not recorded")
	}
	posMap, ok := gateMap(sec["position"])
	if !ok {
		g.missingf("close position entity is not recorded")
		return "error"
	}
	posBrokerSide, _ := gateString(posMap, "side")
	posUnits, okU := gateDecimal(posMap, "units")
	if !okU || posBrokerSide == "" {
		g.missingf("close position side/units are not recorded")
		return "error"
	}
	if broker.Side(posBrokerSide) != positionBrokerSide(posSide) {
		g.mismatchf("close position side %s does not match the routed position %s", posBrokerSide, posSide)
	}
	if sym, _ := gateString(posMap, "symbol"); sym != "" && sym != g.dep.symbol {
		g.mismatchf("close position symbol %s != deployment symbol %s", sym, g.dep.symbol)
	}

	clientOrderID := fmt.Sprintf("%s-%s-close", deploymentKey(g.dep.id), tag)
	in := CloseInput{
		DeploymentName: g.dep.name, Reason: reason,
		PendingExitBefore: g.pendingExit,
		PositionSide:      broker.Side(posBrokerSide), PositionUnits: posUnits,
		ClientOrderID: clientOrderID,
	}
	fetched := map[gateNeed]bool{}
	var dec CloseDecision
	for {
		dec = DecideClose(in)
		if dec.Need == needNone {
			break
		}
		fetched[dec.Need] = true
		switch dec.Need {
		case needQuote:
			q, ok := g.quoteFetch(sec, "close")
			if !ok {
				return "error"
			}
			in.Quote = q
		case needCancelStop:
			if stillOpen, ok := gateBool(sec, "position_still_open"); ok {
				in.CancelStop = &cancelStopFetch{StillOpen: stillOpen}
			} else if msg, present := gateString(sec, "cancel_stop_error"); present {
				in.CancelStop = &cancelStopFetch{Err: errors.New(msg)}
			} else {
				g.missingf("close: neither position_still_open nor cancel_stop_error is recorded")
				return "error"
			}
		case needCreateOrder:
			create, ok := g.expectOrder(sec, "close", clientOrderID, "close", dec.Plan.Side, posUnits)
			if !ok {
				return "error"
			}
			in.Create = create
		default:
			g.mismatchf("close gate asked for unexpected input %s", dec.Need)
			return "error"
		}
	}
	g.absentKeys(sec, "close", fetched[needCancelStop], "position_still_open", "cancel_stop_error")
	g.absentKeys(sec, "close", fetched[needCreateOrder], "create_order_error")
	g.intentFromEffects(dec.Effects)

	if dec.Err != nil {
		// Quote, cancel-stop or create failure: the poll records the
		// error as the intent (unless an earlier intent outranks it).
		g.setIntent("error", dec.Err.Error())
		if fetched[needCancelStop] && in.CancelStop != nil && in.CancelStop.Err != nil {
			g.pendingExit = reason
		}
		return "error"
	}
	if !dec.Proceed {
		if g.intentReason == "market_closed_deferred" {
			g.pendingExit = reason
		}
		return "not_filled"
	}
	// The gate decided to send the close. In a reversal, a recorded
	// open section proves the close filled; otherwise the outcome is
	// the recorded intent.
	if reversal {
		if _, hasOpen := g.gate["open"]; hasOpen {
			g.setIntent("order_placed", "filled")
			g.pendingExit = ""
			return "filled"
		}
	}
	outcome := g.acceptSendIntent("close", map[string]bool{
		"filled": true, "partial_fill": true, "outcome_unknown": true,
	})
	switch outcome {
	case "filled", "partial_fill", "outcome_unknown":
		g.pendingExit = ""
	case "broker_rejected":
		g.pendingExit = reason
	}
	if outcome == "" {
		outcome = "error"
	}
	return outcome
}

// replayFallback replays an open_fallback section when one is recorded
// in this decision, after the open section. A fallback that happens on
// a later tick is outside any bar decision's gate record, so its
// absence here is not a finding.
func (g *gateReplay) replayFallback(tag string, side broker.Side) {
	if _, present := g.gate["open_fallback"]; !present {
		return
	}
	g.replayEntry("open_fallback", tag+"m", side, true)
}

// replayEntry replays one open (or open_fallback) section through
// DecideEntryPre and DecideEntryPost, staged on the recorded inputs.
func (g *gateReplay) replayEntry(secName, tag string, side broker.Side, atMarket bool) {
	sec, ok := g.section(secName)
	if !ok {
		g.missingf("%s gate section is not recorded", secName)
		return
	}
	if recordedSide, _ := gateString(sec, "side"); recordedSide != string(side) {
		g.mismatchf("%s side recorded %q, routed side %s", secName, recordedSide, side)
	}
	stopDistance, okStop := gateFloat(sec, "stop_distance")
	if !okStop {
		g.missingf("%s stop_distance is not recorded", secName)
		return
	}
	wantStop := g.bar.Close - g.sig.StopLoss
	if side == broker.SideSell {
		wantStop = g.sig.StopLoss - g.bar.Close
	}
	if math.Float64bits(stopDistance) != math.Float64bits(wantStop) {
		g.mismatchf("%s stop_distance recorded %v, recomputed %v from bar close and stop_loss", secName, stopDistance, wantStop)
	}
	if recordedAtMarket, ok := gateBool(sec, "at_market"); !ok {
		g.missingf("%s at_market is not recorded", secName)
	} else if recordedAtMarket != atMarket {
		g.mismatchf("%s at_market recorded %v, expected %v", secName, recordedAtMarket, atMarket)
	}
	if recordedEnabled, ok := gateBool(sec, "deployment_enabled"); !ok {
		g.missingf("%s deployment_enabled is not recorded", secName)
	} else if recordedEnabled != g.dep.enabled {
		g.mismatchf("%s deployment_enabled recorded %v, deployment record says %v", secName, recordedEnabled, g.dep.enabled)
	}

	preIn := EntryPreInput{
		DeploymentName: g.dep.name, Enabled: g.dep.enabled, Side: side,
		StopDistance: stopDistance, Broker: g.dep.broker,
		Units: g.dep.units, MaxSpread: g.dep.maxSpread,
	}
	fetched := map[gateNeed]bool{}
	var pre EntryPreDecision
	for {
		pre = DecideEntryPre(preIn)
		if pre.Need == needNone {
			break
		}
		fetched[pre.Need] = true
		switch pre.Need {
		case needPaperTrades:
			if n, ok := gateInt(sec, "paper_trades"); ok {
				preIn.PaperTrades = &paperTradesFetch{Count: n}
			} else if msg, present := gateString(sec, "paper_trades_error"); present {
				preIn.PaperTrades = &paperTradesFetch{Err: errors.New(msg)}
			} else {
				g.missingf("%s: neither paper_trades nor paper_trades_error is recorded", secName)
				return
			}
		case needGuard:
			preIn.Guard = g.guardVerdict(sec, secName)
		case needUnresolved:
			preIn.Unresolved = g.unresolvedVerdict(sec, secName)
		case needLive:
			live, ok := g.liveVerdict(sec, secName)
			if !ok {
				return
			}
			preIn.Live = live
		case needQuote:
			q, ok := g.quoteFetch(sec, secName)
			if !ok {
				return
			}
			preIn.Quote = q
		default:
			g.mismatchf("%s gate asked for unexpected input %s", secName, pre.Need)
			return
		}
	}
	g.absentKeys(sec, secName, fetched[needPaperTrades], "paper_trades", "paper_trades_error", "paper_trades_error_kind")
	g.absentKeys(sec, secName, fetched[needGuard], "guard_input", "guard_allowed", "guard_reason")
	g.absentKeys(sec, secName, fetched[needUnresolved], "unresolved_input", "unresolved_blocked", "unresolved_reason")
	g.absentKeys(sec, secName, fetched[needLive], "live_min_paper_trades", "live_check", "live_paper_trades", "live_check_error", "live_check_error_kind")
	g.absentKeys(sec, secName, fetched[needQuote], "quote", "quote_error", "quote_error_kind")
	if pre.RecordUnits {
		if units, ok := gateDecimal(sec, "units"); !ok {
			g.missingf("%s units is not recorded", secName)
		} else if !units.Equal(g.dep.units) {
			g.mismatchf("%s units recorded %s, deployment units %s", secName, units, g.dep.units)
		}
		if hardMax, ok := gateInt(sec, "hard_max_live_units"); !ok {
			g.missingf("%s hard_max_live_units is not recorded", secName)
		} else if hardMax != HardMaxLiveUnits {
			g.mismatchf("%s hard_max_live_units recorded %d, code constant %d", secName, hardMax, HardMaxLiveUnits)
		}
	} else {
		g.absentKeys(sec, secName, false, "units", "hard_max_live_units")
	}
	if pre.RecordSpread {
		if spread, ok := gateDecimal(sec, "spread"); !ok {
			g.missingf("%s spread is not recorded", secName)
		} else if !spread.Equal(pre.Plan.Spread) {
			g.mismatchf("%s spread recorded %s, recomputed %s from the quote", secName, spread, pre.Plan.Spread)
		}
		if maxSpread, ok := gateDecimal(sec, "max_spread"); !ok {
			g.missingf("%s max_spread is not recorded", secName)
		} else if !maxSpread.Equal(g.dep.maxSpread) {
			g.mismatchf("%s max_spread recorded %s, deployment max_spread %s", secName, maxSpread, g.dep.maxSpread)
		}
	} else {
		g.absentKeys(sec, secName, false, "spread", "max_spread")
	}
	g.intentFromEffects(pre.Effects)
	if pre.Err != nil {
		g.setIntent("error", pre.Err.Error())
		g.absentKeys(sec, secName, false, "risk", "assets_error", "exposure_error", "entry_order", "limit_price", "limit_wait_ns", "create_order_error")
		return
	}
	if !pre.Proceed {
		g.absentKeys(sec, secName, false, "risk", "assets_error", "exposure_error", "entry_order", "limit_price", "limit_wait_ns", "create_order_error")
		return
	}

	clientOrderID := fmt.Sprintf("%s-%s-open", deploymentKey(g.dep.id), tag)
	postIn := EntryPostInput{
		DeploymentName: g.dep.name, ClientOrderID: clientOrderID,
		Side: side, Units: g.dep.units, Symbol: g.dep.symbol,
		Price: pre.Plan.Price, Tick: pre.Plan.Tick, StopDistance: stopDistance,
		EntryOrder: g.dep.entryOrder, AtMarket: atMarket, LimitWait: g.dep.limitWait,
	}
	fetchedRisk := false
	var post EntryPostDecision
	for {
		post = DecideEntryPost(postIn)
		if post.Need == needNone {
			break
		}
		switch post.Need {
		case needCreateOrder:
			create, ok := g.expectOrder(sec, secName, clientOrderID, "open", side, g.dep.units)
			if !ok {
				return
			}
			postIn.Create = create
		case needRiskInputs:
			fetchedRisk = true
			inputs, ok := g.riskInputs(sec, secName, pre.Plan.Price)
			if !ok {
				return
			}
			postIn.RiskInputs = inputs.riskInputsFetch
			postIn.Leverage, postIn.MarginBuffer = inputs.leverage, inputs.marginBuffer
			postIn.AccountLimits, postIn.GlobalLimits = inputs.accountLimits, inputs.globalLimits
		default:
			g.mismatchf("%s gate asked for unexpected input %s", secName, post.Need)
			return
		}
	}
	if !fetchedRisk {
		g.absentKeys(sec, secName, false, "risk", "assets_error", "exposure_error")
	}
	g.intentFromEffects(post.Effects)
	if post.Err != nil {
		g.setIntent("error", post.Err.Error())
		g.absentKeys(sec, secName, false, "entry_order", "limit_price", "limit_wait_ns")
		return
	}
	if !post.Proceed {
		g.absentKeys(sec, secName, false, "entry_order", "limit_price", "limit_wait_ns")
		return
	}
	if post.Plan.Limit {
		if entryOrder, _ := gateString(sec, "entry_order"); entryOrder != EntryLimit {
			g.mismatchf("%s: gate decided a limit entry but entry_order recorded %q", secName, entryOrder)
		}
		if limitPrice, ok := gateDecimal(sec, "limit_price"); !ok {
			g.missingf("%s limit_price is not recorded", secName)
		} else if !limitPrice.Equal(post.Plan.LimitPrice) {
			g.mismatchf("%s limit_price recorded %s, replayed plan %s", secName, limitPrice, post.Plan.LimitPrice)
		}
		if waitNS, ok := gateInt(sec, "limit_wait_ns"); !ok {
			g.missingf("%s limit_wait_ns is not recorded", secName)
		} else if time.Duration(waitNS) != post.Plan.Wait {
			g.mismatchf("%s limit_wait_ns recorded %d, replayed plan %d", secName, waitNS, int64(post.Plan.Wait))
		}
		g.acceptSendIntent(secName+" limit entry", map[string]bool{
			"limit_working": true, "filled": true, "outcome_unknown": true,
		})
		return
	}
	g.absentKeys(sec, secName, false, "entry_order", "limit_price", "limit_wait_ns")
	g.acceptSendIntent(secName+" market entry", map[string]bool{
		"filled": true, "partial_fill": true, "outcome_unknown": true,
	})
}

// guardVerdict re-runs decideGuard from the recorded guard input
// entity and cross-checks the recorded verdict. A guard that could not
// report its input leaves the verdict unverifiable: input_missing, but
// the recorded verdict still drives the rest of the replay.
func (g *gateReplay) guardVerdict(sec map[string]any, secName string) *verdictFetch {
	recordedAllowed, hasAllowed := gateBool(sec, "guard_allowed")
	recordedReason, _ := gateString(sec, "guard_reason")
	gi, ok := gateMap(sec["guard_input"])
	if !ok {
		g.missingf("%s guard_input is not recorded", secName)
		return &verdictFetch{Allowed: recordedAllowed, Reason: recordedReason}
	}
	if detail, _ := gateBool(gi, "detail_available"); !detail {
		g.missingf("%s guard input detail is not recorded (guard could not report it)", secName)
		return &verdictFetch{Allowed: recordedAllowed, Reason: recordedReason}
	}
	in := guardInput{}
	in.EnvActive, _ = gateBool(gi, "env_active")
	in.SwitchesRead, _ = gateBool(gi, "switches_read")
	if msg, present := gateString(gi, "read_error"); present {
		in.ReadErr = errors.New(msg)
	}
	if list, ok := gi["switches"].([]any); ok {
		for _, item := range list {
			m, ok := gateMap(item)
			if !ok {
				continue
			}
			k := KillSwitch{}
			k.Scope, _ = gateString(m, "scope")
			k.Active, _ = gateBool(m, "active")
			k.ClosePositions, _ = gateBool(m, "close_positions")
			k.Reason, _ = gateString(m, "reason")
			in.Switches = append(in.Switches, k)
		}
	}
	allowed, reason := decideGuard(in, g.dep.broker)
	if !hasAllowed {
		g.missingf("%s guard_allowed is not recorded", secName)
	} else if allowed != recordedAllowed || reason != recordedReason {
		g.mismatchf("%s guard verdict recorded allowed=%v reason=%q, replayed allowed=%v reason=%q",
			secName, recordedAllowed, recordedReason, allowed, reason)
	}
	return &verdictFetch{Allowed: allowed, Reason: reason}
}

// unresolvedVerdict re-runs decideUnresolved from the recorded
// unresolved-order input (count and first order) and cross-checks the
// recorded verdict.
func (g *gateReplay) unresolvedVerdict(sec map[string]any, secName string) *verdictFetch {
	recordedBlocked, hasBlocked := gateBool(sec, "unresolved_blocked")
	recordedReason, _ := gateString(sec, "unresolved_reason")
	ui, ok := gateMap(sec["unresolved_input"])
	if !ok {
		g.missingf("%s unresolved_input is not recorded", secName)
		return &verdictFetch{Allowed: !recordedBlocked, Reason: recordedReason}
	}
	count, _ := gateInt(ui, "count")
	var readErr error
	if msg, present := gateString(ui, "read_error"); present {
		readErr = errors.New(msg)
	}
	orders := make([]UnresolvedOrder, 0, count)
	if count > 0 {
		first, ok := gateMap(ui["first"])
		if !ok {
			g.missingf("%s unresolved_input count is %d but the first order is not recorded", secName, count)
			return &verdictFetch{Allowed: !recordedBlocked, Reason: recordedReason}
		}
		o := UnresolvedOrder{}
		o.ClientOrderID, _ = gateString(first, "client_order_id")
		o.SettleType, _ = gateString(first, "settle_type")
		if side, _ := gateString(first, "side"); side != "" {
			o.Side = broker.Side(side)
		}
		o.Symbol, _ = gateString(first, "symbol")
		o.Status, _ = gateString(first, "status")
		orders = append(orders, o)
		for len(orders) < count {
			orders = append(orders, UnresolvedOrder{})
		}
	}
	blocked, reason := decideUnresolved(orders, readErr)
	if !hasBlocked {
		g.missingf("%s unresolved_blocked is not recorded", secName)
	} else if blocked != recordedBlocked || reason != recordedReason {
		g.mismatchf("%s unresolved verdict recorded blocked=%v reason=%q, replayed blocked=%v reason=%q",
			secName, recordedBlocked, recordedReason, blocked, reason)
	}
	return &verdictFetch{Allowed: !blocked, Reason: reason}
}

// liveVerdict re-runs decideLiveAllowed from the recorded live-check
// inputs.
func (g *gateReplay) liveVerdict(sec map[string]any, secName string) (*verdictFetch, bool) {
	need, ok := gateInt(sec, "live_min_paper_trades")
	if !ok {
		g.missingf("%s live_min_paper_trades is not recorded", secName)
		return nil, false
	}
	if check, _ := gateString(sec, "live_check"); check == "not_applicable" {
		if liveCheckApplicable(g.dep.broker, need) {
			g.mismatchf("%s live_check recorded not_applicable but broker %s with need %d applies", secName, g.dep.broker, need)
		}
		g.absentKeys(sec, secName, false, "live_paper_trades", "live_check_error")
		allowed, reason := decideLiveAllowed(g.dep.broker, need, g.sess.StrategyVersionID, g.dep.symbol, 0, nil)
		return &verdictFetch{Allowed: allowed, Reason: reason}, true
	}
	if !liveCheckApplicable(g.dep.broker, need) {
		g.mismatchf("%s live check inputs recorded but the check does not apply (broker %s, need %d)", secName, g.dep.broker, need)
	}
	if n, ok := gateInt(sec, "live_paper_trades"); ok {
		allowed, reason := decideLiveAllowed(g.dep.broker, need, g.sess.StrategyVersionID, g.dep.symbol, n, nil)
		return &verdictFetch{Allowed: allowed, Reason: reason}, true
	}
	if msg, present := gateString(sec, "live_check_error"); present {
		allowed, reason := decideLiveAllowed(g.dep.broker, need, g.sess.StrategyVersionID, g.dep.symbol, 0, errors.New(msg))
		return &verdictFetch{Allowed: allowed, Reason: reason}, true
	}
	g.missingf("%s: neither live_check, live_paper_trades nor live_check_error is recorded", secName)
	return nil, false
}

// quoteFetch reads a recorded quote or quote error.
func (g *gateReplay) quoteFetch(sec map[string]any, secName string) (*quoteFetch, bool) {
	if q, ok := gateMap(sec["quote"]); ok {
		bid, okB := gateDecimal(q, "bid")
		ask, okA := gateDecimal(q, "ask")
		status, _ := gateString(q, "status")
		if !okB || !okA || status == "" {
			g.missingf("%s quote record is incomplete", secName)
			return nil, false
		}
		tick := market.Tick{
			Key: market.InstrumentKey{Broker: g.dep.broker, Symbol: g.dep.symbol},
			Bid: bid, Ask: ask, Status: market.MarketStatus(status),
		}
		if at, ok := gateTime(q, "time"); ok {
			tick.Time = at
		}
		if _, present := sec["quote_error"]; present {
			g.mismatchf("%s: quote and quote_error are both recorded", secName)
		}
		return &quoteFetch{Tick: tick}, true
	}
	if msg, present := gateString(sec, "quote_error"); present {
		return &quoteFetch{Err: errors.New(msg)}, true
	}
	g.missingf("%s: neither quote nor quote_error is recorded", secName)
	return nil, false
}

type riskReplayInputs struct {
	*riskInputsFetch
	leverage, marginBuffer      float64
	accountLimits, globalLimits risk.Limits
}

// riskInputs reads the recorded risk snapshot (or its read error) and
// cross-checks price and limits against the plan and session config.
func (g *gateReplay) riskInputs(sec map[string]any, secName string, planPrice decimal.Decimal) (*riskReplayInputs, bool) {
	if msg, present := gateString(sec, "assets_error"); present {
		return &riskReplayInputs{riskInputsFetch: &riskInputsFetch{Err: fmt.Errorf("assets: %s", msg)}}, true
	}
	if msg, present := gateString(sec, "exposure_error"); present {
		return &riskReplayInputs{riskInputsFetch: &riskInputsFetch{Err: fmt.Errorf("exposure: %s", msg)}}, true
	}
	rm, ok := gateMap(sec["risk"])
	if !ok {
		g.missingf("%s: neither risk snapshot nor assets_error/exposure_error is recorded", secName)
		return nil, false
	}
	out := &riskReplayInputs{riskInputsFetch: &riskInputsFetch{}}
	if price, ok := gateDecimal(rm, "price"); !ok {
		g.missingf("%s risk price is not recorded", secName)
	} else if !price.Equal(planPrice) {
		g.mismatchf("%s risk price recorded %s, gate plan price %s", secName, price, planPrice)
	}
	margin, okM := gateDecimal(rm, "available_margin")
	if !okM {
		g.missingf("%s risk available_margin is not recorded", secName)
		return nil, false
	}
	out.Assets = broker.Assets{AvailableMargin: margin}
	if equity, ok := gateDecimal(rm, "equity"); ok {
		out.Assets.Equity = equity
	}
	var okA, okG bool
	out.Account, okA = gateExposure(rm["account_exposure"])
	out.Global, okG = gateExposure(rm["global_exposure"])
	out.accountLimits, _ = gateLimits(rm["account_limits"])
	out.globalLimits, _ = gateLimits(rm["global_limits"])
	out.leverage, _ = gateFloat(rm, "leverage")
	out.marginBuffer, _ = gateFloat(rm, "margin_buffer")
	if !okA || !okG {
		g.missingf("%s risk exposure is not recorded", secName)
		return nil, false
	}
	g.checkRiskAgainstConfig(secName, out)
	return out, true
}

// checkRiskAgainstConfig compares the recorded risk limits with the
// session configuration, once per decision.
func (g *gateReplay) checkRiskAgainstConfig(secName string, in *riskReplayInputs) {
	if g.configChecked {
		return
	}
	g.configChecked = true
	var cfg map[string]any
	if err := json.Unmarshal([]byte(g.sess.ConfigJSON), &cfg); err != nil {
		return // config integrity is layer 1's hash check
	}
	traderCfg, ok := gateMap(cfg["trader"])
	if !ok {
		return
	}
	accountLimits, okA := gateLimits(traderCfg["account_limits"])
	globalLimits, okG := gateLimits(traderCfg["global_limits"])
	leverage, okL := gateFloat(traderCfg, "leverage")
	marginBuffer, okM := gateFloat(traderCfg, "margin_buffer")
	if okA && accountLimits != in.accountLimits {
		g.mismatchf("%s risk account_limits differ from the session config", secName)
	}
	if okG && globalLimits != in.globalLimits {
		g.mismatchf("%s risk global_limits differ from the session config", secName)
	}
	if okL && math.Float64bits(leverage) != math.Float64bits(in.leverage) {
		g.mismatchf("%s risk leverage recorded %v, session config %v", secName, in.leverage, leverage)
	}
	if okM && math.Float64bits(marginBuffer) != math.Float64bits(in.marginBuffer) {
		g.mismatchf("%s risk margin_buffer recorded %v, session config %v", secName, in.marginBuffer, marginBuffer)
	}
}

// absentKeys flags inputs recorded beyond the point evaluation reached
// (short-circuit order is part of the specification), unless reached.
func (g *gateReplay) absentKeys(sec map[string]any, secName string, reached bool, keys ...string) {
	if reached {
		return
	}
	for _, key := range keys {
		if _, present := sec[key]; present {
			g.mismatchf("%s: %s is recorded but the gate stopped before reading it", secName, key)
		}
	}
}

// finish runs the whole-decision comparisons: unexpected sections,
// recorded orders against the replayed plan, the last created order,
// pendingExit after, and the final intent classification.
func (g *gateReplay) finish() {
	for _, name := range []string{"close", "open", "open_fallback"} {
		if _, present := g.gate[name]; present && !g.sectionsUsed[name] {
			g.mismatchf("%s gate section is recorded but the replayed gate never reaches it", name)
		}
	}
	seen := map[string]bool{}
	for _, o := range g.orders {
		if seen[o.id] {
			g.mismatchf("order %s is recorded twice", o.id)
		}
		seen[o.id] = true
		if _, ok := g.expected[o.id]; !ok {
			g.mismatchf("recorded order %s (%s %s %s) was not decided by the replayed gate", o.id, o.settle, o.side, o.units)
		}
	}
	if g.d.ClientOrderID != g.lastCreated {
		g.mismatchf("client_order_id recorded %q, last order the replayed gate created %q", g.d.ClientOrderID, g.lastCreated)
	}
	if after, ok := gateString(g.gate, "pending_exit_after"); ok && after != g.pendingExit {
		g.mismatchf("pending_exit_after recorded %q, replayed %q", after, g.pendingExit)
	}
	if g.intentClass != g.d.IntentClass || g.intentReason != g.d.IntentReason {
		g.mismatchf("intent recorded %s/%s, replayed gate gives %s/%s",
			g.d.IntentClass, g.d.IntentReason, g.intentClass, g.intentReason)
	}
}

func positionBrokerSide(side strategy.Side) broker.Side {
	if side == strategy.Short {
		return broker.SideSell
	}
	return broker.SideBuy
}

// --- canonical record parsing helpers --------------------------------------

func gateMap(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func gateString(m map[string]any, key string) (string, bool) {
	s, ok := m[key].(string)
	return s, ok
}

func gateBool(m map[string]any, key string) (bool, bool) {
	b, ok := m[key].(bool)
	return b, ok
}

func gateInt(m map[string]any, key string) (int, bool) {
	f, ok := m[key].(float64)
	if !ok || f != math.Trunc(f) {
		return 0, false
	}
	return int(f), true
}

func gateDecimal(m map[string]any, key string) (decimal.Decimal, bool) {
	s, ok := m[key].(string)
	if !ok {
		return decimal.Decimal{}, false
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Decimal{}, false
	}
	return d, true
}

func gateFloat(m map[string]any, key string) (float64, bool) {
	f, err := parseCanonFloat(m[key])
	if err != nil {
		return 0, false
	}
	return f, true
}

func gateTime(m map[string]any, key string) (time.Time, bool) {
	t, err := parseCanonTime(m[key])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func gateExposure(v any) (risk.Exposure, bool) {
	m, ok := gateMap(v)
	if !ok {
		return risk.Exposure{}, false
	}
	out := risk.Exposure{}
	out.OpenPositions, _ = gateInt(m, "open_positions")
	var okD, okW bool
	out.DailyPnLJPY, okD = gateFloat(m, "daily_pnl_jpy")
	out.WeeklyPnLJPY, okW = gateFloat(m, "weekly_pnl_jpy")
	return out, okD && okW
}

func gateLimits(v any) (risk.Limits, bool) {
	m, ok := gateMap(v)
	if !ok {
		return risk.Limits{}, false
	}
	out := risk.Limits{}
	var okU, okD, okW bool
	out.MaxUnitsPerPosition, okU = gateFloat(m, "max_units_per_position")
	out.MaxOpenPositions, _ = gateInt(m, "max_open_positions")
	out.MaxDailyLossJPY, okD = gateFloat(m, "max_daily_loss_jpy")
	out.MaxWeeklyLossJPY, okW = gateFloat(m, "max_weekly_loss_jpy")
	return out, okU && okD && okW
}
