package trader

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/moomoo-trading/core/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordedSession runs a script strategy that reads data(name) through
// the harness and returns the real R0 records it produced, so the replay
// tests verify against the recording format as written, not a copy of it.
func recordedSession(t *testing.T) ([]StrategySession, []DecisionRecord) {
	t.Helper()
	src := `
def on_bar(bar, pos):
    x = data("x")
    y = data("missing")
    explain(num(x, digits=0))
    if pos == None and bars() > 12:
        return buy(stop=bar.close - 1, reason="data test")
    return hold()
`
	h := newHarness(t, Config{Data: &pointData{}, CodeRevision: "abc123"})
	// The production guard, so the gate record carries the guard input
	// entity the layer-2 replay re-runs (R3c); AllowAll cannot report it.
	withOps(h)
	h.store.versions["v1"] = Version{ID: "v1", Type: strategy.ScriptType, Script: src}
	h.poll(10) // warm-up on bars 0..9
	h.poll(11) // bar 10: HOLD
	h.poll(12) // bar 11: HOLD
	h.poll(13) // bar 12: entry (bars() == 13)
	h.poll(14) // bar 13: HOLD while holding
	require.Len(t, h.store.sessions, 1)
	require.Len(t, h.store.decisions, 4)
	return h.store.sessions, h.store.decisions
}

func barDecisionsOf(decisions []DecisionRecord) map[time.Time]string {
	out := map[time.Time]string{}
	for _, d := range decisions {
		out[d.BarTime] = d.Action
	}
	return out
}

// The recorded inputs reproduce the recorded decisions.
func TestVerifyReplayMatchesRecordedDecisions(t *testing.T) {
	sessions, decisions := recordedSession(t)
	report := VerifyReplay(sessions, decisions, ReplayOptions{
		CurrentRevision: "abc123",
		BarDecisions:    barDecisionsOf(decisions),
	})
	assert.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 1, report.Sessions)
	assert.Equal(t, 4, report.Counted)
	assert.Equal(t, 4, report.Counts[ReplayMatch])
	for _, o := range report.Outcomes {
		assert.True(t, o.Matched)
		assert.Empty(t, o.Detail)
	}
}

// A period starting mid-session still replays from the warm-up; earlier
// decisions prime the state but are not counted.
func TestVerifyReplayFromMidSession(t *testing.T) {
	sessions, decisions := recordedSession(t)
	report := VerifyReplay(sessions, decisions, ReplayOptions{
		From: decisions[2].BarTime,
	})
	assert.True(t, report.OK(), "outcomes: %+v", report.Outcomes)
	assert.Equal(t, 2, report.Counted)
	assert.Equal(t, 2, report.Priming)
}

// Missing injection: no session row.
func TestVerifyReplayMissingSession(t *testing.T) {
	_, decisions := recordedSession(t)
	report := VerifyReplay(nil, decisions, ReplayOptions{})
	assert.False(t, report.OK())
	assert.Equal(t, 4, report.Counts[ReplayInputMissing])
}

// Missing injection: a decision row is gone but bar_decisions has the
// bar. The gap is input_missing; the rest still verify because the
// script's state does not depend on the missing bar's signal.
func TestVerifyReplayMissingDecisionRow(t *testing.T) {
	sessions, decisions := recordedSession(t)
	barDecisions := barDecisionsOf(decisions)
	kept := append([]DecisionRecord{}, decisions[:1]...)
	kept = append(kept, decisions[2:]...)
	report := VerifyReplay(sessions, kept, ReplayOptions{BarDecisions: barDecisions})
	assert.Equal(t, 4, report.Counted)
	assert.Equal(t, 1, report.Counts[ReplayInputMissing], "outcomes: %+v", report.Outcomes)
	for _, o := range report.Outcomes {
		if o.Class == ReplayInputMissing {
			assert.Equal(t, decisions[1].BarTime, o.Decision.BarTime)
		}
	}
}

// Missing injection: a data answer is removed from a decision input
// (hash repaired, as if the record had always lacked it). That decision
// and everything after it in the session is input_missing, because the
// strategy state can no longer be trusted to match.
func TestVerifyReplayMissingDataAnswer(t *testing.T) {
	sessions, decisions := recordedSession(t)
	decisions = append([]DecisionRecord{}, decisions...)
	input := decodeJSON(t, decisions[0].InputJSON)
	bar := input["bar"].(map[string]any)
	data := bar["data"].([]any)
	kept := data[:0]
	for _, item := range data {
		if item.(map[string]any)["name"] != "x" {
			kept = append(kept, item)
		}
	}
	bar["data"] = kept
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	// The stored form is canonical JSON; re-canonicalise through the
	// same helper the recorder uses so only the missing answer differs.
	var generic map[string]any
	require.NoError(t, json.Unmarshal(raw, &generic))
	hash, canonical, err := hashCanonical(generic)
	require.NoError(t, err)
	decisions[0].InputJSON, decisions[0].InputHash = string(canonical), hash

	report := VerifyReplay(sessions, decisions, ReplayOptions{})
	assert.Equal(t, 4, report.Counts[ReplayInputMissing], "outcomes: %+v", report.Outcomes)
	assert.Contains(t, report.Outcomes[0].Detail, "no recorded data answer for x")
}

// A stored record revised after the fact no longer hashes to its hash.
func TestVerifyReplayRevisedRecordIsDataRevision(t *testing.T) {
	sessions, decisions := recordedSession(t)
	decisions = append([]DecisionRecord{}, decisions...)
	result := decodeJSON(t, decisions[0].ResultJSON)
	result["detail"] = "tampered"
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	decisions[0].ResultJSON = string(raw) // hash deliberately not repaired

	report := VerifyReplay(sessions, decisions, ReplayOptions{})
	assert.Equal(t, ReplayDataRevision, report.Outcomes[0].Class)
	assert.Equal(t, 3, report.Counts[ReplayMatch], "later decisions are unaffected")
}

// A result that differs with intact inputs and the same code revision
// is nondeterminism; with a different known revision it is code_change.
func TestVerifyReplayResultMismatchClassification(t *testing.T) {
	sessions, decisions := recordedSession(t)
	decisions = append([]DecisionRecord{}, decisions...)
	result := decodeJSON(t, decisions[0].ResultJSON)
	result["detail"] = "different"
	var generic map[string]any
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &generic))
	hash, canonical, err := hashCanonical(generic)
	require.NoError(t, err)
	decisions[0].ResultJSON, decisions[0].ResultHash = string(canonical), hash

	same := VerifyReplay(sessions, decisions, ReplayOptions{CurrentRevision: "abc123"})
	assert.Equal(t, ReplayNondeterminism, same.Outcomes[0].Class)
	assert.Contains(t, same.Outcomes[0].Detail, "detail recorded")

	changed := VerifyReplay(sessions, decisions, ReplayOptions{CurrentRevision: "def456"})
	assert.Equal(t, ReplayCodeChange, changed.Outcomes[0].Class)

	// Matching decisions under a different revision stay match, with the
	// revision difference noted rather than hidden.
	freshSessions, fresh := recordedSession(t)
	noted := VerifyReplay(freshSessions, fresh, ReplayOptions{CurrentRevision: "def456"})
	assert.True(t, noted.OK())
	assert.Contains(t, noted.Outcomes[0].Detail, "result still matches")
}

// A script body that does not hash to the recorded script hash is a
// code change, even though the body in the record is what replays.
func TestVerifyReplayScriptHashMismatch(t *testing.T) {
	sessions, decisions := recordedSession(t)
	sessions = append([]StrategySession{}, sessions...)
	sessions[0].ScriptSHA256 = hashOfJSON(t, "something else")
	report := VerifyReplay(sessions, decisions, ReplayOptions{})
	assert.Equal(t, 4, report.Counts[ReplayCodeChange], "outcomes: %+v", report.Outcomes)
	for _, o := range report.Outcomes {
		assert.True(t, o.Matched, "the recorded body still reproduces the decisions")
	}
}

// bar_decisions disagreeing with decision_log on a bar is the overwrite
// signature.
func TestVerifyReplayRecordOverwrite(t *testing.T) {
	sessions, decisions := recordedSession(t)
	barDecisions := barDecisionsOf(decisions)
	barDecisions[decisions[2].BarTime] = "HOLD" // decision_log says ENTER_LONG
	report := VerifyReplay(sessions, decisions, ReplayOptions{BarDecisions: barDecisions})
	assert.Equal(t, ReplayRecordOverwrite, report.Outcomes[2].Class)
	assert.True(t, report.Outcomes[2].Matched)
	assert.Equal(t, 3, report.Counts[ReplayMatch])
}

// Metamorphic: what is appended after the period — later decisions, a
// later session, revised UI-log rows for future bars — does not change
// the verdicts inside the period. The replay answers data(name) from
// the record, so a later revision of the underlying series cannot
// reach back into it either.
func TestVerifyReplayFutureAppendsDoNotChangePast(t *testing.T) {
	sessions, decisions := recordedSession(t)
	opts := ReplayOptions{
		From:            decisions[0].BarTime,
		To:              decisions[2].BarTime,
		CurrentRevision: "abc123",
		BarDecisions:    barDecisionsOf(decisions[:2]),
	}
	before := VerifyReplay(sessions, decisions, opts)
	require.True(t, before.OK())
	require.Equal(t, 2, before.Counted)

	// Append a future session with a tampered decision and future
	// bar_decisions rows, then verify the same period again.
	future := decisions[3]
	future.SessionID = "future-session"
	future.BarTime = future.BarTime.Add(24 * time.Hour)
	future.ResultJSON = `{"action":"HOLD","detail":"tampered","reason":"","stop_loss":{"$f64":"0000000000000000"}}`
	extended := append(append([]DecisionRecord{}, decisions...), future)
	opts.BarDecisions[future.BarTime] = "ENTER_LONG"
	after := VerifyReplay(sessions, extended, opts)

	assert.Equal(t, before.Counted, after.Counted)
	assert.Equal(t, before.Counts, after.Counts)
	for i := range before.Outcomes {
		if before.Outcomes[i].Counted {
			assert.Equal(t, before.Outcomes[i].Class, after.Outcomes[i].Class)
			assert.Equal(t, before.Outcomes[i].Matched, after.Outcomes[i].Matched)
		}
	}
}
