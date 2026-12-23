package trader

import (
	"encoding/json"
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

// mutateGate rewrites a decision's gate record through fn, as a record
// that had always looked that way (gate_json carries no hash).
func mutateGate(t *testing.T, d DecisionRecord, fn func(gate map[string]any)) DecisionRecord {
	t.Helper()
	gate := decodeJSON(t, d.GateJSON)
	fn(gate)
	raw, err := json.Marshal(gate)
	require.NoError(t, err)
	d.GateJSON = string(raw)
	return d
}

// limitGateHarness is limitHarness with the production guard attached
// before the runner is created, so gate records carry the guard input.
func limitGateHarness(t *testing.T, limitWait time.Duration) *harness {
	t.Helper()
	h := newHarness(t, Config{})
	withOps(h)
	d := &h.store.deployments[0]
	d.EntryOrder, d.LimitWait = EntryLimit, limitWait
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	return h
}

func gateSection(gate map[string]any, name string) map[string]any {
	return gate[name].(map[string]any)
}

// The recorded gate inputs reproduce the recorded intent, reason code
// and order plan, for HOLD and entry decisions alike.
func TestGateReplayMatchesRecordedDecisions(t *testing.T) {
	sessions, decisions := recordedSession(t)
	report := VerifyReplay(sessions, decisions, ReplayOptions{CurrentRevision: "abc123"})
	require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 4, report.GateChecked)
	assert.Equal(t, 4, report.GateCounts[ReplayMatch])
	for _, o := range report.Outcomes {
		assert.True(t, o.GateChecked)
		assert.True(t, o.GateMatched)
		assert.Equal(t, ReplayMatch, o.GateClass)
		assert.Empty(t, o.GateDetail)
	}
}

// A guard refusal replays from the recorded switch rows. Tampering the
// recorded input so the replayed verdict flips is nondeterminism with
// the same code revision, code_change with a different known revision.
func TestGateReplayGuardBlockedAndTampered(t *testing.T) {
	h := newHarness(t, Config{CodeRevision: "abc123"})
	ops := withOps(h)
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	ops.set(KillSwitch{Scope: GlobalScope, Active: true, Reason: "様子見"})
	h.poll(11)
	require.Len(t, h.store.decisions, 1)
	require.Equal(t, "entry_blocked_guard", h.store.decisions[0].IntentReason)

	report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{CurrentRevision: "abc123"})
	require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 1, report.GateCounts[ReplayMatch])

	tampered := mutateGate(t, h.store.decisions[0], func(gate map[string]any) {
		gi := gateSection(gate, "open")["guard_input"].(map[string]any)
		gi["switches"].([]any)[0].(map[string]any)["active"] = false
	})
	same := VerifyReplay(h.store.sessions, []DecisionRecord{tampered}, ReplayOptions{CurrentRevision: "abc123"})
	assert.Equal(t, ReplayNondeterminism, same.Outcomes[0].GateClass)
	assert.Equal(t, ReplayNondeterminism, same.Outcomes[0].Class)
	assert.Contains(t, same.Outcomes[0].GateDetail, "guard verdict")
	assert.Equal(t, 1, same.Counts[ReplayNondeterminism], "counted once, not per layer")

	changed := VerifyReplay(h.store.sessions, []DecisionRecord{tampered}, ReplayOptions{CurrentRevision: "def456"})
	assert.Equal(t, ReplayCodeChange, changed.Outcomes[0].GateClass)
	assert.Equal(t, ReplayCodeChange, changed.Outcomes[0].Class)
}

// Missing injection: each gate input the replay reaches, removed from
// the record, classifies the decision input_missing — once, in both
// the decision counts and the gate counts.
func TestGateReplayMissingInputs(t *testing.T) {
	sessions, decisions := recordedSession(t)
	entry := decisions[2]
	require.Equal(t, "ENTER_LONG", entry.Action)

	cases := map[string]func(gate map[string]any){
		"guard_input": func(gate map[string]any) {
			delete(gateSection(gate, "open"), "guard_input")
		},
		"unresolved_input": func(gate map[string]any) {
			delete(gateSection(gate, "open"), "unresolved_input")
		},
		"quote": func(gate map[string]any) {
			delete(gateSection(gate, "open"), "quote")
		},
		"risk": func(gate map[string]any) {
			delete(gateSection(gate, "open"), "risk")
		},
		"orders": func(gate map[string]any) {
			delete(gate, "orders")
		},
		"check_working": func(gate map[string]any) {
			delete(gate, "check_working")
		},
		"pending_exit_before": func(gate map[string]any) {
			delete(gate, "pending_exit_before")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			kept := append([]DecisionRecord{}, decisions...)
			kept[2] = mutateGate(t, entry, mutate)
			report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
			o := report.Outcomes[2]
			assert.True(t, o.Matched, "layer 1 still reproduces")
			assert.True(t, o.GateChecked)
			assert.Equal(t, ReplayInputMissing, o.GateClass, "detail: %s", o.GateDetail)
			assert.Equal(t, ReplayInputMissing, o.Class)
			assert.Equal(t, 1, report.Counts[ReplayInputMissing])
			assert.Equal(t, 1, report.GateCounts[ReplayInputMissing])
			assert.Equal(t, 3, report.GateCounts[ReplayMatch])
		})
	}

	t.Run("gate_json empty", func(t *testing.T) {
		kept := append([]DecisionRecord{}, decisions...)
		kept[2].GateJSON = ""
		report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
		assert.Equal(t, ReplayInputMissing, report.Outcomes[2].GateClass)
		assert.Contains(t, report.Outcomes[2].GateDetail, "gate_json is empty")
	})
}

// A layer-1 mismatch is not gate-checked: one failure, one count.
func TestGateReplaySkippedWhenLayer1Mismatches(t *testing.T) {
	sessions, decisions := recordedSession(t)
	kept := append([]DecisionRecord{}, decisions...)
	result := decodeJSON(t, kept[2].ResultJSON)
	result["detail"] = "different"
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var generic map[string]any
	require.NoError(t, json.Unmarshal(raw, &generic))
	hash, canonical, err := hashCanonical(generic)
	require.NoError(t, err)
	kept[2].ResultJSON, kept[2].ResultHash = string(canonical), hash

	report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
	o := report.Outcomes[2]
	assert.Equal(t, ReplayNondeterminism, o.Class)
	assert.False(t, o.GateChecked)
	assert.Contains(t, o.GateDetail, "not checked")
	assert.Equal(t, 3, report.GateChecked)
	assert.Equal(t, 3, report.GateCounts[ReplayMatch])
	assert.Equal(t, 1, report.Counts[ReplayNondeterminism])
}

// Reversal replays close then open in order; a plain exit replays the
// close alone.
func TestGateReplayReversalAndExit(t *testing.T) {
	h := newHarness(t, Config{})
	withOps(h)
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151), 12: {Action: strategy.Exit}})
	h.poll(10)
	h.poll(11) // entry long
	h.poll(12) // reversal: close long, open short
	h.poll(13) // exit: close short
	require.Len(t, h.store.decisions, 3)
	gate := decodeJSON(t, h.store.decisions[1].GateJSON)
	assert.Contains(t, gate, "close")
	assert.Contains(t, gate, "open")

	report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
	require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 3, report.GateCounts[ReplayMatch])
}

// A close that does not happen (market closed) has no open section,
// and that absence is the match condition for the reversal.
func TestGateReplayCloseDeferredHasNoOpen(t *testing.T) {
	h := newHarness(t, Config{})
	withOps(h)
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(10)
	h.poll(11) // entry long
	h.feed.setStatus(market.StatusClosed)
	h.poll(12) // reversal signal, market closed: close deferred
	require.Len(t, h.store.decisions, 2)
	d := h.store.decisions[1]
	assert.Equal(t, "market_closed_deferred", d.IntentReason)
	gate := decodeJSON(t, d.GateJSON)
	assert.Contains(t, gate, "close")
	assert.NotContains(t, gate, "open")

	report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
	require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 2, report.GateCounts[ReplayMatch])
}

// Routing refusals and stale signals replay without any section.
func TestGateReplayRoutingAndStale(t *testing.T) {
	t.Run("exit without position and already holding", func(t *testing.T) {
		h := newHarness(t, Config{})
		withOps(h)
		setScript(0, map[int]strategy.Signal{10: {Action: strategy.Exit}, 11: long(149), 12: long(149)})
		h.poll(10)
		h.poll(11)
		h.poll(12)
		h.poll(13)
		require.Len(t, h.store.decisions, 3)
		assert.Equal(t, "exit_without_position", h.store.decisions[0].IntentReason)
		assert.Equal(t, "already_holding_same_side", h.store.decisions[2].IntentReason)
		report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
		require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
		assert.Equal(t, 3, report.GateCounts[ReplayMatch])
	})

	t.Run("stale", func(t *testing.T) {
		h := newHarness(t, Config{})
		withOps(h)
		setScript(0, map[int]strategy.Signal{10: long(149)})
		h.poll(10)
		h.poll(13) // bars 10..12 judged together; bar 10 is not last
		require.Len(t, h.store.decisions, 3)
		assert.Equal(t, "stale_signal", h.store.decisions[0].IntentReason)
		report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
		require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
		assert.Equal(t, 3, report.GateCounts[ReplayMatch])
	})
}

// Entry refusals at each short-circuit point replay, including the
// absence of inputs beyond the stopping point.
func TestGateReplayEntryRefusals(t *testing.T) {
	t.Run("spread too wide", func(t *testing.T) {
		h := newHarness(t, Config{})
		withOps(h)
		h.store.deployments[0].MaxSpread = d("0.001")
		setScript(0, map[int]strategy.Signal{10: long(149)})
		h.poll(10)
		h.poll(11)
		require.Equal(t, "spread_too_wide", h.store.decisions[0].IntentReason)
		report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
		require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	})

	t.Run("market not open", func(t *testing.T) {
		h := newHarness(t, Config{})
		withOps(h)
		setScript(0, map[int]strategy.Signal{10: long(149)})
		h.poll(10)
		h.feed.setStatus(market.StatusClosed)
		h.poll(11)
		require.Equal(t, "market_not_open", h.store.decisions[0].IntentReason)
		report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
		require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	})

	t.Run("unresolved blocked", func(t *testing.T) {
		h := newHarness(t, Config{})
		withOps(h)
		setScript(0, map[int]strategy.Signal{10: long(149)})
		h.poll(10)
		seed := Order{ClientOrderID: "seed-unknown-1", DeploymentID: "dep-00000001",
			Broker: paper.BrokerName, AccountID: "default", StrategyID: "strat-1",
			StrategyVersionID: "v1", Symbol: "USD_JPY", Side: broker.SideBuy,
			SettleType: "open", Units: d("100")}
		h.store.orders[seed.ClientOrderID] = &memOrder{Order: seed, Status: "unknown"}
		h.store.orderSeq = append(h.store.orderSeq, seed.ClientOrderID)
		h.poll(11)
		require.Equal(t, "entry_blocked_unresolved", h.store.decisions[0].IntentReason)
		report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
		require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	})

	t.Run("risk rejected", func(t *testing.T) {
		h := newHarness(t, Config{AccountLimits: risk.Limits{MaxUnitsPerPosition: 50}})
		withOps(h)
		setScript(0, map[int]strategy.Signal{10: long(149)})
		h.poll(10)
		h.poll(11)
		require.Equal(t, "rejected", h.store.decisions[0].IntentClass)
		assert.Contains(t, h.store.decisions[0].IntentReason, "risk_rejected: ")
		report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
		require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	})
}

// A limit entry's plan (price and wait) replays; a tampered recorded
// limit price is a mismatch.
func TestGateReplayLimitEntry(t *testing.T) {
	h := limitGateHarness(t, 30*time.Second)
	h.poll(11) // buy limit waiting at the BID
	require.Len(t, h.store.decisions, 1)
	require.Equal(t, "limit_working", h.store.decisions[0].IntentReason)

	report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
	require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 1, report.GateCounts[ReplayMatch])

	tampered := mutateGate(t, h.store.decisions[0], func(gate map[string]any) {
		gateSection(gate, "open")["limit_price"] = "149"
	})
	bad := VerifyReplay(h.store.sessions, []DecisionRecord{tampered}, ReplayOptions{})
	assert.Equal(t, ReplayNondeterminism, bad.Outcomes[0].GateClass)
	assert.Contains(t, bad.Outcomes[0].GateDetail, "limit_price")
}

// A waiting limit entry cancelled by a newer signal records its
// resolution on the new decision; the gate replays around it.
func TestGateReplayCheckWorkingCancelled(t *testing.T) {
	h := limitGateHarness(t, 2*time.Hour)
	setScript(0, map[int]strategy.Signal{10: long(149), 11: short(151)})
	h.poll(11) // buy limit waiting
	h.poll(12) // short signal: buy withdrawn first, then short limit
	require.Len(t, h.store.decisions, 2)
	report := VerifyReplay(h.store.sessions, h.store.decisions, ReplayOptions{})
	require.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 2, report.GateCounts[ReplayMatch])
}

// The recorded order list is matched against the recomputed client
// order ID and plan: tampered units mismatch, a tampered ID leaves the
// expected order unrecorded (input_missing).
func TestGateReplayOrderListMatching(t *testing.T) {
	sessions, decisions := recordedSession(t)
	entry := decisions[2]

	units := mutateGate(t, entry, func(gate map[string]any) {
		gate["orders"].([]any)[0].(map[string]any)["units"] = "200"
	})
	kept := append([]DecisionRecord{}, decisions...)
	kept[2] = units
	report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
	assert.Equal(t, ReplayNondeterminism, report.Outcomes[2].GateClass)
	assert.Contains(t, report.Outcomes[2].GateDetail, "replayed plan")

	id := mutateGate(t, entry, func(gate map[string]any) {
		gate["orders"].([]any)[0].(map[string]any)["client_order_id"] = "tampered-id"
	})
	kept[2] = id
	report = VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
	assert.Equal(t, ReplayInputMissing, report.Outcomes[2].GateClass)
	assert.Contains(t, report.Outcomes[2].GateDetail, "not in the recorded order list")
}

// Synthetic short-circuit records: deployment disabled, already acted
// and a quote error each stop at their point, with no inputs recorded
// beyond it.
func TestGateReplaySyntheticShortCircuits(t *testing.T) {
	sessions, decisions := recordedSession(t)
	entry := decisions[2]

	t.Run("deployment disabled", func(t *testing.T) {
		d := mutateGate(t, entry, func(gate map[string]any) {
			gate["deployment"].(map[string]any)["enabled"] = false
			open := gateSection(gate, "open")
			for key := range open {
				if key != "side" && key != "stop_distance" && key != "at_market" && key != "deployment_enabled" {
					delete(open, key)
				}
			}
			open["deployment_enabled"] = false
			delete(gate, "orders")
		})
		d.IntentClass, d.IntentReason, d.ClientOrderID = "skipped", "deployment_disabled", ""
		kept := append([]DecisionRecord{}, decisions...)
		kept[2] = d
		report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
		assert.Equal(t, ReplayMatch, report.Outcomes[2].GateClass, "detail: %s", report.Outcomes[2].GateDetail)
	})

	t.Run("already acted", func(t *testing.T) {
		d := mutateGate(t, entry, func(gate map[string]any) {
			gate["orders"].([]any)[0].(map[string]any)["created"] = false
			delete(gateSection(gate, "open"), "risk")
		})
		d.IntentClass, d.IntentReason, d.ClientOrderID = "skipped", "already_acted", ""
		kept := append([]DecisionRecord{}, decisions...)
		kept[2] = d
		report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
		assert.Equal(t, ReplayMatch, report.Outcomes[2].GateClass, "detail: %s", report.Outcomes[2].GateDetail)
	})

	t.Run("quote error", func(t *testing.T) {
		d := mutateGate(t, entry, func(gate map[string]any) {
			open := gateSection(gate, "open")
			delete(open, "quote")
			delete(open, "spread")
			delete(open, "max_spread")
			delete(open, "risk")
			open["quote_error"] = "quote: no tick for USD_JPY"
			open["quote_error_kind"] = "no_quote"
			delete(gate, "orders")
		})
		d.IntentClass, d.IntentReason, d.ClientOrderID = "error", "quote: no tick for USD_JPY", ""
		kept := append([]DecisionRecord{}, decisions...)
		kept[2] = d
		report := VerifyReplay(sessions, kept, ReplayOptions{CurrentRevision: "abc123"})
		assert.Equal(t, ReplayMatch, report.Outcomes[2].GateClass, "detail: %s", report.Outcomes[2].GateDetail)
	})
}

// An open_fallback section recorded in the same decision replays after
// the open section, with its own recomputed client order ID.
func TestGateReplayFallbackSection(t *testing.T) {
	h := limitGateHarness(t, 30*time.Second)
	h.poll(11)
	require.Len(t, h.store.decisions, 1)
	d := h.store.decisions[0]
	tag := fmt.Sprintf("%d", d.BarTime.Unix())
	fallbackID := fmt.Sprintf("%s-%sm-open", deploymentKey(d.DeploymentID), tag)
	d = mutateGate(t, d, func(gate map[string]any) {
		open := gateSection(gate, "open")
		fallback := map[string]any{}
		for key, value := range open {
			fallback[key] = value
		}
		fallback["at_market"] = true
		delete(fallback, "entry_order")
		delete(fallback, "limit_price")
		delete(fallback, "limit_wait_ns")
		gate["open_fallback"] = fallback
		orders := gate["orders"].([]any)
		gate["orders"] = append(orders, map[string]any{
			"client_order_id": fallbackID, "settle_type": "open",
			"side": "BUY", "units": "100", "created": true,
		})
	})
	d.IntentClass, d.IntentReason, d.ClientOrderID = "order_placed", "filled", fallbackID
	report := VerifyReplay(h.store.sessions, []DecisionRecord{d}, ReplayOptions{})
	assert.Equal(t, ReplayMatch, report.Outcomes[0].GateClass, "detail: %s", report.Outcomes[0].GateDetail)
}
