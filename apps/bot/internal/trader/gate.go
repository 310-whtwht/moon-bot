package trader

// Layer-2 gate decisions as pure functions (replay R3b).
//
// The gate order and its short-circuit positions are the specification:
// the quote is read only after the guard, unresolved-order, stop-distance,
// hard-cap and live checks pass; assets and exposure are read only after
// the order row is created, and not at all when the row already exists.
// To keep those fetch timings exactly, a decision function never asks for
// all inputs up front. Fetched inputs are pointers (nil = not fetched
// yet); when evaluation reaches an input that is still nil, the decision
// returns that input as Need, the caller fetches only it (with the same
// gate recording as before) and re-decides. Side effects are returned as
// data (gateEffect list) and executed by the caller in the same order
// they used to fire inline. Reason codes are the R0 vocabulary, unchanged.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/paper"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/shopspring/decimal"
)

// gateNeed names the next input a staged decision is waiting for.
type gateNeed int

const (
	needNone gateNeed = iota
	needNow
	needPaperTrades
	needGuard
	needUnresolved
	needLive
	needQuote
	needCreateOrder
	needRiskInputs
	needCancelStop
)

func (n gateNeed) String() string {
	switch n {
	case needNone:
		return "none"
	case needNow:
		return "now"
	case needPaperTrades:
		return "paper_trades"
	case needGuard:
		return "guard"
	case needUnresolved:
		return "unresolved"
	case needLive:
		return "live"
	case needQuote:
		return "quote"
	case needCreateOrder:
		return "create_order"
	case needRiskInputs:
		return "risk_inputs"
	case needCancelStop:
		return "cancel_stop"
	}
	return "unknown"
}

// gateEffect is one side effect a decision asks the caller to perform, in
// list order. notify also notes and logs (see Runner.notify), so a notify
// effect is never paired with a separate note for the same message.
type gateEffectKind int

const (
	effectNotify gateEffectKind = iota
	effectNote
	effectLog
	effectSetIntent
	effectSetPendingExit
	effectRememberStrategyErr
	effectGateError
	effectMarkOrderRejected
)

type gateEffect struct {
	Kind gateEffectKind
	// notify / note
	NoteKind string
	Message  string
	// log: the full line, deployment name included
	LogMessage string
	// setIntent
	IntentClass  string
	IntentReason string
	// setPendingExit
	PendingExit string
	// rememberStrategyErr
	StrategyErr string
	// gateError
	GateErrorKey      string
	GateErrorFallback string
	Err               error
	// markOrderRejected: ReturnError makes the caller return the mark's
	// own error (risk rejection), otherwise it is ignored (risk read
	// failure), matching the previous inline code.
	MarkRejectedReason string
	ReturnMarkError    bool
}

func notifyEffect(kind, msg string) gateEffect {
	return gateEffect{Kind: effectNotify, NoteKind: kind, Message: msg}
}

func noteEffect(kind, msg string) gateEffect {
	return gateEffect{Kind: effectNote, NoteKind: kind, Message: msg}
}

func logEffect(msg string) gateEffect {
	return gateEffect{Kind: effectLog, LogMessage: msg}
}

func intentEffect(class, reason string) gateEffect {
	return gateEffect{Kind: effectSetIntent, IntentClass: class, IntentReason: reason}
}

// runGateEffects executes a decision's effects in order. It returns the
// MarkOrderRejected error only where the decision asked for it.
func (r *Runner) runGateEffects(ctx context.Context, clientOrderID string, effects []gateEffect) error {
	for _, e := range effects {
		switch e.Kind {
		case effectNotify:
			r.notify(e.NoteKind, e.Message)
		case effectNote:
			r.note(e.NoteKind, e.Message)
		case effectLog:
			r.logf("%s", e.LogMessage)
		case effectSetIntent:
			r.setIntent(e.IntentClass, e.IntentReason)
		case effectSetPendingExit:
			r.pendingExit = e.PendingExit
		case effectRememberStrategyErr:
			r.strategyErr = e.StrategyErr
		case effectGateError:
			r.gateError(e.GateErrorKey, e.Err, e.GateErrorFallback)
		case effectMarkOrderRejected:
			err := r.store.MarkOrderRejected(ctx, clientOrderID, e.MarkRejectedReason)
			if e.ReturnMarkError {
				return err
			}
		}
	}
	return nil
}

// --- Freshness -----------------------------------------------------------

type freshnessOutcome int

const (
	freshnessProceed freshnessOutcome = iota
	freshnessHold
	freshnessStrategyError
	freshnessStale
)

// FreshnessInput is one bar's pre-routing gate input. Now is nil until
// the caller reads the clock, which happens only after the strategy-error
// and Hold checks, exactly once, as before.
type FreshnessInput struct {
	DeploymentName string
	StrategyErr    error
	// StrategyErrReported: this error message was already notified once.
	StrategyErrReported bool
	Action              strategy.Action
	BarOpenTime         time.Time
	BarLen              time.Duration
	Index               int
	BatchLen            int
	MaxSignalAge        time.Duration
	Now                 *time.Time
}

type FreshnessDecision struct {
	Need    gateNeed
	Outcome freshnessOutcome
	// RecordFreshness: bar_age_ns / fresh are recorded, which happens
	// only for a non-Hold, non-error bar.
	RecordFreshness bool
	Age             time.Duration
	Fresh           bool
	Effects         []gateEffect
}

// DecideFreshness: strategy error, then Hold, then freshness (last bar of
// the batch and closed within MaxSignalAge).
func DecideFreshness(in FreshnessInput) FreshnessDecision {
	if in.StrategyErr != nil {
		// The strategy has stopped deciding (it only holds from here on):
		// say so once, loudly. An open position keeps its stop-loss.
		msg := in.StrategyErr.Error()
		var effects []gateEffect
		if !in.StrategyErrReported {
			effects = append(effects,
				gateEffect{Kind: effectRememberStrategyErr, StrategyErr: msg},
				notifyEffect("error", "strategy stopped: "+msg))
		}
		effects = append(effects,
			gateEffect{Kind: effectGateError, GateErrorKey: "strategy_error", GateErrorFallback: "strategy_error", Err: in.StrategyErr},
			intentEffect("strategy_error", msg))
		return FreshnessDecision{Outcome: freshnessStrategyError, Effects: effects}
	}
	if in.Action == strategy.Hold {
		return FreshnessDecision{Outcome: freshnessHold}
	}
	if in.Now == nil {
		return FreshnessDecision{Need: needNow}
	}
	age := in.Now.Sub(in.BarOpenTime.Add(in.BarLen))
	d := FreshnessDecision{
		Outcome:         freshnessProceed,
		RecordFreshness: true,
		Age:             age,
		Fresh:           in.Index == in.BatchLen-1 && age <= in.MaxSignalAge,
	}
	if in.Index != in.BatchLen-1 || age > in.MaxSignalAge {
		d.Outcome = freshnessStale
		d.Effects = []gateEffect{
			logEffect(fmt.Sprintf("%s: skipped stale %s signal from bar %s (closed %s ago)",
				in.DeploymentName, in.Action, in.BarOpenTime.Format(time.RFC3339), age.Round(time.Second))),
			noteEffect("skipped", fmt.Sprintf("stale signal (bar closed %s ago)", age.Round(time.Second))),
			intentEffect("skipped", "stale_signal"),
		}
	}
	return d
}

// --- Guard / unresolved / live verdicts ----------------------------------

// decideGuard is the kill-switch verdict over already-read input: the
// environment switch, a covering switch row, or a read failure (fail
// closed). The caller owns when the rows are read (never, when the
// environment switch is on).
func decideGuard(in guardInput, brokerName string) (bool, string) {
	if in.EnvActive {
		return false, "kill switch (KILL_SWITCH environment variable)"
	}
	if in.ReadErr != nil {
		// Fail closed: not knowing the switch state must not allow trading.
		return false, fmt.Sprintf("kill switch state unknown: %v", in.ReadErr)
	}
	for _, k := range in.Switches {
		if k.covers(brokerName) {
			reason := k.Reason
			if reason == "" {
				reason = "no reason given"
			}
			return false, fmt.Sprintf("kill switch %s (%s)", k.Scope, reason)
		}
	}
	return true, ""
}

// decideUnresolved is the unresolved-order verdict over already-read
// orders: any unresolved order blocks, and a read failure blocks too
// (fail closed). Exits never pass through here.
func decideUnresolved(orders []UnresolvedOrder, err error) (bool, string) {
	if err != nil {
		return true, fmt.Sprintf("entry refused: unresolved orders could not be read (%v)", err)
	}
	if len(orders) == 0 {
		return false, ""
	}
	o := orders[0]
	return true, fmt.Sprintf("entry refused: order %s (%s %s %s) is %s and unresolved; "+
		"new entries stay blocked until it is resolved (releasing the kill switch does not resume them)",
		o.ClientOrderID, o.SettleType, o.Side, o.Symbol, o.Status)
}

// liveCheckApplicable: the live check applies only to a real-money broker
// with a positive requirement.
func liveCheckApplicable(brokerName string, need int) bool {
	return brokerName != paper.BrokerName && need > 0
}

// decideLiveAllowed refuses entries on a real-money broker until the
// strategy version has enough closed paper trades on the same symbol. A
// count that cannot be read refuses too. count/err are the caller's read
// result; they are consulted only when the check applies.
func decideLiveAllowed(brokerName string, need int, versionID, symbol string, count int, err error) (bool, string) {
	if !liveCheckApplicable(brokerName, need) {
		return true, ""
	}
	if err != nil {
		return false, fmt.Sprintf("entry refused: paper trades of this version could not be counted (%v)", err)
	}
	if count < need {
		return false, fmt.Sprintf("entry refused: version %s has %d closed paper trades on %s; %d are required before real-money trading",
			versionID, count, symbol, need)
	}
	return true, ""
}

// --- Entry, before the order row -----------------------------------------

// Fetched gate inputs. A nil pointer means "not fetched yet"; the
// decision asks for it via Need instead of guessing a zero value.

type paperTradesFetch struct {
	Count int
	Err   error
}

type verdictFetch struct {
	Allowed bool
	Reason  string
}

type quoteFetch struct {
	Tick market.Tick
	Err  error
}

// EntryPreInput is the entry gate up to the spread check, in order:
// deployment enabled, paper-trade count (recording only), guard,
// unresolved orders, stop-loss distance, hard live cap, live check,
// quote, market open, spread.
type EntryPreInput struct {
	DeploymentName string
	Enabled        bool
	Side           broker.Side
	StopDistance   float64
	Broker         string
	Units          decimal.Decimal
	MaxSpread      decimal.Decimal

	PaperTrades *paperTradesFetch
	Guard       *verdictFetch
	Unresolved  *verdictFetch // Allowed = not blocked
	Live        *verdictFetch
	Quote       *quoteFetch
}

// EntryPlan is the first half of the order plan: what would be sent.
type EntryPlan struct {
	Side   broker.Side
	Units  decimal.Decimal
	Price  decimal.Decimal // ASK for a buy, BID for a sell
	Spread decimal.Decimal
	Tick   market.Tick
}

type EntryPreDecision struct {
	Need gateNeed
	// Proceed: the gate passed; Plan is set.
	Proceed bool
	// RecordUnits: units / hard_max_live_units are recorded (reached
	// only after the stop-distance check passes).
	RecordUnits bool
	// RecordSpread: spread / max_spread are recorded (reached only
	// with an open market).
	RecordSpread bool
	Plan         EntryPlan
	Effects      []gateEffect
	// Err is returned to the caller as-is (quote read failure); the
	// gateError recording is in Effects, before the return.
	Err error
}

func DecideEntryPre(in EntryPreInput) EntryPreDecision {
	if !in.Enabled {
		return EntryPreDecision{Effects: []gateEffect{
			logEffect(fmt.Sprintf("%s: entry skipped (deployment disabled)", in.DeploymentName)),
			noteEffect("skipped", "deployment disabled"),
			intentEffect("skipped", "deployment_disabled"),
		}}
	}
	// Paper trade count is gate evidence even on the paper broker, where
	// the live check does not consult it. Recording only: a read failure
	// is recorded, never acted on, so the verdict ignores its value.
	if in.PaperTrades == nil {
		return EntryPreDecision{Need: needPaperTrades}
	}
	if in.Guard == nil {
		return EntryPreDecision{Need: needGuard}
	}
	if !in.Guard.Allowed {
		return EntryPreDecision{Effects: []gateEffect{
			notifyEffect("skipped", "entry blocked: "+in.Guard.Reason),
			intentEffect("skipped", "entry_blocked_guard"),
		}}
	}
	if in.Unresolved == nil {
		return EntryPreDecision{Need: needUnresolved}
	}
	if !in.Unresolved.Allowed {
		return EntryPreDecision{Effects: []gateEffect{
			notifyEffect("skipped", in.Unresolved.Reason),
			intentEffect("skipped", "entry_blocked_unresolved"),
		}}
	}
	if in.StopDistance <= 0 {
		return EntryPreDecision{Effects: []gateEffect{
			notifyEffect("skipped", "entry without a valid stop-loss was refused"),
			intentEffect("skipped", "invalid_stop_loss"),
		}}
	}
	d := EntryPreDecision{RecordUnits: true}
	if in.Broker != paper.BrokerName && in.Units.GreaterThan(decimal.NewFromInt(HardMaxLiveUnits)) {
		d.Effects = []gateEffect{
			notifyEffect("skipped", fmt.Sprintf("entry refused: %s units exceeds the hard cap of %d for real-money brokers",
				in.Units.String(), HardMaxLiveUnits)),
			intentEffect("skipped", "hard_cap_exceeded"),
		}
		return d
	}
	if in.Live == nil {
		d.Need = needLive
		return d
	}
	if !in.Live.Allowed {
		d.Effects = []gateEffect{
			notifyEffect("skipped", in.Live.Reason),
			intentEffect("skipped", "live_not_allowed"),
		}
		return d
	}
	if in.Quote == nil {
		d.Need = needQuote
		return d
	}
	if in.Quote.Err != nil {
		// A quote read failure stops the whole poll with an error; it
		// is not a skip.
		d.Effects = []gateEffect{
			{Kind: effectGateError, GateErrorKey: "quote_error", GateErrorFallback: "broker_read_failure", Err: in.Quote.Err},
		}
		d.Err = in.Quote.Err
		return d
	}
	tick := in.Quote.Tick
	if tick.Status != market.StatusOpen {
		d.Effects = []gateEffect{
			logEffect(fmt.Sprintf("%s: entry skipped (market %s)", in.DeploymentName, tick.Status)),
			noteEffect("skipped", fmt.Sprintf("market %s", tick.Status)),
			intentEffect("skipped", "market_not_open"),
		}
		return d
	}
	spread := tick.Ask.Sub(tick.Bid)
	d.RecordSpread = true
	d.Plan = EntryPlan{Side: in.Side, Units: in.Units, Spread: spread, Tick: tick, Price: tick.Ask}
	if in.Side == broker.SideSell {
		d.Plan.Price = tick.Bid
	}
	if in.MaxSpread.IsPositive() && spread.GreaterThan(in.MaxSpread) {
		d.Effects = []gateEffect{
			notifyEffect("skipped", fmt.Sprintf("spread %s is wider than the limit %s", spread.String(), in.MaxSpread.String())),
			intentEffect("skipped", "spread_too_wide"),
		}
		return d
	}
	d.Proceed = true
	return d
}

// --- Entry, after the order row ------------------------------------------

type createOrderFetch struct {
	Created bool
	Err     error
}

// riskInputsFetch is the assets/exposure read result. Err is already
// wrapped ("assets: ..." / "exposure: ...") and its gateError recording
// (assets_error / exposure_error, and the risk snapshot on success) was
// done by the caller at read time, as before.
type riskInputsFetch struct {
	Assets  broker.Assets
	Account risk.Exposure
	Global  risk.Exposure
	Err     error
}

// EntryPostInput is the entry gate from the order row on: create result,
// risk check, order type. Risk inputs are fetched only after the row was
// created; an existing row never reaches them.
type EntryPostInput struct {
	DeploymentName string
	ClientOrderID  string
	Side           broker.Side
	Units          decimal.Decimal
	Symbol         string
	Price          decimal.Decimal
	Tick           market.Tick
	StopDistance   float64
	EntryOrder     string
	AtMarket       bool
	LimitWait      time.Duration

	Leverage      float64
	MarginBuffer  float64
	AccountLimits risk.Limits
	GlobalLimits  risk.Limits

	Create     *createOrderFetch
	RiskInputs *riskInputsFetch
}

// EntryOrderPlan is the decided order type. For a limit entry it carries
// the limit price (buy at BID, sell at ASK), the planned stop and the
// wait (LimitWait, or the default when unset); sending and fill handling
// stay with the caller (layer 3).
type EntryOrderPlan struct {
	Limit       bool
	LimitPrice  decimal.Decimal
	PlannedStop decimal.Decimal
	Wait        time.Duration
}

type EntryPostDecision struct {
	Need    gateNeed
	Proceed bool
	Plan    EntryOrderPlan
	Effects []gateEffect
	// Err is returned to the caller as-is (create failure, risk read
	// failure). A risk rejection is not an Err: its MarkOrderRejected
	// effect returns that mark's error instead.
	Err error
}

func DecideEntryPost(in EntryPostInput) EntryPostDecision {
	if in.Create == nil {
		return EntryPostDecision{Need: needCreateOrder}
	}
	if in.Create.Err != nil {
		return EntryPostDecision{
			Effects: []gateEffect{
				{Kind: effectGateError, GateErrorKey: "create_order_error", GateErrorFallback: "store_failure", Err: in.Create.Err},
			},
			Err: fmt.Errorf("record order: %w", in.Create.Err),
		}
	}
	if !in.Create.Created {
		return EntryPostDecision{Effects: []gateEffect{
			logEffect(fmt.Sprintf("%s: order %s already exists, not sending again", in.DeploymentName, in.ClientOrderID)),
			noteEffect("skipped", "this decision was already acted on"),
			intentEffect("skipped", "already_acted"),
		}}
	}
	if in.RiskInputs == nil {
		return EntryPostDecision{Need: needRiskInputs}
	}
	if in.RiskInputs.Err != nil {
		// Not a rejection: the intent classification is left to the
		// poll's act-error handling, as before.
		err := in.RiskInputs.Err
		return EntryPostDecision{
			Effects: []gateEffect{
				{Kind: effectGateError, GateErrorKey: "risk_error", GateErrorFallback: "other", Err: err},
				{Kind: effectMarkOrderRejected, MarkRejectedReason: err.Error()},
			},
			Err: err,
		}
	}
	if err := risk.CheckOpen(risk.OpenRequest{
		Symbol: in.Symbol, Units: in.Units.InexactFloat64(), Price: in.Price.InexactFloat64(),
		Leverage: in.Leverage, AvailableMarginJPY: in.RiskInputs.Assets.AvailableMargin.InexactFloat64(),
		MarginBuffer: in.MarginBuffer,
	}, in.AccountLimits, in.GlobalLimits, in.RiskInputs.Account, in.RiskInputs.Global); err != nil {
		var rej *risk.Rejection
		if errors.As(err, &rej) {
			return EntryPostDecision{Effects: []gateEffect{
				notifyEffect("rejected", rej.Error()),
				intentEffect("rejected", "risk_rejected: "+rej.Error()),
				{Kind: effectMarkOrderRejected, MarkRejectedReason: rej.Error(), ReturnMarkError: true},
			}}
		}
		// CheckOpen only returns rejections today; keep the previous
		// non-rejection handling if that ever changes.
		return EntryPostDecision{
			Effects: []gateEffect{
				{Kind: effectGateError, GateErrorKey: "risk_error", GateErrorFallback: "other", Err: err},
				{Kind: effectMarkOrderRejected, MarkRejectedReason: err.Error()},
			},
			Err: err,
		}
	}
	d := EntryPostDecision{Proceed: true}
	if in.EntryOrder == EntryLimit && !in.AtMarket {
		limit, plannedStop := in.Tick.Bid, in.Tick.Bid.Sub(decimal.NewFromFloat(in.StopDistance))
		if in.Side == broker.SideSell {
			limit, plannedStop = in.Tick.Ask, in.Tick.Ask.Add(decimal.NewFromFloat(in.StopDistance))
		}
		wait := in.LimitWait
		if wait <= 0 {
			wait = defaultLimitWait
		}
		d.Plan = EntryOrderPlan{Limit: true, LimitPrice: limit, PlannedStop: plannedStop, Wait: wait}
	}
	return d
}

// --- Close ---------------------------------------------------------------

type cancelStopFetch struct {
	StillOpen bool
	Err       error
}

// CloseInput is the close gate: quote, market open (closed defers via
// pendingExit), protective-stop cancel result, order row. The kill
// switch, unresolved orders and the risk check never stop a close.
type CloseInput struct {
	DeploymentName string
	Reason         string
	// PendingExitBefore is the deferred-exit reason before this attempt;
	// the deferral is logged only when it changes.
	PendingExitBefore string
	PositionSide      broker.Side
	PositionUnits     decimal.Decimal
	ClientOrderID     string

	Quote      *quoteFetch
	CancelStop *cancelStopFetch
	Create     *createOrderFetch
}

// ClosePlan is the decided close order: opposite side, full size.
type ClosePlan struct {
	Side  broker.Side
	Units decimal.Decimal
	Tick  market.Tick
}

type CloseDecision struct {
	Need    gateNeed
	Proceed bool
	// Plan is set once the market is open and the position is still
	// there, including at the needCreateOrder stage, so the caller can
	// build the order row from it.
	Plan    ClosePlan
	Effects []gateEffect
	Err     error
}

func DecideClose(in CloseInput) CloseDecision {
	if in.Quote == nil {
		return CloseDecision{Need: needQuote}
	}
	if in.Quote.Err != nil {
		return CloseDecision{
			Effects: []gateEffect{
				{Kind: effectGateError, GateErrorKey: "quote_error", GateErrorFallback: "broker_read_failure", Err: in.Quote.Err},
			},
			Err: in.Quote.Err,
		}
	}
	tick := in.Quote.Tick
	if tick.Status != market.StatusOpen {
		var effects []gateEffect
		if in.PendingExitBefore != in.Reason { // log once, not on every retry
			effects = append(effects, logEffect(fmt.Sprintf("%s: exit (%s) deferred, market %s; will retry",
				in.DeploymentName, in.Reason, tick.Status)))
		}
		effects = append(effects,
			gateEffect{Kind: effectSetPendingExit, PendingExit: in.Reason},
			intentEffect("skipped", "market_closed_deferred"))
		return CloseDecision{Effects: effects}
	}
	if in.CancelStop == nil {
		return CloseDecision{Need: needCancelStop}
	}
	if in.CancelStop.Err != nil {
		return CloseDecision{
			Effects: []gateEffect{
				{Kind: effectSetPendingExit, PendingExit: in.Reason},
				{Kind: effectGateError, GateErrorKey: "cancel_stop_error", GateErrorFallback: "broker_failure", Err: in.CancelStop.Err},
			},
			Err: in.CancelStop.Err,
		}
	}
	if !in.CancelStop.StillOpen {
		return CloseDecision{Effects: []gateEffect{
			intentEffect("skipped", "position_already_closed"),
		}}
	}
	side := broker.SideSell
	if in.PositionSide == broker.SideSell {
		side = broker.SideBuy
	}
	d := CloseDecision{Plan: ClosePlan{Side: side, Units: in.PositionUnits, Tick: tick}}
	if in.Create == nil {
		d.Need = needCreateOrder
		return d
	}
	if in.Create.Err != nil {
		d.Effects = []gateEffect{
			{Kind: effectGateError, GateErrorKey: "create_order_error", GateErrorFallback: "store_failure", Err: in.Create.Err},
		}
		d.Err = fmt.Errorf("record order: %w", in.Create.Err)
		return d
	}
	if !in.Create.Created {
		d.Effects = []gateEffect{
			logEffect(fmt.Sprintf("%s: order %s already exists, not sending again", in.DeploymentName, in.ClientOrderID)),
			noteEffect("skipped", "this decision was already acted on"),
			intentEffect("skipped", "already_acted"),
		}
		return d
	}
	d.Proceed = true
	return d
}
