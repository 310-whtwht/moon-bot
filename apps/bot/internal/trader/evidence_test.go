package trader

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var evidenceDate = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
var evidenceDetected = time.Date(2026, 12, 25, 7, 30, 0, 0, time.UTC)

func matchedDay() EvidenceDayInput {
	return EvidenceDayInput{
		Date:        evidenceDate,
		Counted:     215,
		Counts:      map[ReplayClass]int{ReplayMatch: 215},
		GateChecked: 215,
		GateCounts:  map[ReplayClass]int{ReplayMatch: 215},
		DetectedAt:  evidenceDetected,
	}
}

func TestClassifyEvidenceDayVerified(t *testing.T) {
	day := ClassifyEvidenceDay(matchedDay(), evidenceDetected)
	assert.Equal(t, EvidenceVerified, day.Status)
	assert.True(t, day.CountTrades)
	assert.False(t, day.FreezeStageTransition)
	assert.False(t, day.FreezeSizeIncrease)
}

func TestClassifyEvidenceDayUnverified(t *testing.T) {
	now := evidenceDetected
	cases := map[string]func(*EvidenceDayInput){
		"input missing": func(in *EvidenceDayInput) {
			in.Counts[ReplayMatch] = 214
			in.Counts[ReplayInputMissing] = 1
			in.GateChecked = 214
			in.GateCounts[ReplayMatch] = 214
		},
		"gate input missing": func(in *EvidenceDayInput) {
			in.GateCounts[ReplayMatch] = 214
			in.GateCounts[ReplayInputMissing] = 1
		},
		"record overwrite": func(in *EvidenceDayInput) {
			in.Counts[ReplayMatch] = 214
			in.Counts[ReplayRecordOverwrite] = 1
			in.GateChecked = 214
			in.GateCounts[ReplayMatch] = 214
		},
		"gate not fully checked": func(in *EvidenceDayInput) {
			in.GateChecked = 200
			in.GateCounts[ReplayMatch] = 200
		},
		"no record": func(in *EvidenceDayInput) {
			*in = EvidenceDayInput{Date: evidenceDate}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := matchedDay()
			mutate(&in)
			day := ClassifyEvidenceDay(in, now)
			assert.Equal(t, EvidenceUnverified, day.Status)
			assert.False(t, day.CountTrades)
			assert.True(t, day.FreezeStageTransition)
			assert.False(t, day.FreezeSizeIncrease, "unverified alone does not freeze sizing")
		})
	}
}

func TestClassifyEvidenceDayMismatchFreezes(t *testing.T) {
	in := matchedDay()
	in.Counts[ReplayMatch] = 214
	in.Counts[ReplayCodeChange] = 1
	day := ClassifyEvidenceDay(in, evidenceDetected)
	assert.Equal(t, EvidenceMismatch, day.Status)
	assert.False(t, day.CountTrades)
	assert.True(t, day.FreezeStageTransition)
	assert.True(t, day.FreezeSizeIncrease)
	assert.Equal(t, []ReplayClass{ReplayCodeChange}, day.Unclassified)
	assert.Equal(t, evidenceDetected.Add(ClassificationDeadline), day.ClassificationDeadlineAt)
	assert.False(t, day.ClassificationOverdue)
}

func TestClassifyEvidenceDayResolutionInTime(t *testing.T) {
	for _, class := range []ReplayClass{ReplayCodeChange, ReplayDataRevision} {
		in := matchedDay()
		in.Counts[ReplayMatch] = 214
		in.Counts[class] = 1
		in.Resolutions = []EvidenceResolution{
			{Class: class, ResolvedAt: evidenceDetected.Add(48 * time.Hour), Note: "boundary identified"},
		}
		day := ClassifyEvidenceDay(in, evidenceDetected.Add(72*time.Hour))
		assert.Equal(t, EvidenceVerified, day.Status, class)
		assert.True(t, day.CountTrades, class)
	}
}

func TestClassifyEvidenceDayResolutionLateStaysMismatch(t *testing.T) {
	in := matchedDay()
	in.Counts[ReplayMatch] = 214
	in.Counts[ReplayCodeChange] = 1
	in.Resolutions = []EvidenceResolution{
		{Class: ReplayCodeChange, ResolvedAt: evidenceDetected.Add(ClassificationDeadline + time.Hour)},
	}
	day := ClassifyEvidenceDay(in, evidenceDetected.Add(ClassificationDeadline+2*time.Hour))
	assert.Equal(t, EvidenceMismatch, day.Status)
	assert.True(t, day.ClassificationOverdue)
	assert.False(t, day.CountTrades)
}

func TestClassifyEvidenceDayUnclassifiedOverdue(t *testing.T) {
	in := matchedDay()
	in.Counts[ReplayMatch] = 214
	in.Counts[ReplayDataRevision] = 1
	day := ClassifyEvidenceDay(in, evidenceDetected.Add(ClassificationDeadline+time.Hour))
	assert.Equal(t, EvidenceMismatch, day.Status)
	assert.True(t, day.ClassificationOverdue)
}

func TestClassifyEvidenceDayNondeterminismNeverVerified(t *testing.T) {
	in := matchedDay()
	in.Counts[ReplayMatch] = 214
	in.Counts[ReplayNondeterminism] = 1
	in.Resolutions = []EvidenceResolution{
		{Class: ReplayNondeterminism, ResolvedAt: evidenceDetected.Add(time.Hour), Note: "classified"},
	}
	day := ClassifyEvidenceDay(in, evidenceDetected.Add(2*time.Hour))
	assert.Equal(t, EvidenceMismatch, day.Status)
	assert.Empty(t, day.Unclassified, "classified, but still a mismatch day")
	assert.True(t, day.FreezeSizeIncrease)
	assert.False(t, day.CountTrades)
}

func TestSummarizeEvidence(t *testing.T) {
	verified := ClassifyEvidenceDay(matchedDay(), evidenceDetected)
	unverifiedIn := matchedDay()
	unverifiedIn.Date = evidenceDate.AddDate(0, 0, 1)
	unverifiedIn.Counts[ReplayInputMissing] = 1
	unverified := ClassifyEvidenceDay(unverifiedIn, evidenceDetected)
	mismatchIn := matchedDay()
	mismatchIn.Date = evidenceDate.AddDate(0, 0, 2)
	mismatchIn.Counts[ReplayNondeterminism] = 1
	mismatch := ClassifyEvidenceDay(mismatchIn, evidenceDetected.Add(ClassificationDeadline+time.Hour))

	s := SummarizeEvidence([]EvidenceDay{verified, unverified, mismatch})
	assert.Equal(t, 1, s.VerifiedDays)
	assert.Equal(t, 1, s.UnverifiedDays)
	assert.Equal(t, 1, s.MismatchDays)
	assert.False(t, s.StageTransitionReady)
	assert.True(t, s.SizeIncreaseFrozen)
	require.Len(t, s.OverdueDays, 1)
	assert.True(t, s.OverdueDays[0].Equal(mismatchIn.Date))

	assert.True(t, SummarizeEvidence([]EvidenceDay{verified}).StageTransitionReady)
	assert.False(t, SummarizeEvidence(nil).StageTransitionReady, "no evidence is not evidence")
	assert.False(t, SummarizeEvidence([]EvidenceDay{verified, unverified}).SizeIncreaseFrozen)
}

func TestCountTradesInVerifiedDays(t *testing.T) {
	verified := ClassifyEvidenceDay(matchedDay(), evidenceDetected)
	unverifiedIn := matchedDay()
	unverifiedIn.Date = evidenceDate.AddDate(0, 0, 1)
	unverifiedIn.Counts[ReplayInputMissing] = 1
	unverified := ClassifyEvidenceDay(unverifiedIn, evidenceDetected)

	trades := []time.Time{
		evidenceDate.Add(10 * time.Hour),             // verified day: counts
		evidenceDate.Add(11 * time.Hour),             // verified day: counts
		evidenceDate.AddDate(0, 0, 1).Add(time.Hour), // unverified: no
		evidenceDate.AddDate(0, 0, 5).Add(time.Hour), // no replay result: no
	}
	assert.Equal(t, 2, CountTradesInVerifiedDays(trades, []EvidenceDay{verified, unverified}))
}

func TestEvidenceDaysFromReport(t *testing.T) {
	report := ReplayReport{Outcomes: []ReplayOutcome{
		{Counted: true, Class: ReplayMatch, GateChecked: true, GateClass: ReplayMatch,
			Decision: DecisionRecord{BarTime: evidenceDate.Add(time.Hour)}},
		{Counted: true, Class: ReplayMatch, GateChecked: true, GateClass: ReplayMatch,
			Decision: DecisionRecord{BarTime: evidenceDate.Add(2 * time.Hour)}},
		{Counted: true, Class: ReplayInputMissing,
			Decision: DecisionRecord{BarTime: evidenceDate.AddDate(0, 0, 1).Add(time.Hour)}},
		{Counted: false, Class: ReplayNondeterminism,
			Decision: DecisionRecord{BarTime: evidenceDate.Add(3 * time.Hour)}},
	}}
	days := EvidenceDaysFromReport(report, evidenceDetected, evidenceDetected)
	require.Len(t, days, 2)
	assert.Equal(t, EvidenceVerified, days[0].Status)
	assert.Equal(t, EvidenceUnverified, days[1].Status)
}
