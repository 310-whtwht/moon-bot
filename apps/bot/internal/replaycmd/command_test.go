package replaycmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/moomoo-trading/bot/internal/config"
	"github.com/moomoo-trading/bot/internal/trader"
	"github.com/stretchr/testify/assert"
)

// Argument errors are reported before any database is opened.
func TestRunRejectsBadArguments(t *testing.T) {
	cfg := &config.Config{}
	var out bytes.Buffer
	assert.ErrorContains(t, Run(context.Background(), cfg, nil, &out), "usage:")
	assert.ErrorContains(t, Run(context.Background(), cfg,
		[]string{"-deployment", "x", "-from", "2026/01/01"}, &out), "invalid -from")
	assert.ErrorContains(t, Run(context.Background(), cfg,
		[]string{"-deployment", "x", "-from", "2026-01-02", "-to", "2026-01-01"}, &out),
		"-from must be before -to")
}

func TestPrintReport(t *testing.T) {
	barTime := time.Date(2026, 12, 19, 0, 55, 0, 0, time.UTC)
	report := trader.ReplayReport{
		Sessions: 1,
		Counted:  2,
		Priming:  3,
		Counts: map[trader.ReplayClass]int{
			trader.ReplayMatch:          1,
			trader.ReplayInputMissing:   1,
			trader.ReplayCodeChange:     0,
			trader.ReplayDataRevision:   0,
			trader.ReplayNondeterminism: 0,
		},
		GateChecked: 1,
		GateCounts: map[trader.ReplayClass]int{
			trader.ReplayMatch: 1,
		},
		Outcomes: []trader.ReplayOutcome{
			{Counted: true, Class: trader.ReplayMatch, Matched: true, GateChecked: true, GateClass: trader.ReplayMatch, Decision: trader.DecisionRecord{BarTime: barTime}},
			{
				Decision: trader.DecisionRecord{BarTime: barTime, SessionID: "12345678-aaaa"},
				Counted:  true,
				Class:    trader.ReplayInputMissing,
				Detail:   "session is not recorded",
			},
			{Counted: false, Class: trader.ReplayNondeterminism, Detail: "priming, not printed"},
		},
	}
	var out bytes.Buffer
	printReport(&out, "dep-1", time.Time{}, time.Time{}, report)
	s := out.String()
	assert.Contains(t, s, "sessions replayed: 1, decisions counted: 2, priming decisions replayed: 3")
	assert.Contains(t, s, "match")
	assert.Contains(t, s, "2026-12-19 00:55:00 session 12345678 input_missing: session is not recorded")
	assert.Contains(t, s, "gate decisions checked: 1")
	assert.Contains(t, s, "gate_match")
	assert.Contains(t, s, "replay_counts decisions=2 matched=1 mismatched=1 input_missing=1 gate_decisions=1 gate_matched=1 gate_mismatched=0 gate_input_missing=0")
	assert.Contains(t, s, "result: MISMATCH")
	assert.Contains(t, s, "evidence 2026-12-19 unverified count_trades=false freeze_stage=true freeze_size=false")
	assert.Contains(t, s, "evidence_counts verified_days=0 unverified_days=1 mismatch_days=0 stage_transition_ready=false size_increase_frozen=false")
	assert.NotContains(t, s, "priming, not printed")
	assert.True(t, strings.HasSuffix(s, "\n"))
}
