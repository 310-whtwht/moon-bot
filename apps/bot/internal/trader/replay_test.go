package trader

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/moomoo-trading/core/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hashOfJSON(t *testing.T, raw string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func decodeJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &out))
	return out
}

// A session is recorded when the strategy instance is built, with the
// warm-up bars themselves, and every judged bar gets a decision row.
func TestReplayRecordsSessionAndDecisions(t *testing.T) {
	h := newHarness(t, Config{CodeRevision: "abc123"})
	setScript(0, map[int]strategy.Signal{11: long(149)})

	h.poll(10) // warmup on bars 0..9
	require.Len(t, h.store.sessions, 1)
	sess := h.store.sessions[0]
	assert.Equal(t, "start", sess.Reason)
	assert.Equal(t, "v1", sess.StrategyVersionID)
	assert.Equal(t, "test_scripted", sess.StrategyType)
	assert.Equal(t, "abc123", sess.CodeRevision)
	assert.Equal(t, 10, sess.WarmupBars)
	require.NotNil(t, sess.WarmupFirstBar)
	require.NotNil(t, sess.WarmupLastBar)
	assert.Equal(t, t0, *sess.WarmupFirstBar)
	assert.Equal(t, t0.Add(9*time.Hour), *sess.WarmupLastBar)
	assert.Equal(t, hashOfJSON(t, sess.WarmupJSON), sess.WarmupHash)
	assert.Equal(t, hashOfJSON(t, sess.ConfigJSON), sess.ConfigHash)
	var warmup []map[string]any
	require.NoError(t, json.Unmarshal([]byte(sess.WarmupJSON), &warmup))
	require.Len(t, warmup, 10)
	assert.Equal(t, "150", warmup[0]["close"])
	assert.Empty(t, h.store.decisions, "warmup bars are session input, not decisions")

	h.poll(11) // bar 10: HOLD
	h.poll(12) // bar 11: entry, filled
	h.poll(13) // bar 12: HOLD while holding

	require.Len(t, h.store.decisions, 3)
	hold, entry, holding := h.store.decisions[0], h.store.decisions[1], h.store.decisions[2]
	for _, d := range h.store.decisions {
		assert.Equal(t, sess.ID, d.SessionID)
		assert.Equal(t, sess.ConfigHash, d.ConfigHash, "same deployment and config as the session")
		assert.Equal(t, hashOfJSON(t, d.InputJSON), d.InputHash)
		assert.Equal(t, hashOfJSON(t, d.ResultJSON), d.ResultHash)
	}

	assert.Equal(t, "HOLD", hold.Action)
	assert.Equal(t, "hold", hold.IntentClass)
	assert.Empty(t, hold.GateJSON, "HOLD needs no gate inputs")
	holdInput := decodeJSON(t, hold.InputJSON)
	assert.Nil(t, holdInput["position"])
	bar := holdInput["bar"].(map[string]any)
	assert.Equal(t, "150", bar["open"])
	assert.Equal(t, "150", bar["close"])
	assert.Empty(t, bar["data"])

	assert.Equal(t, "ENTER_LONG", entry.Action)
	assert.Equal(t, "order_placed", entry.IntentClass)
	assert.Equal(t, "filled", entry.IntentReason)
	require.Len(t, h.store.orderSeq, 1)
	assert.Equal(t, h.store.orderSeq[0], entry.ClientOrderID)
	result := decodeJSON(t, entry.ResultJSON)
	assert.Equal(t, "test long", result["reason"])
	stopLoss := result["stop_loss"].(map[string]any)["$f64"]
	assert.Equal(t, fmt.Sprintf("%016x", math.Float64bits(149)), stopLoss)

	gate := decodeJSON(t, entry.GateJSON)
	assert.Equal(t, true, gate["fresh"])
	open := gate["open"].(map[string]any)
	assert.Equal(t, true, open["guard_allowed"])
	assert.Equal(t, false, open["unresolved_blocked"])
	assert.Equal(t, float64(0), open["paper_trades"])
	quote := open["quote"].(map[string]any)
	assert.Equal(t, "150", quote["bid"])
	assert.Equal(t, "150.01", quote["ask"])
	riskGate := open["risk"].(map[string]any)
	assert.Contains(t, riskGate, "available_margin")
	assert.Contains(t, riskGate, "account_exposure")
	orders := gate["orders"].([]any)
	require.Len(t, orders, 1)
	assert.Equal(t, entry.ClientOrderID, orders[0].(map[string]any)["client_order_id"])
	assert.Equal(t, true, orders[0].(map[string]any)["created"])

	holdingInput := decodeJSON(t, holding.InputJSON)
	pos := holdingInput["position"].(map[string]any)
	assert.Equal(t, "LONG", pos["side"])
	assert.Contains(t, pos, "entry_price")
	assert.Contains(t, pos, "entry_time")
}

// Without a stamped revision the session says "unknown", never a guess.
func TestReplaySessionCodeRevisionUnknownByDefault(t *testing.T) {
	h := newHarness(t, Config{})
	h.poll(10)
	require.Len(t, h.store.sessions, 1)
	assert.Equal(t, "unknown", h.store.sessions[0].CodeRevision)
}

// A version switch starts a new session; decisions point at their own.
func TestReplayVersionSwitchStartsNewSession(t *testing.T) {
	h := newHarness(t, Config{})
	h.poll(10)
	h.poll(11)
	h.store.active["strat-1"] = "v2"
	h.poll(12) // switch + warmup; bar 11 becomes warmup input, not a decision
	h.poll(13) // bar 12 judged under v2
	require.Len(t, h.store.sessions, 2)
	assert.Equal(t, "version_switch", h.store.sessions[1].Reason)
	assert.Equal(t, "v2", h.store.sessions[1].StrategyVersionID)
	require.Len(t, h.store.decisions, 2)
	assert.Equal(t, h.store.sessions[0].ID, h.store.decisions[0].SessionID)
	assert.Equal(t, h.store.sessions[1].ID, h.store.decisions[1].SessionID)
}

// Skipped signals record their classification and gate inputs.
func TestReplayRecordsSkippedSignal(t *testing.T) {
	h := newHarness(t, Config{})
	h.mgr.Guard = denyAll{}
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	require.Len(t, h.store.decisions, 1)
	d := h.store.decisions[0]
	assert.Equal(t, "skipped", d.IntentClass)
	assert.Equal(t, "entry_blocked_guard", d.IntentReason)
	assert.Empty(t, d.ClientOrderID)
	gate := decodeJSON(t, d.GateJSON)
	open := gate["open"].(map[string]any)
	assert.Equal(t, false, open["guard_allowed"])
	assert.Equal(t, "kill switch", open["guard_reason"])
	assert.Empty(t, h.store.statuses(), "recording did not change behaviour")
}

// A stale signal is classified before the gate, with its age recorded.
func TestReplayRecordsStaleSignal(t *testing.T) {
	h := newHarness(t, Config{})
	setScript(0, map[int]strategy.Signal{10: long(149), 11: long(149)})
	h.poll(10)
	h.poll(13) // bars 10, 11, 12 judged in one batch; only the last is fresh

	require.Len(t, h.store.decisions, 3)
	assert.Equal(t, "stale_signal", h.store.decisions[0].IntentReason)
	assert.Equal(t, "stale_signal", h.store.decisions[1].IntentReason)
	gate := decodeJSON(t, h.store.decisions[0].GateJSON)
	assert.Equal(t, false, gate["fresh"])
	assert.Equal(t, float64(0), gate["batch_index"])
	assert.Equal(t, float64(3), gate["batch_count"])
	assert.Empty(t, h.store.statuses())
}

// Recording failures never block trading; they are counted and logged.
func TestReplayRecordingFailureDoesNotBlockTrading(t *testing.T) {
	h := newHarness(t, Config{})
	h.store.replayErr = errors.New("disk full")
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	assert.Equal(t, []string{"open:filled"}, h.store.statuses(), "the entry still happened")
	assert.Empty(t, h.store.sessions)
	assert.Empty(t, h.store.decisions)
	assert.True(t, h.logged("replay record session failed (1 total)"))
	assert.True(t, h.logged("replay record decision failed (2 total)"))
}

// pointData answers with a publication time (strategy.DataPoint).
type pointData struct{ calls int }

func (d *pointData) At(name string, t time.Time) (float64, bool) {
	v, _, ok := d.AtPoint(name, t)
	return v, ok
}

func (d *pointData) AtPoint(name string, t time.Time) (float64, time.Time, bool) {
	d.calls++
	if name != "x" {
		return 0, time.Time{}, false
	}
	// A different value on every call: the wrapper must keep the first.
	return float64(d.calls), t.Add(-time.Hour), true
}

// The same name read twice in one bar gets the same answer, and the
// recorded answer carries the publication time.
func TestRecordingDataKeepsFirstAnswerPerBar(t *testing.T) {
	inner := &pointData{}
	rec := newRecordingData(inner)
	at := t0.Add(10 * time.Hour)

	v1, ok1 := rec.At("x", at)
	v2, ok2 := rec.At("x", at)
	assert.True(t, ok1 && ok2)
	assert.Equal(t, v1, v2)
	assert.Equal(t, 1, inner.calls, "the second read is served from the record")

	answers := rec.snapshot()
	require.Len(t, answers, 1)
	assert.Equal(t, v1, answers[0].Value)
	assert.True(t, answers[0].HasAvailableAt)
	assert.Equal(t, at.Add(-time.Hour), answers[0].AvailableAt)

	rec.reset()
	_, _ = rec.At("x", at.Add(time.Hour))
	assert.Equal(t, 2, inner.calls, "a new bar reads again")
}

// A script's data(name) reads land in the decision record, warm-up reads
// in the session record.
func TestReplayRecordsScriptDataAnswers(t *testing.T) {
	src := `
def on_bar(bar, pos):
    x = data("x")
    y = data("missing")
    explain(num(x, digits=0))
    if pos == None and bars() > 10:
        return buy(stop=bar.close - 1, reason="data test")
    return hold()
`
	h := newHarness(t, Config{Data: &pointData{}})
	h.store.versions["v1"] = Version{ID: "v1", Type: strategy.ScriptType, Script: src}
	h.poll(10) // warmup: 10 bars, each reading x and missing
	h.poll(11) // bar 10: bars() == 11, entry

	require.Len(t, h.store.sessions, 1)
	sess := h.store.sessions[0]
	assert.Equal(t, src, sess.Script, "the script body is copied into the session")
	scriptSum := sha256.Sum256([]byte(src))
	assert.Equal(t, hex.EncodeToString(scriptSum[:]), sess.ScriptSHA256)
	var warmup []map[string]any
	require.NoError(t, json.Unmarshal([]byte(sess.WarmupJSON), &warmup))
	require.Len(t, warmup, 10)
	warmData := warmup[0]["data"].([]any)
	require.Len(t, warmData, 2, "both reads are recorded, sorted by name")
	assert.Equal(t, "missing", warmData[0].(map[string]any)["name"])
	assert.Equal(t, false, warmData[0].(map[string]any)["found"])
	assert.Equal(t, "x", warmData[1].(map[string]any)["name"])
	assert.Equal(t, true, warmData[1].(map[string]any)["found"])
	assert.NotNil(t, warmData[1].(map[string]any)["available_at"])

	require.Len(t, h.store.decisions, 1)
	d := h.store.decisions[0]
	assert.Equal(t, "order_placed", d.IntentClass)
	input := decodeJSON(t, d.InputJSON)
	data := input["bar"].(map[string]any)["data"].([]any)
	require.Len(t, data, 2)
}

// Canonical JSON is deterministic: map order never changes the hash, and
// floats enter as bit patterns.
func TestCanonicalHashIsDeterministic(t *testing.T) {
	a := map[string]any{"b": canonFloat(0.1), "a": []any{1, "x"}}
	b := map[string]any{"a": []any{1, "x"}, "b": canonFloat(0.1)}
	ha, rawA, err := hashCanonical(a)
	require.NoError(t, err)
	hb, rawB, err := hashCanonical(b)
	require.NoError(t, err)
	assert.Equal(t, ha, hb)
	assert.Equal(t, rawA, rawB)
	assert.Equal(t, hashOfJSON(t, string(rawA)), ha)

	// -0.0 and 0.0 differ as bit patterns and must hash differently.
	hNeg, _, err := hashCanonical(map[string]any{"v": canonFloat(math.Copysign(0, -1))})
	require.NoError(t, err)
	hPos, _, err := hashCanonical(map[string]any{"v": canonFloat(0)})
	require.NoError(t, err)
	assert.NotEqual(t, hNeg, hPos)
}

