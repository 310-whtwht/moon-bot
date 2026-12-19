package trader

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/paper"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R3a: a guard refusal records the switch rows it was decided from, not
// only the refusal message. The short-circuit order is preserved: the
// unresolved check never ran, so its input is absent, not zero.
func TestReplayR3aGuardInputRecorded(t *testing.T) {
	h := newHarness(t, Config{})
	ops := withOps(h)
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	ops.set(KillSwitch{Scope: GlobalScope, Active: true, ClosePositions: true, Reason: "様子見"})
	h.poll(11)

	require.Len(t, h.store.decisions, 1)
	d := h.store.decisions[0]
	assert.Equal(t, "entry_blocked_guard", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	open := gate["open"].(map[string]any)
	gi := open["guard_input"].(map[string]any)
	assert.Equal(t, true, gi["detail_available"])
	assert.Equal(t, false, gi["env_active"])
	assert.Equal(t, true, gi["switches_read"])
	switches := gi["switches"].([]any)
	require.Len(t, switches, 1)
	sw := switches[0].(map[string]any)
	assert.Equal(t, GlobalScope, sw["scope"])
	assert.Equal(t, true, sw["active"])
	assert.Equal(t, true, sw["close_positions"])
	assert.Equal(t, "様子見", sw["reason"])
	assert.NotContains(t, open, "unresolved_input", "guard short-circuits before the unresolved check")
	cw := gate["check_working"].(map[string]any)
	assert.Equal(t, false, cw["target_present"])
	assert.Equal(t, "none", cw["outcome"])
	assert.Equal(t, "", gate["pending_exit_before"])
	assert.Equal(t, "", gate["pending_exit_after"])
	assert.Empty(t, h.store.statuses(), "recording did not change behaviour")
}

// The environment switch short-circuits before the store is read; the
// record says so instead of claiming there were no switch rows.
func TestReplayR3aGuardEnvSwitchRecorded(t *testing.T) {
	h := newHarness(t, Config{})
	ops := withOps(h)
	h.mgr.Guard = SwitchGuard{Store: ops, EnvActive: true}
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	require.Len(t, h.store.decisions, 1)
	gate := decodeJSON(t, h.store.decisions[0].GateJSON)
	gi := gate["open"].(map[string]any)["guard_input"].(map[string]any)
	assert.Equal(t, true, gi["env_active"])
	assert.Equal(t, false, gi["switches_read"])
	assert.Empty(t, gi["switches"])
}

// A guard read failure records the error and its kind, fail-closed as before.
func TestReplayR3aGuardReadErrorKindRecorded(t *testing.T) {
	h := newHarness(t, Config{})
	ops := withOps(h)
	ops.killErr = errors.New("db down")
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	require.Len(t, h.store.decisions, 1)
	assert.Equal(t, "entry_blocked_guard", h.store.decisions[0].IntentReason)
	gate := decodeJSON(t, h.store.decisions[0].GateJSON)
	gi := gate["open"].(map[string]any)["guard_input"].(map[string]any)
	assert.Equal(t, true, gi["switches_read"])
	assert.Contains(t, gi["read_error"], "db down")
	assert.Equal(t, "read_failure", gi["read_error_kind"])
}

// An unresolved order blocking entry records the count and the first
// order's identity. A guard without input detail records that fact.
func TestReplayR3aUnresolvedInputRecorded(t *testing.T) {
	h := newHarness(t, Config{})
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10) // runner loaded; seed the leftover after start-up scan
	seed := Order{ClientOrderID: "seed-unknown-1", DeploymentID: "dep-00000001",
		Broker: paper.BrokerName, AccountID: "default", StrategyID: "strat-1",
		StrategyVersionID: "v1", Symbol: "USD_JPY", Side: broker.SideBuy,
		SettleType: "open", Units: d("100")}
	h.store.orders[seed.ClientOrderID] = &memOrder{Order: seed, Status: "unknown"}
	h.store.orderSeq = append(h.store.orderSeq, seed.ClientOrderID)
	h.poll(11)

	require.Len(t, h.store.decisions, 1)
	d := h.store.decisions[0]
	assert.Equal(t, "entry_blocked_unresolved", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	open := gate["open"].(map[string]any)
	assert.Equal(t, false, open["guard_input"].(map[string]any)["detail_available"],
		"AllowAll cannot report its input; the record says so")
	ui := open["unresolved_input"].(map[string]any)
	assert.Equal(t, float64(1), ui["count"])
	first := ui["first"].(map[string]any)
	assert.Equal(t, "seed-unknown-1", first["client_order_id"])
	assert.Equal(t, "open", first["settle_type"])
	assert.Equal(t, "BUY", first["side"])
	assert.Equal(t, "USD_JPY", first["symbol"])
	assert.Equal(t, "unknown", first["status"])
}

// A deferred close records the full position entity and the pendingExit
// transition around the decision.
func TestReplayR3aClosePositionAndPendingExitRecorded(t *testing.T) {
	h := newHarness(t, Config{})
	setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.Exit}})
	h.poll(10)
	h.poll(11) // entry filled
	require.Len(t, h.openPositions(), 1)
	h.feed.setStatus(market.StatusClosed)
	h.poll(12) // exit signal, market closed: deferred

	require.Len(t, h.store.decisions, 2)
	d := h.store.decisions[1]
	assert.Equal(t, "market_closed_deferred", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	assert.Equal(t, "", gate["pending_exit_before"])
	assert.Equal(t, "signal", gate["pending_exit_after"])
	pos := gate["close"].(map[string]any)["position"].(map[string]any)
	assert.Equal(t, paper.BrokerName, pos["broker"])
	assert.Equal(t, "default", pos["account_id"])
	assert.Equal(t, "USD_JPY", pos["symbol"])
	assert.Equal(t, "BUY", pos["side"])
	assert.Equal(t, "100", pos["units"])
	assert.Equal(t, "150.01", pos["open_price"])
	assert.Equal(t, "v1", pos["strategy_version_id"])
	assert.Contains(t, pos, "stop_order_id")
	assert.Contains(t, pos, "opened_at")
	assert.Len(t, h.openPositions(), 1, "the position is still open; recording changed nothing")
}

// A new signal replacing a waiting limit entry records how the waiting
// entry resolved (cancelled, with its identity) on the new bar's decision.
func TestReplayR3aCheckWorkingOutcomeRecorded(t *testing.T) {
	h := limitHarness(t, Config{}, func(d *Deployment) { d.LimitWait = 2 * time.Hour })
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(11) // buy limit waiting
	require.Equal(t, []string{"open:submitted"}, h.store.statuses())
	h.poll(12) // short signal: buy withdrawn first

	require.Len(t, h.store.decisions, 2)
	gate := decodeJSON(t, h.store.decisions[1].GateJSON)
	assert.Equal(t, true, gate["working_entry"])
	cw := gate["check_working"].(map[string]any)
	assert.Equal(t, true, cw["target_present"])
	assert.Equal(t, "cancelled", cw["outcome"])
	assert.Equal(t, true, cw["checked"])
	target := cw["target"].(map[string]any)
	assert.Equal(t, h.store.orderSeq[0], target["client_order_id"])
	assert.Equal(t, "BUY", target["side"])
	assert.Equal(t, "150", target["limit_price"])
	assert.Equal(t, []string{"open:cancelled", "open:submitted"}, h.store.statuses())
}

// Recorded errors carry a kind code beside the message; a paper-trade
// count failure is recorded and still does not affect the entry.
func TestReplayR3aErrorKindRecorded(t *testing.T) {
	h := newHarness(t, Config{})
	h.store.paperCountErr = errors.New("count failed")
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	require.Len(t, h.store.decisions, 1)
	assert.Equal(t, "filled", h.store.decisions[0].IntentReason)
	gate := decodeJSON(t, h.store.decisions[0].GateJSON)
	open := gate["open"].(map[string]any)
	assert.Contains(t, open["paper_trades_error"], "count failed")
	assert.Equal(t, "read_failure", open["paper_trades_error_kind"])
	ui := open["unresolved_input"].(map[string]any)
	assert.Equal(t, float64(0), ui["count"])
	assert.Nil(t, ui["first"])
}

// Error kinds come from sentinel identity, never from message text.
func TestErrorKindClassification(t *testing.T) {
	assert.Equal(t, "no_quote", errorKind(fmt.Errorf("quote: %w for USD_JPY", errNoQuote), "broker_read_failure"))
	assert.Equal(t, "unknown_result", errorKind(fmt.Errorf("send: %w", broker.ErrUnknownResult), "other"))
	assert.Equal(t, "unknown_result", errorKind(errUnresolved, "other"))
	assert.Equal(t, "partial_fill", errorKind(errPartialFill, "other"))
	assert.Equal(t, "not_supported", errorKind(broker.ErrNotSupported, "other"))
	assert.Equal(t, "read_failure", errorKind(errors.New("db down"), "read_failure"))
	assert.Equal(t, "other", errorKind(errors.New("???"), ""))
}

// The working-outcome record distinguishes filled (with partial flag),
// continued and error, and carries the error kind.
func TestWorkingOutcomeCanonical(t *testing.T) {
	r := &Runner{}
	w := &workingEntry{order: Order{ClientOrderID: "c1", Symbol: "USD_JPY"},
		brokerOrderID: "b1", side: broker.SideBuy, limit: d("150")}
	r.noteWorkingOutcome(w, "filled", true, nil)
	r.lastWorking.partial = true
	m := r.lastWorking.canonical()
	assert.Equal(t, "filled", m["outcome"])
	assert.Equal(t, true, m["partial"])
	assert.Equal(t, "b1", m["target"].(map[string]any)["broker_order_id"])

	r.noteWorkingOutcome(w, "error", true, errUnresolved)
	m = r.lastWorking.canonical()
	assert.Equal(t, "error", m["outcome"])
	assert.Equal(t, "unknown_result", m["error_kind"])

	var none *workingOutcome
	m = none.canonical()
	assert.Equal(t, false, m["target_present"])
	assert.Equal(t, "none", m["outcome"])
}
