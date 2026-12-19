package trader

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/paper"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Characterization tests for the layer-2 gate, written before the R3b
// pure-function extraction. Individual gates are already covered elsewhere;
// these tests pin what the extraction must not change: the short-circuit
// order when several conditions block at once, the exact intent reason
// codes, the exact notification kind and wording, and which gate inputs
// were (and were not) captured before the decision stopped. A gate key
// that is absent from the record means that stage never ran.

type gateEvent struct {
	Kind    string
	Message string
}

func gateEvents(h *harness) []gateEvent {
	var out []gateEvent
	for _, e := range h.events {
		out = append(out, gateEvent{Kind: e.Kind, Message: e.Message})
	}
	return out
}

func lastDecision(t *testing.T, h *harness) DecisionRecord {
	t.Helper()
	require.NotEmpty(t, h.store.decisions)
	return h.store.decisions[len(h.store.decisions)-1]
}

func gateSectionMap(t *testing.T, d DecisionRecord, section string) map[string]any {
	t.Helper()
	gate := decodeJSON(t, d.GateJSON)
	sub, ok := gate[section].(map[string]any)
	require.True(t, ok, "gate section %q missing in %s", section, d.GateJSON)
	return sub
}

func assertGateKeys(t *testing.T, section map[string]any, present, absent []string) {
	t.Helper()
	for _, key := range present {
		assert.Contains(t, section, key, "gate stage that ran must be recorded")
	}
	for _, key := range absent {
		assert.NotContains(t, section, key, "gate stage after the short-circuit must not be recorded")
	}
}

// countingGuard records how often the guard was consulted.
type countingGuard struct {
	allowed bool
	why     string
	calls   int
}

func (g *countingGuard) EntriesAllowed(context.Context, string) (bool, string) {
	g.calls++
	return g.allowed, g.why
}

// gateBroker wraps a broker and injects definite failures at chosen stages.
type gateBroker struct {
	broker.Broker
	ticksErr      error
	assetsErr     error
	placeOpenErr  error
	placeCloseErr error
	executionsErr error
}

func (b *gateBroker) Ticks(ctx context.Context) ([]market.Tick, error) {
	if b.ticksErr != nil {
		return nil, b.ticksErr
	}
	return b.Broker.Ticks(ctx)
}

func (b *gateBroker) Assets(ctx context.Context) (broker.Assets, error) {
	if b.assetsErr != nil {
		return broker.Assets{}, b.assetsErr
	}
	return b.Broker.Assets(ctx)
}

func (b *gateBroker) PlaceOpen(ctx context.Context, o broker.OpenOrder) (broker.OrderAck, error) {
	if b.placeOpenErr != nil {
		return broker.OrderAck{}, b.placeOpenErr
	}
	return b.Broker.PlaceOpen(ctx, o)
}

func (b *gateBroker) PlaceClose(ctx context.Context, o broker.CloseOrder) (broker.OrderAck, error) {
	if b.placeCloseErr != nil {
		return broker.OrderAck{}, b.placeCloseErr
	}
	return b.Broker.PlaceClose(ctx, o)
}

func (b *gateBroker) Executions(ctx context.Context, orderID string) ([]broker.Execution, error) {
	if b.executionsErr != nil {
		return nil, b.executionsErr
	}
	return b.Broker.Executions(ctx, orderID)
}

func (b *gateBroker) FindOrder(ctx context.Context, symbol, clientOrderID string) ([]broker.Execution, bool, error) {
	if finder, ok := b.Broker.(broker.OrderLookup); ok {
		return finder.FindOrder(ctx, symbol, clientOrderID)
	}
	return nil, false, broker.ErrNotSupported
}

func (b *gateBroker) PlaceProtectiveStop(ctx context.Context, o broker.StopOrder) (broker.OrderAck, error) {
	if stopper, ok := b.Broker.(broker.ProtectiveStopper); ok {
		return stopper.PlaceProtectiveStop(ctx, o)
	}
	return broker.OrderAck{}, broker.ErrNotSupported
}

func (b *gateBroker) OrderActive(ctx context.Context, orderID string) (bool, error) {
	if stopper, ok := b.Broker.(broker.ProtectiveStopper); ok {
		return stopper.OrderActive(ctx, orderID)
	}
	return false, broker.ErrNotSupported
}

func (b *gateBroker) RecentExecutions(ctx context.Context, symbol string) ([]broker.Execution, error) {
	if history, ok := b.Broker.(broker.ExecutionHistory); ok {
		return history.RecentExecutions(ctx, symbol)
	}
	return nil, broker.ErrNotSupported
}

// installGateBroker swaps the harness broker for a gateBroker under the
// given name. Call before the first poll so the runner is built on it.
func installGateBroker(h *harness, name string) *gateBroker {
	gb := &gateBroker{Broker: h.paper}
	h.mgr.Brokers = map[string]broker.Broker{name: gb}
	h.store.deployments[0].Broker = name
	return gb
}

// gateStore wraps the store and injects a CreateOrder failure.
type gateStore struct {
	Store
	createErr error
}

func (s *gateStore) CreateOrder(ctx context.Context, o Order) (bool, error) {
	if s.createErr != nil {
		return false, s.createErr
	}
	return s.Store.CreateOrder(ctx, o)
}

func (s *gateStore) RecordBar(ctx context.Context, d BarDecision) error {
	if rec, ok := s.Store.(BarRecorder); ok {
		return rec.RecordBar(ctx, d)
	}
	return nil
}

func (s *gateStore) RecordSession(ctx context.Context, sess StrategySession) error {
	if rec, ok := s.Store.(ReplayRecorder); ok {
		return rec.RecordSession(ctx, sess)
	}
	return nil
}

func (s *gateStore) RecordDecision(ctx context.Context, d DecisionRecord) error {
	if rec, ok := s.Store.(ReplayRecorder); ok {
		return rec.RecordDecision(ctx, d)
	}
	return nil
}

// installGateStore swaps the runner's store after warm-up.
func installGateStore(h *harness) *gateStore {
	gs := &gateStore{Store: h.store}
	h.mgr.runners["dep-00000001"].store = gs
	return gs
}

// seedGateOrder records an order directly, as a previous run would have.
func seedGateOrder(h *harness, clientID, brokerName, settle, status string) {
	order := Order{
		ClientOrderID: clientID, DeploymentID: "dep-00000001", Broker: brokerName,
		AccountID: "default", StrategyID: "strat-1", StrategyVersionID: "v1",
		Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: settle, Units: d("100"),
	}
	if settle == "close" {
		order.Side = broker.SideSell
	}
	h.store.orders[clientID] = &memOrder{Order: order, Status: status}
	h.store.orderSeq = append(h.store.orderSeq, clientID)
}

// seedDailyLoss leaves a closed position whose loss uses up a 50 JPY
// daily-loss limit, so the risk stage rejects.
func seedDailyLoss(h *harness) {
	h.store.positions = append(h.store.positions, &memPosition{
		Position: Position{ID: "old-loss", DeploymentID: "dep-00000001",
			Broker: paper.BrokerName, AccountID: "default", Symbol: "USD_JPY"},
		Closed: true, ClosedAt: t0.Add(time.Hour), RealizedPnL: d("-52"),
	})
}

// actedOrderID is the client order ID the bar-10 decision would use.
func actedOrderID(h *harness, action string) string {
	return h.mgr.runners["dep-00000001"].clientOrderID(
		fmt.Sprint(t0.Add(10*time.Hour).Unix()), action)
}

func runnerOf(h *harness) *Runner { return h.mgr.runners["dep-00000001"] }

// A strategy error is classified before freshness: even bars that are
// stale, and later HOLD bars, report strategy_error, the notification
// fires once, and no gate stage runs.
func TestGateCharacterizationStrategyErrorBeforeFreshness(t *testing.T) {
	h := newHarness(t, Config{})
	guard := &countingGuard{allowed: false, why: "kill switch"}
	h.mgr.Guard = guard
	h.store.versions["v1"] = Version{ID: "v1", Type: strategy.ScriptType, Script: `
def on_bar(bar, pos):
    if bar.hour == 20:
        return buy(stop=-1)
    return hold()
`}
	h.poll(11) // warm-up on bars 0..10 (09:00..19:00 JST)
	h.poll(14) // bars 11, 12, 13 in one batch: bar 11 is stale and broken

	strategyErr := "script: Traceback (most recent call last):\n" +
		"  strategy.star:4:19: in on_bar\n" +
		"Error in buy: buy: stop must be a positive price (every entry needs a stop-loss)"
	require.Len(t, h.store.decisions, 3)
	for _, d := range h.store.decisions {
		assert.Equal(t, "strategy_error", d.IntentClass)
		assert.Equal(t, strategyErr, d.IntentReason)
		assert.Equal(t, "HOLD", d.Action, "a failed strategy only holds")
		assert.Empty(t, d.GateJSON, "no freshness or gate stage is recorded after a strategy error")
	}
	assert.Equal(t, []gateEvent{
		{Kind: "error", Message: "strategy stopped: " + strategyErr},
	}, gateEvents(h), "reported once, not on every bar")
	assert.Empty(t, h.store.statuses())
	assert.Equal(t, 0, guard.calls, "the guard is never consulted")
	for _, bar := range h.store.bars {
		assert.Empty(t, bar.Result, "a strategy error leaves no bar result")
	}
}

// A stale signal is skipped before the waiting limit entry is resolved:
// the entry keeps waiting and the guard is never consulted.
func TestGateCharacterizationStaleBeforeCheckWorking(t *testing.T) {
	h := limitHarness(t, Config{}, func(d *Deployment) { d.LimitWait = 5 * time.Hour })
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151), 12: long(149)})
	h.poll(11) // buy limit waiting
	require.Equal(t, []string{"open:submitted"}, h.store.statuses())
	guard := &countingGuard{allowed: false, why: "kill switch"}
	runnerOf(h).guard = guard

	h.poll(14) // bars 11 and 12 judged late, in one batch with bar 13

	require.Len(t, h.store.decisions, 4)
	for _, d := range h.store.decisions[1:3] {
		assert.Equal(t, "skipped", d.IntentClass)
		assert.Equal(t, "stale_signal", d.IntentReason)
		gate := decodeJSON(t, d.GateJSON)
		assert.Equal(t, false, gate["fresh"])
		assert.Equal(t, true, gate["working_entry"])
		assert.NotContains(t, gate, "check_working", "the waiting entry is not resolved for a stale signal")
		assert.NotContains(t, gate, "open")
		assert.NotContains(t, gate, "close")
	}
	assert.Equal(t, []string{"open:submitted"}, h.store.statuses(), "still waiting, not withdrawn")
	assert.Empty(t, gateEvents(h))
	assert.Equal(t, 0, guard.calls)
	require.Len(t, h.store.bars, 4)
	assert.Equal(t, "skipped: stale signal (bar closed 2h0m5s ago)", h.store.bars[1].Result)
	assert.Equal(t, "skipped: stale signal (bar closed 1h0m5s ago)", h.store.bars[2].Result)
}

// A waiting-entry resolution error stops the bar before routing: no open
// or close gate runs, and the guard is never consulted.
func TestGateCharacterizationCheckWorkingErrorBeforeRouting(t *testing.T) {
	h := newHarness(t, Config{})
	gb := installGateBroker(h, paper.BrokerName)
	h.store.deployments[0].EntryOrder, h.store.deployments[0].LimitWait = EntryLimit, 2*time.Hour
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(10)
	h.poll(11) // buy limit waiting
	require.Equal(t, []string{"open:submitted"}, h.store.statuses())
	brokerOrderID := h.store.orders[h.store.orderSeq[0]].BrokerOrderID
	clientOrderID := h.store.orderSeq[0]

	guard := &countingGuard{allowed: false, why: "kill switch"}
	runnerOf(h).guard = guard
	gb.executionsErr = errors.New("fills unreadable")
	h.poll(12) // fresh short signal forces the waiting entry to resolve

	d := lastDecision(t, h)
	cause := fmt.Sprintf("limit order %s: fills could not be read after cancelling: fills unreadable", brokerOrderID)
	assert.Equal(t, "error", d.IntentClass)
	assert.Equal(t, "check_working: "+cause, d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	cw := gate["check_working"].(map[string]any)
	assert.Equal(t, "error", cw["outcome"])
	assert.NotContains(t, gate, "open")
	assert.NotContains(t, gate, "close")
	assert.Equal(t, []gateEvent{
		{Kind: "error", Message: fmt.Sprintf(
			"order %s (open BUY USD_JPY): %s — 新規発注を停止しました。ブローカーの画面で状態を確認してください",
			clientOrderID, cause)},
	}, gateEvents(h))
	assert.Equal(t, []string{"open:unknown"}, h.store.statuses(), "handed to a human, never re-sent")
	assert.Equal(t, 0, guard.calls)
	assert.True(t, h.logged("poll failed: "+cause))
	require.Len(t, h.store.bars, 2)
	assert.Empty(t, h.store.bars[1].Result, "the error bar leaves no bar result")
}

// Routing short-circuits before any entry or exit gate: an exit with no
// position and an entry in the held direction consult nothing.
func TestGateCharacterizationRoutingBeforeGates(t *testing.T) {
	t.Run("exit without position", func(t *testing.T) {
		h := newHarness(t, Config{})
		guard := &countingGuard{allowed: false, why: "kill switch"}
		h.mgr.Guard = guard
		setScript(0, map[int]strategy.Signal{10: {Action: strategy.Exit}})
		h.poll(10)
		h.feed.setStatus(market.StatusClosed)
		h.poll(11)

		d := lastDecision(t, h)
		assert.Equal(t, "skipped", d.IntentClass)
		assert.Equal(t, "exit_without_position", d.IntentReason)
		gate := decodeJSON(t, d.GateJSON)
		assert.Equal(t, true, gate["fresh"])
		assert.NotContains(t, gate, "open")
		assert.NotContains(t, gate, "close")
		assert.Empty(t, gateEvents(h))
		assert.Empty(t, h.store.statuses())
		assert.Equal(t, 0, guard.calls)
		require.Len(t, h.store.bars, 1)
		assert.Empty(t, h.store.bars[0].Result)
	})

	t.Run("already holding same side", func(t *testing.T) {
		h := newHarness(t, Config{})
		setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.EnterLong, StopLoss: 151}})
		h.poll(10)
		h.poll(11)
		require.Len(t, h.openPositions(), 1)
		h.events = nil
		guard := &countingGuard{allowed: false, why: "kill switch"}
		runnerOf(h).guard = guard
		h.feed.setStatus(market.StatusClosed)
		h.poll(12) // same direction, invalid stop, guard on, market closed

		d := lastDecision(t, h)
		assert.Equal(t, "skipped", d.IntentClass)
		assert.Equal(t, "already_holding_same_side", d.IntentReason)
		gate := decodeJSON(t, d.GateJSON)
		assert.NotContains(t, gate, "open")
		assert.NotContains(t, gate, "close")
		assert.Empty(t, gateEvents(h))
		assert.Equal(t, []string{"open:filled"}, h.store.statuses())
		assert.Equal(t, 0, guard.calls)
		require.Len(t, h.store.bars, 2)
		assert.Empty(t, h.store.bars[1].Result)
	})
}

// A reversal whose close is deferred never reaches the entry gate, and
// the recorded reason is the close's, not close_did_not_happen: the first
// classification of equal rank stands.
func TestGateCharacterizationReversalCloseDeferred(t *testing.T) {
	h := newHarness(t, Config{})
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)
	h.events = nil
	guard := &countingGuard{allowed: false, why: "kill switch"}
	runnerOf(h).guard = guard
	h.feed.setStatus(market.StatusClosed)
	h.poll(12)

	d := lastDecision(t, h)
	assert.Equal(t, "skipped", d.IntentClass)
	assert.Equal(t, "market_closed_deferred", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	assert.Contains(t, gate, "close")
	assert.NotContains(t, gate, "open", "no entry is stacked on a position that did not close")
	assert.Empty(t, gateEvents(h))
	assert.Len(t, h.openPositions(), 1)
	assert.Equal(t, "signal", runnerOf(h).pendingExit)
	assert.Equal(t, 0, guard.calls, "the close does not consult the guard, and the entry never runs")
	require.Len(t, h.store.bars, 2)
	assert.Empty(t, h.store.bars[1].Result)
}

// A reversal closes first and only then meets the entry gate. The close
// notification precedes the entry refusal, and the placed close outranks
// the refusal in the intent classification.
func TestGateCharacterizationReversalCloseThenEntryRefused(t *testing.T) {
	h := newHarness(t, Config{})
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)
	h.events = nil
	runnerOf(h).guard = denyAll{}
	h.poll(12)

	d := lastDecision(t, h)
	assert.Equal(t, "order_placed", d.IntentClass, "the placed close outranks the entry refusal")
	assert.Equal(t, "filled", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	assert.Contains(t, gate, "close")
	open := gateSectionMap(t, d, "open")
	assertGateKeys(t, open,
		[]string{"side", "deployment_enabled", "paper_trades", "guard_allowed", "guard_reason"},
		[]string{"unresolved_blocked", "units", "quote", "spread", "risk", "entry_order"})
	assert.Equal(t, []gateEvent{
		{Kind: "closed", Message: "BUY USD_JPY closed @ 150 (signal), P&L -2 JPY"},
		{Kind: "skipped", Message: "entry blocked: kill switch"},
	}, gateEvents(h), "close is notified before the entry refusal")
	assert.Empty(t, h.openPositions())
	assert.Equal(t, []string{"open:filled", "close:filled"}, h.store.statuses())
	require.Len(t, h.store.bars, 2)
	assert.Equal(t,
		"closed: BUY USD_JPY closed @ 150 (signal), P&L -2 JPY / skipped: entry blocked: kill switch",
		h.store.bars[1].Result)
}

// The disabled check is the first entry gate: a reversal on a disabled
// deployment still closes, then stops before the paper-trade count and
// the guard.
func TestGateCharacterizationDisabledBeforeGuard(t *testing.T) {
	h := newHarness(t, Config{})
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)
	h.events = nil
	guard := &countingGuard{allowed: false, why: "kill switch"}
	runnerOf(h).guard = guard
	h.store.deployments[0].Enabled = false
	h.poll(12)

	d := lastDecision(t, h)
	assert.Equal(t, "order_placed", d.IntentClass)
	assert.Equal(t, "filled", d.IntentReason)
	open := gateSectionMap(t, d, "open")
	assert.Equal(t, false, open["deployment_enabled"])
	assertGateKeys(t, open,
		[]string{"side", "stop_distance", "at_market", "deployment_enabled"},
		[]string{"paper_trades", "guard_input", "guard_allowed", "unresolved_blocked", "units", "quote", "risk"})
	assert.Equal(t, []gateEvent{
		{Kind: "closed", Message: "BUY USD_JPY closed @ 150 (signal), P&L -2 JPY"},
	}, gateEvents(h), "a disabled entry is noted, not notified")
	assert.Equal(t, 0, guard.calls)
	assert.Empty(t, h.openPositions())
	require.Len(t, h.store.bars, 2)
	assert.Equal(t,
		"closed: BUY USD_JPY closed @ 150 (signal), P&L -2 JPY / skipped: deployment disabled",
		h.store.bars[1].Result)
	assert.True(t, h.logged("entry skipped (deployment disabled)"))
}

// The entry gate chain, stage by stage. Each case arms every later stage
// to block as well, so the recorded reason proves the order.
func TestGateCharacterizationEntryGateOrder(t *testing.T) {
	cases := []struct {
		name       string
		cfg        Config
		configure  func(h *harness)
		arrange    func(h *harness)
		intent     string
		reason     string
		events     []gateEvent
		barResult  string
		statuses   []string
		present    []string
		absent     []string
		checkExtra func(t *testing.T, h *harness, open map[string]any)
	}{
		{
			name: "guard before unresolved, stop, market and spread",
			configure: func(h *harness) {
				h.mgr.Guard = denyAll{}
				h.store.deployments[0].MaxSpread = d("0.008")
				setScript(0, map[int]strategy.Signal{10: {Action: strategy.EnterLong, StopLoss: 151}})
			},
			arrange: func(h *harness) {
				seedGateOrder(h, "seed-unknown-1", paper.BrokerName, "open", "unknown")
				h.feed.setStatus(market.StatusClosed)
			},
			intent: "skipped", reason: "entry_blocked_guard",
			events:    []gateEvent{{Kind: "skipped", Message: "entry blocked: kill switch"}},
			barResult: "skipped: entry blocked: kill switch",
			statuses:  []string{"open:unknown"},
			present:   []string{"deployment_enabled", "paper_trades", "guard_input", "guard_allowed", "guard_reason"},
			absent:    []string{"unresolved_blocked", "unresolved_input", "units", "hard_max_live_units", "live_min_paper_trades", "quote", "spread", "orders", "risk", "entry_order"},
		},
		{
			name: "unresolved before stop, market and spread",
			configure: func(h *harness) {
				h.store.deployments[0].MaxSpread = d("0.008")
				setScript(0, map[int]strategy.Signal{10: {Action: strategy.EnterLong, StopLoss: 151}})
			},
			arrange: func(h *harness) {
				seedGateOrder(h, "seed-unknown-1", paper.BrokerName, "open", "unknown")
				h.feed.setStatus(market.StatusClosed)
			},
			intent: "skipped", reason: "entry_blocked_unresolved",
			events: []gateEvent{{Kind: "skipped", Message: "entry refused: order seed-unknown-1 (open BUY USD_JPY) is unknown and unresolved; " +
				"new entries stay blocked until it is resolved (releasing the kill switch does not resume them)"}},
			barResult: "skipped: entry refused: order seed-unknown-1 (open BUY USD_JPY) is unknown and unresolved; " +
				"new entries stay blocked until it is resolved (releasing the kill switch does not resume them)",
			statuses: []string{"open:unknown"},
			present:  []string{"guard_allowed", "unresolved_blocked", "unresolved_reason", "unresolved_input"},
			absent:   []string{"units", "hard_max_live_units", "live_min_paper_trades", "quote", "spread", "orders", "risk", "entry_order"},
		},
		{
			name: "invalid stop before hard cap, live, market and spread",
			cfg:  Config{LiveMinPaperTrades: 2},
			configure: func(h *harness) {
				installGateBroker(h, "gmo")
				h.store.deployments[0].Units = d("10001")
				h.store.deployments[0].MaxSpread = d("0.008")
				setScript(0, map[int]strategy.Signal{10: {Action: strategy.EnterLong, StopLoss: 151}})
			},
			arrange: func(h *harness) { h.feed.setStatus(market.StatusClosed) },
			intent:  "skipped", reason: "invalid_stop_loss",
			events:    []gateEvent{{Kind: "skipped", Message: "entry without a valid stop-loss was refused"}},
			barResult: "skipped: entry without a valid stop-loss was refused",
			present:   []string{"guard_allowed", "unresolved_blocked"},
			absent:    []string{"units", "hard_max_live_units", "live_min_paper_trades", "quote", "spread", "orders", "risk", "entry_order"},
		},
		{
			name: "hard cap before live, market and spread",
			cfg:  Config{LiveMinPaperTrades: 2},
			configure: func(h *harness) {
				installGateBroker(h, "gmo")
				h.store.deployments[0].Units = d("10001")
				h.store.deployments[0].MaxSpread = d("0.008")
			},
			arrange: func(h *harness) { h.feed.setStatus(market.StatusClosed) },
			intent:  "skipped", reason: "hard_cap_exceeded",
			events:    []gateEvent{{Kind: "skipped", Message: "entry refused: 10001 units exceeds the hard cap of 10000 for real-money brokers"}},
			barResult: "skipped: entry refused: 10001 units exceeds the hard cap of 10000 for real-money brokers",
			present:   []string{"units", "hard_max_live_units"},
			absent:    []string{"live_min_paper_trades", "quote", "spread", "orders", "risk", "entry_order"},
		},
		{
			name: "live before quote, market and spread",
			cfg:  Config{LiveMinPaperTrades: 2},
			configure: func(h *harness) {
				installGateBroker(h, "gmo")
				h.store.deployments[0].MaxSpread = d("0.008")
				h.store.positions = append(h.store.positions, &memPosition{
					Position: Position{ID: "p1", Broker: "paper", Symbol: "USD_JPY", StrategyVersionID: "v1"},
					Closed:   true,
				})
			},
			arrange: func(h *harness) { h.feed.setStatus(market.StatusClosed) },
			intent:  "skipped", reason: "live_not_allowed",
			events: []gateEvent{{Kind: "skipped", Message: "entry refused: version v1 has 1 closed paper trades on USD_JPY; " +
				"2 are required before real-money trading"}},
			barResult: "skipped: entry refused: version v1 has 1 closed paper trades on USD_JPY; " +
				"2 are required before real-money trading",
			present: []string{"units", "live_min_paper_trades", "live_paper_trades"},
			absent:  []string{"quote", "spread", "orders", "risk", "entry_order"},
		},
		{
			name: "quote error before market, spread, order record and risk",
			cfg:  Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}},
			configure: func(h *harness) {
				gb := installGateBroker(h, paper.BrokerName)
				gb.ticksErr = errors.New("quote feed down")
				h.store.deployments[0].MaxSpread = d("0.008")
				seedDailyLoss(h)
			},
			arrange: func(h *harness) {
				seedGateOrder(h, actedOrderID(h, "open"), paper.BrokerName, "open", "filled")
				h.feed.setStatus(market.StatusClosed)
			},
			intent: "error", reason: "quote: quote feed down",
			events:    []gateEvent{{Kind: "error", Message: "quote: quote feed down"}},
			barResult: "error: quote: quote feed down",
			statuses:  []string{"open:filled"},
			present:   []string{"live_min_paper_trades", "live_check", "quote_error", "quote_error_kind"},
			absent:    []string{"quote", "spread", "max_spread", "orders", "risk", "entry_order"},
		},
		{
			name: "market not open before spread, order record and risk",
			cfg:  Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}},
			configure: func(h *harness) {
				h.store.deployments[0].MaxSpread = d("0.008")
				seedDailyLoss(h)
			},
			arrange: func(h *harness) {
				seedGateOrder(h, actedOrderID(h, "open"), paper.BrokerName, "open", "filled")
				h.feed.setStatus(market.StatusClosed)
			},
			intent: "skipped", reason: "market_not_open",
			barResult: "skipped: market CLOSE",
			statuses:  []string{"open:filled"},
			present:   []string{"quote"},
			absent:    []string{"spread", "max_spread", "orders", "risk", "entry_order"},
		},
		{
			name: "spread before order record and risk",
			cfg:  Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}},
			configure: func(h *harness) {
				h.store.deployments[0].MaxSpread = d("0.008")
				seedDailyLoss(h)
			},
			arrange: func(h *harness) {
				seedGateOrder(h, actedOrderID(h, "open"), paper.BrokerName, "open", "filled")
			},
			intent: "skipped", reason: "spread_too_wide",
			events:    []gateEvent{{Kind: "skipped", Message: "spread 0.01 is wider than the limit 0.008"}},
			barResult: "skipped: spread 0.01 is wider than the limit 0.008",
			statuses:  []string{"open:filled"},
			present:   []string{"quote", "spread", "max_spread"},
			absent:    []string{"orders", "risk", "entry_order"},
		},
		{
			name: "already acted before risk and order type",
			cfg:  Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}},
			configure: func(h *harness) {
				h.store.deployments[0].EntryOrder = EntryLimit
				seedDailyLoss(h)
			},
			arrange: func(h *harness) {
				seedGateOrder(h, actedOrderID(h, "open"), paper.BrokerName, "open", "filled")
			},
			intent: "skipped", reason: "already_acted",
			barResult: "skipped: this decision was already acted on",
			statuses:  []string{"open:filled"},
			present:   []string{"quote", "spread", "max_spread"},
			absent:    []string{"risk", "entry_order", "limit_price"},
			checkExtra: func(t *testing.T, h *harness, open map[string]any) {
				gate := decodeJSON(t, lastDecision(t, h).GateJSON)
				orders := gate["orders"].([]any)
				require.Len(t, orders, 1)
				assert.Equal(t, false, orders[0].(map[string]any)["created"])
				assert.True(t, h.logged("already exists, not sending again"))
			},
		},
		{
			name: "order record error before risk and order type",
			cfg:  Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}},
			configure: func(h *harness) {
				h.store.deployments[0].EntryOrder = EntryLimit
				seedDailyLoss(h)
			},
			arrange: func(h *harness) {
				installGateStore(h).createErr = errors.New("order store down")
			},
			intent: "error", reason: "record order: order store down",
			events:    []gateEvent{{Kind: "error", Message: "record order: order store down"}},
			barResult: "error: record order: order store down",
			present:   []string{"quote", "spread", "create_order_error", "create_order_error_kind"},
			absent:    []string{"orders", "risk", "entry_order", "limit_price"},
		},
		{
			name: "risk rejection after order record, before limit placement",
			cfg:  Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}},
			configure: func(h *harness) {
				h.store.deployments[0].EntryOrder = EntryLimit
				seedDailyLoss(h)
			},
			intent: "rejected", reason: "risk_rejected: risk: account daily_loss: lost 52 JPY today, limit 50",
			events:    []gateEvent{{Kind: "rejected", Message: "risk: account daily_loss: lost 52 JPY today, limit 50"}},
			barResult: "rejected: risk: account daily_loss: lost 52 JPY today, limit 50",
			statuses:  []string{"open:rejected"},
			present:   []string{"quote", "spread", "risk"},
			absent:    []string{"entry_order", "limit_price", "limit_wait_ns"},
			checkExtra: func(t *testing.T, h *harness, open map[string]any) {
				gate := decodeJSON(t, lastDecision(t, h).GateJSON)
				orders := gate["orders"].([]any)
				require.Len(t, orders, 1)
				assert.Equal(t, true, orders[0].(map[string]any)["created"],
					"the order row exists before risk runs, and is marked rejected")
			},
		},
		{
			name: "risk read error rejects the recorded order and errors",
			configure: func(h *harness) {
				gb := installGateBroker(h, paper.BrokerName)
				gb.assetsErr = errors.New("assets down")
				h.store.deployments[0].EntryOrder = EntryLimit
			},
			intent: "error", reason: "assets: assets down",
			events:    []gateEvent{{Kind: "error", Message: "assets: assets down"}},
			barResult: "error: assets: assets down",
			statuses:  []string{"open:rejected"},
			present:   []string{"quote", "spread", "assets_error", "assets_error_kind"},
			absent:    []string{"risk", "entry_order", "limit_price"},
		},
		{
			name: "limit placement after risk",
			configure: func(h *harness) {
				h.store.deployments[0].EntryOrder, h.store.deployments[0].LimitWait = EntryLimit, 30*time.Second
			},
			intent: "order_placed", reason: "limit_working",
			barResult: "pending: limit BUY 100 USD_JPY @ 150, waiting up to 30s",
			statuses:  []string{"open:submitted"},
			present:   []string{"quote", "spread", "risk", "entry_order", "limit_price", "limit_wait_ns"},
			checkExtra: func(t *testing.T, h *harness, open map[string]any) {
				assert.Equal(t, EntryLimit, open["entry_order"])
				assert.Equal(t, "150", open["limit_price"])
				assert.True(t, h.logged("limit entry BUY 100 USD_JPY @ 150 is working"))
			},
		},
		{
			name: "broker rejection after risk, market order",
			configure: func(h *harness) {
				gb := installGateBroker(h, paper.BrokerName)
				gb.placeOpenErr = errors.New("broker says no")
			},
			intent: "rejected", reason: "broker_rejected: broker says no",
			events:    []gateEvent{{Kind: "rejected", Message: "broker says no"}},
			barResult: "rejected: broker says no",
			statuses:  []string{"open:rejected"},
			present:   []string{"quote", "spread", "risk"},
			absent:    []string{"entry_order", "limit_price"},
		},
		{
			name:   "market entry fills after risk",
			intent: "order_placed", reason: "filled",
			events:    []gateEvent{{Kind: "opened", Message: "BUY 100 USD_JPY @ 150.01, stop 149.000 (test long)"}},
			barResult: "opened: BUY 100 USD_JPY @ 150.01, stop 149.000 (test long)",
			statuses:  []string{"open:filled"},
			present:   []string{"quote", "spread", "risk"},
			absent:    []string{"entry_order", "limit_price"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.cfg)
			setScript(0, map[int]strategy.Signal{10: long(149)})
			if tc.configure != nil {
				tc.configure(h)
			}
			h.poll(10) // warm-up
			if tc.arrange != nil {
				tc.arrange(h)
			}
			h.poll(11) // bar 10's entry signal

			d := lastDecision(t, h)
			assert.Equal(t, tc.intent, d.IntentClass)
			assert.Equal(t, tc.reason, d.IntentReason)
			assert.Equal(t, tc.events, gateEvents(h))
			require.Len(t, h.store.bars, 1)
			assert.Equal(t, tc.barResult, h.store.bars[0].Result)
			if tc.statuses == nil {
				assert.Empty(t, h.store.statuses())
			} else {
				assert.Equal(t, tc.statuses, h.store.statuses())
			}
			open := gateSectionMap(t, d, "open")
			assertGateKeys(t, open, tc.present, tc.absent)
			if tc.checkExtra != nil {
				tc.checkExtra(t, h, open)
			}
		})
	}
}

// The exit gate never consults the guard, unresolved orders, the enabled
// flag or risk: with all of them against it, the close still fills.
func TestGateCharacterizationCloseBypassesEntryGates(t *testing.T) {
	h := newHarness(t, Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 50}})
	setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.Exit}})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)
	h.events = nil

	guard := &countingGuard{allowed: false, why: "kill switch"}
	runnerOf(h).guard = guard
	h.store.deployments[0].Enabled = false
	seed := Order{ClientOrderID: "other-unknown", DeploymentID: "dep-other", Broker: paper.BrokerName,
		AccountID: "default", StrategyID: "strat-1", StrategyVersionID: "v1",
		Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: "open", Units: d("100")}
	h.store.orders[seed.ClientOrderID] = &memOrder{Order: seed, Status: "unknown"}
	h.store.orderSeq = append(h.store.orderSeq, seed.ClientOrderID)
	seedDailyLoss(h)
	h.poll(12)

	d := lastDecision(t, h)
	assert.Equal(t, "order_placed", d.IntentClass)
	assert.Equal(t, "filled", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	assert.Contains(t, gate, "close")
	assert.NotContains(t, gate, "open")
	closeGate := gateSectionMap(t, d, "close")
	assertGateKeys(t, closeGate,
		[]string{"reason", "position", "quote", "position_still_open"}, nil)
	assert.Equal(t, []gateEvent{
		{Kind: "closed", Message: "BUY USD_JPY closed @ 150 (signal), P&L -2 JPY"},
	}, gateEvents(h))
	assert.Empty(t, h.openPositions())
	assert.Equal(t, []string{"open:filled", "open:unknown", "close:filled"}, h.store.statuses())
	assert.Equal(t, 0, guard.calls)
}

// The exit gate chain: quote, market open, protective-stop cancel,
// position still open, order record, send. Each case arms later stages
// to fail as well.
func TestGateCharacterizationCloseGateOrder(t *testing.T) {
	openLong := func(t *testing.T) (*harness, *stopBroker) {
		t.Helper()
		h, sb, _ := stopHarness(t)
		setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.Exit}})
		h.poll(10)
		h.poll(11)
		require.Len(t, h.gmoPositions(), 1)
		require.Len(t, sb.activeStops(), 1)
		h.events = nil
		return h, sb
	}

	t.Run("quote error before market, stop cancel and order record", func(t *testing.T) {
		h, sb := openLong(t)
		gb := &gateBroker{Broker: sb, ticksErr: errors.New("quote feed down")}
		runnerOf(h).broker = gb
		h.feed.setStatus(market.StatusClosed)
		h.poll(12)

		d := lastDecision(t, h)
		assert.Equal(t, "error", d.IntentClass)
		assert.Equal(t, "quote: quote feed down", d.IntentReason)
		closeGate := gateSectionMap(t, d, "close")
		assertGateKeys(t, closeGate,
			[]string{"reason", "position", "quote_error", "quote_error_kind"},
			[]string{"quote", "position_still_open"})
		gate := decodeJSON(t, d.GateJSON)
		assert.NotContains(t, gate, "orders")
		assert.Equal(t, []gateEvent{
			{Kind: "error", Message: "quote: quote feed down"},
		}, gateEvents(h))
		assert.Len(t, h.gmoPositions(), 1)
		assert.Len(t, sb.activeStops(), 1, "the stop was not cancelled")
		assert.Equal(t, "", runnerOf(h).pendingExit, "a quote error does not defer the exit")
		assert.Equal(t, []string{"open:filled"}, h.store.statuses())
		require.Len(t, h.store.bars, 2)
		assert.Equal(t, "error: quote: quote feed down", h.store.bars[1].Result)
	})

	t.Run("market closed before stop cancel and order record", func(t *testing.T) {
		h, sb := openLong(t)
		h.feed.setStatus(market.StatusClosed)
		h.poll(12)

		d := lastDecision(t, h)
		assert.Equal(t, "skipped", d.IntentClass)
		assert.Equal(t, "market_closed_deferred", d.IntentReason)
		closeGate := gateSectionMap(t, d, "close")
		assertGateKeys(t, closeGate,
			[]string{"reason", "position", "quote"},
			[]string{"position_still_open"})
		gate := decodeJSON(t, d.GateJSON)
		assert.NotContains(t, gate, "orders")
		assert.Empty(t, gateEvents(h), "a deferred exit is logged, not notified")
		assert.True(t, h.logged("exit (signal) deferred, market CLOSE; will retry"))
		assert.Len(t, h.gmoPositions(), 1)
		assert.Len(t, sb.activeStops(), 1)
		assert.Equal(t, "signal", runnerOf(h).pendingExit)
		assert.Equal(t, []string{"open:filled"}, h.store.statuses())
		require.Len(t, h.store.bars, 2)
		assert.Empty(t, h.store.bars[1].Result)
	})

	t.Run("position already closed at broker before order record", func(t *testing.T) {
		h, sb := openLong(t)
		stopID := h.gmoPositions()[0].StopOrderID
		h.feed.quote("148.900", "148.910")
		sb.trigger(t, stopID) // the stop executes just before the exit signal
		runnerOf(h).cfg.ReconcileInterval = 24 * time.Hour
		h.poll(12)

		d := lastDecision(t, h)
		assert.Equal(t, "skipped", d.IntentClass)
		assert.Equal(t, "position_already_closed", d.IntentReason)
		closeGate := gateSectionMap(t, d, "close")
		assert.Equal(t, false, closeGate["position_still_open"])
		gate := decodeJSON(t, d.GateJSON)
		assert.NotContains(t, gate, "orders", "no close order is recorded by the gate")
		assert.Equal(t, []gateEvent{
			{Kind: "closed", Message: "BUY USD_JPY closed @ 148.9 (ブローカー側で決済: 逆指値など), P&L -112 JPY"},
		}, gateEvents(h))
		assert.Empty(t, h.gmoPositions())
		assert.Equal(t, 0, sb.closes, "the bot sent no close of its own")
		assert.Equal(t, []string{"open:filled", "close:filled"}, h.store.statuses(),
			"the broker's close is recorded by reconciliation")
		require.Len(t, h.store.bars, 2)
		assert.Equal(t,
			"closed: BUY USD_JPY closed @ 148.9 (ブローカー側で決済: 逆指値など), P&L -112 JPY",
			h.store.bars[1].Result)
	})

	t.Run("already acted after stop cancel", func(t *testing.T) {
		h, sb := openLong(t)
		closeID := runnerOf(h).clientOrderID(fmt.Sprint(t0.Add(11*time.Hour).Unix()), "close")
		seedGateOrder(h, closeID, "gmo", "close", "filled")
		h.poll(12)

		d := lastDecision(t, h)
		assert.Equal(t, "skipped", d.IntentClass)
		assert.Equal(t, "already_acted", d.IntentReason)
		closeGate := gateSectionMap(t, d, "close")
		assert.Equal(t, true, closeGate["position_still_open"])
		gate := decodeJSON(t, d.GateJSON)
		orders := gate["orders"].([]any)
		require.Len(t, orders, 1)
		assert.Equal(t, false, orders[0].(map[string]any)["created"])
		assert.Empty(t, gateEvents(h))
		assert.Len(t, h.gmoPositions(), 1, "the position stays; the earlier decision owns the close")
		assert.Empty(t, sb.activeStops(), "the stop was cancelled before the order record was checked")
		assert.Equal(t, 0, sb.closes)
		require.Len(t, h.store.bars, 2)
		assert.Equal(t, "skipped: this decision was already acted on", h.store.bars[1].Result)
	})

	t.Run("order record error after stop cancel", func(t *testing.T) {
		h, sb := openLong(t)
		installGateStore(h).createErr = errors.New("order store down")
		h.poll(12)

		d := lastDecision(t, h)
		assert.Equal(t, "error", d.IntentClass)
		assert.Equal(t, "record order: order store down", d.IntentReason)
		closeGate := gateSectionMap(t, d, "close")
		assertGateKeys(t, closeGate,
			[]string{"position_still_open", "create_order_error", "create_order_error_kind"}, nil)
		gate := decodeJSON(t, d.GateJSON)
		assert.NotContains(t, gate, "orders")
		assert.Equal(t, []gateEvent{
			{Kind: "error", Message: "record order: order store down"},
		}, gateEvents(h))
		assert.Len(t, h.gmoPositions(), 1)
		assert.Empty(t, sb.activeStops())
		assert.Equal(t, "", runnerOf(h).pendingExit)
		assert.Equal(t, []string{"open:filled"}, h.store.statuses())
		require.Len(t, h.store.bars, 2)
		assert.Equal(t, "error: record order: order store down", h.store.bars[1].Result)
	})

	t.Run("broker rejection defers the exit", func(t *testing.T) {
		h, sb := openLong(t)
		runnerOf(h).broker = &gateBroker{Broker: sb, placeCloseErr: errors.New("broker says no")}
		h.poll(12)

		d := lastDecision(t, h)
		assert.Equal(t, "rejected", d.IntentClass)
		assert.Equal(t, "broker_rejected: broker says no", d.IntentReason)
		closeGate := gateSectionMap(t, d, "close")
		assert.Equal(t, true, closeGate["position_still_open"])
		// The deferred exit is retried by the REST stop check inside the
		// same PollOnce, so the broker refuses a second close order too.
		// The retry's failure is only logged, not notified again.
		assert.Equal(t, []gateEvent{
			{Kind: "error", Message: "close position: broker says no"},
		}, gateEvents(h), "a rejected close surfaces as an error, unlike a rejected entry")
		assert.True(t, h.logged("stop check failed: close position: broker says no"))
		assert.Len(t, h.gmoPositions(), 1)
		assert.Empty(t, sb.activeStops())
		assert.Equal(t, "signal", runnerOf(h).pendingExit, "retried on the next poll and tick")
		assert.Equal(t, []string{"open:filled", "close:rejected", "close:rejected"}, h.store.statuses())
		require.Len(t, h.store.bars, 2)
		assert.Equal(t, "error: close position: broker says no", h.store.bars[1].Result)
	})
}

// A limit fallback re-runs the whole entry gate: with the guard on at
// expiry, the cancellation is notified first and no market order follows.
// The original decision record keeps its limit_working classification.
func TestGateCharacterizationLimitFallbackRerunsEntryGate(t *testing.T) {
	h := limitHarness(t, Config{}, func(d *Deployment) { d.LimitFallback = FallbackMarket })
	h.poll(11) // buy limit waiting
	require.Equal(t, []string{"open:submitted"}, h.store.statuses())
	runnerOf(h).guard = denyAll{}

	h.tickAfter(31 * time.Second) // expiry: cancel, then fallback entry

	assert.Equal(t, []gateEvent{
		{Kind: "cancelled", Message: "limit BUY USD_JPY @ 150: not filled within 30s"},
		{Kind: "skipped", Message: "entry blocked: kill switch"},
	}, gateEvents(h), "cancellation is notified before the fallback refusal")
	assert.Equal(t, []string{"open:cancelled"}, h.store.statuses(), "no fallback order was sent")
	assert.Empty(t, h.openPositions())
	d := lastDecision(t, h)
	assert.Equal(t, "order_placed", d.IntentClass)
	assert.Equal(t, "limit_working", d.IntentReason,
		"the fallback runs outside the bar decision; its record is unchanged")
	require.Len(t, h.store.bars, 1)
	assert.Equal(t,
		"pending: limit BUY 100 USD_JPY @ 150, waiting up to 30s"+
			" / cancelled: limit BUY USD_JPY @ 150: not filled within 30s"+
			" / skipped: entry blocked: kill switch",
		h.store.bars[0].Result)
}
