package trader

// Evidence periods (replay R3d): the live gate does not take a match
// rate as a condition. It defines which periods count as evidence.
// A day whose layer-1 and layer-2 replay both reproduce, with no
// missing input, is verified; paper and live trades are counted
// toward the gate only inside verified days. A day with missing
// input, no record, or no replay yet is unverified: not a mismatch,
// but not evidence either. A day with an unclassified mismatch is a
// mismatch day: stage transitions and size increases freeze until
// it is classified. Nothing here stops trading; the freeze covers
// promotion and sizing only.
//
// Classification follows the R3 design: nondeterminism stays a
// mismatch even once classified, until its cause is known.
// code_change with an identified boundary and data_revision with
// the record confirmed as authoritative can return to verified.
// input_missing and record_overwrite are unverified. A mismatch
// left unclassified for more than ClassificationDeadline after
// detection is fixed as a mismatch day and is never folded back
// into verified, even if classified later; the classification
// record itself is append-only and is never rewritten.

import (
	"sort"
	"time"
)

// ClassificationDeadline is how long an unclassified mismatch may
// wait before its day is fixed as a mismatch day.
const ClassificationDeadline = 7 * 24 * time.Hour

// EvidenceStatus is the verdict for one day of replay results.
type EvidenceStatus string

const (
	// EvidenceVerified: layer 1 and layer 2 reproduced, no missing
	// input. Trades on this day count toward the live gate.
	EvidenceVerified EvidenceStatus = "verified"
	// EvidenceUnverified: missing input, no record, or replay not
	// run. Not a mismatch, but trades do not count as evidence.
	EvidenceUnverified EvidenceStatus = "unverified"
	// EvidenceMismatch: an unclassified mismatch remains, or a
	// classified nondeterminism. Stage transitions and size
	// increases freeze; trading itself is not stopped here.
	EvidenceMismatch EvidenceStatus = "mismatch"
)

// EvidenceResolution is one append-only classification record for a
// mismatch class on a day. ResolvedAt is when the classification
// was recorded; a resolution after the deadline does not restore
// the day to verified.
type EvidenceResolution struct {
	Class      ReplayClass
	ResolvedAt time.Time
	Note       string
}

// EvidenceDayInput is one day of daily replay results, as produced
// by the daily replay job or grouped from a ReplayReport.
type EvidenceDayInput struct {
	// Date is the UTC bar date the results cover.
	Date time.Time
	// Counted is how many decisions the replay counted that day.
	// Zero means no record or replay not run: unverified.
	Counted int
	// Counts tallies counted outcomes by class, layer 2 merged in.
	Counts map[ReplayClass]int
	// GateChecked is how many counted decisions had layer 2
	// re-executed. Fewer than the matched count means layer 2 is
	// not fully verified.
	GateChecked int
	// GateCounts tallies gate-checked outcomes by gate class.
	GateCounts map[ReplayClass]int
	// DetectedAt is when a mismatch on this day was first detected
	// (the daily replay run). Zero means detection time unknown;
	// the deadline then cannot be judged and is not applied.
	DetectedAt time.Time
	// Resolutions are the classification records for this day.
	Resolutions []EvidenceResolution
}

// EvidenceDay is the classified verdict for one day.
type EvidenceDay struct {
	Date   time.Time
	Status EvidenceStatus
	// CountTrades reports whether trades on this day count toward
	// the live gate (paper trade count, live trade count, and the
	// slippage aggregation all use the same rule).
	CountTrades bool
	// Unclassified lists mismatch classes with no timely
	// resolution, in report order.
	Unclassified []ReplayClass
	// ClassificationDeadlineAt is DetectedAt + ClassificationDeadline,
	// zero when DetectedAt is unknown or nothing is unclassified.
	ClassificationDeadlineAt time.Time
	// ClassificationOverdue reports an unclassified mismatch past
	// its deadline, or a resolution that arrived after it. The
	// day is fixed as mismatch and never returns to verified.
	ClassificationOverdue bool
	// FreezeStageTransition and FreezeSizeIncrease are the only
	// consequences. Neither stops trading.
	FreezeStageTransition bool
	FreezeSizeIncrease    bool
	Reasons               []string
}

// ClassifyEvidenceDay classifies one day of replay results as of now.
func ClassifyEvidenceDay(in EvidenceDayInput, now time.Time) EvidenceDay {
	day := EvidenceDay{Date: in.Date}
	count := func(c ReplayClass) int { return in.Counts[c] }
	gateCount := func(c ReplayClass) int { return in.GateCounts[c] }

	resolved := map[ReplayClass]bool{}
	lateResolved := map[ReplayClass]bool{}
	for _, r := range in.Resolutions {
		if !in.DetectedAt.IsZero() && r.ResolvedAt.After(in.DetectedAt.Add(ClassificationDeadline)) {
			lateResolved[r.Class] = true
			continue
		}
		resolved[r.Class] = true
	}

	// Mismatch classes first: they dominate the verdict.
	for _, class := range []ReplayClass{ReplayNondeterminism, ReplayCodeChange, ReplayDataRevision} {
		if count(class) == 0 && gateCount(class) == 0 {
			continue
		}
		switch {
		case class == ReplayNondeterminism:
			// Classified or not, nondeterminism is never verified
			// until its cause is known and fixed; that judgment is
			// the owner's, recorded as a new verified period after
			// the fix, not by reclassifying this day.
			day.Reasons = append(day.Reasons, "nondeterminism: cause must be known before this day can count as evidence")
			if !resolved[class] {
				day.Unclassified = append(day.Unclassified, class)
			}
		case lateResolved[class]:
			day.ClassificationOverdue = true
			day.Unclassified = append(day.Unclassified, class)
			day.Reasons = append(day.Reasons, string(class)+": classified after the 7-day deadline; day is fixed as mismatch")
		case resolved[class]:
			day.Reasons = append(day.Reasons, string(class)+": classified in time; day can count as verified")
		default:
			day.Unclassified = append(day.Unclassified, class)
			day.Reasons = append(day.Reasons, string(class)+": unclassified mismatch")
		}
	}
	if len(day.Unclassified) > 0 || count(ReplayNondeterminism) > 0 || gateCount(ReplayNondeterminism) > 0 {
		day.Status = EvidenceMismatch
		day.FreezeStageTransition = true
		day.FreezeSizeIncrease = true
		if !in.DetectedAt.IsZero() {
			day.ClassificationDeadlineAt = in.DetectedAt.Add(ClassificationDeadline)
			if now.After(day.ClassificationDeadlineAt) {
				day.ClassificationOverdue = true
			}
		}
		return day
	}

	// No mismatch. Missing input, overwrite-era records, no record,
	// or an incompletely checked layer 2 leave the day unverified.
	switch {
	case in.Counted == 0:
		day.Status = EvidenceUnverified
		day.Reasons = append(day.Reasons, "no counted decisions: no record or replay not run")
	case count(ReplayInputMissing) > 0 || gateCount(ReplayInputMissing) > 0:
		day.Status = EvidenceUnverified
		day.Reasons = append(day.Reasons, "input_missing: replay could not reproduce from the record")
	case count(ReplayRecordOverwrite) > 0:
		day.Status = EvidenceUnverified
		day.Reasons = append(day.Reasons, "record_overwrite: pre-decision_log period")
	case in.GateChecked < count(ReplayMatch):
		day.Status = EvidenceUnverified
		day.Reasons = append(day.Reasons, "layer 2 gate not checked for every matched decision")
	default:
		day.Status = EvidenceVerified
		day.CountTrades = true
	}
	// An unverified day does not freeze sizing by itself, but a
	// stage transition requires the whole paper/live period to be
	// verified, so it blocks promotion until covered.
	day.FreezeStageTransition = day.Status != EvidenceVerified
	return day
}

// EvidenceSummary aggregates classified days for a gate decision:
// one stage transition, or one quarterly size review.
type EvidenceSummary struct {
	VerifiedDays   int
	UnverifiedDays int
	MismatchDays   int
	// StageTransitionReady reports every day verified. An empty
	// period is not ready: no evidence is not evidence.
	StageTransitionReady bool
	// SizeIncreaseFrozen reports any mismatch day in the period.
	// Unverified days alone do not freeze a size increase; they
	// only keep their trades out of the count.
	SizeIncreaseFrozen bool
	// OverdueDays lists mismatch days past the classification
	// deadline, oldest first.
	OverdueDays []time.Time
}

// SummarizeEvidence aggregates days already classified.
func SummarizeEvidence(days []EvidenceDay) EvidenceSummary {
	var s EvidenceSummary
	for _, d := range days {
		switch d.Status {
		case EvidenceVerified:
			s.VerifiedDays++
		case EvidenceUnverified:
			s.UnverifiedDays++
		case EvidenceMismatch:
			s.MismatchDays++
			s.SizeIncreaseFrozen = true
			if d.ClassificationOverdue {
				s.OverdueDays = append(s.OverdueDays, d.Date)
			}
		}
	}
	sort.Slice(s.OverdueDays, func(i, j int) bool { return s.OverdueDays[i].Before(s.OverdueDays[j]) })
	s.StageTransitionReady = len(days) > 0 && s.VerifiedDays == len(days)
	return s
}

// CountTradesInVerifiedDays counts trades whose UTC date falls on
// a verified day. Paper trades toward the 20-trade stage-1 count
// and live trades toward stage 2 use the same rule; trades on
// unverified or mismatch days, and trades on days with no replay
// result at all, do not count.
func CountTradesInVerifiedDays(tradeTimes []time.Time, days []EvidenceDay) int {
	verified := map[string]bool{}
	for _, d := range days {
		if d.CountTrades {
			verified[d.Date.UTC().Format("2006-01-02")] = true
		}
	}
	n := 0
	for _, t := range tradeTimes {
		if verified[t.UTC().Format("2006-01-02")] {
			n++
		}
	}
	return n
}

// EvidenceDaysFromReport groups a replay report's counted outcomes
// by UTC bar date and classifies each day. detectedAt is when this
// replay ran; resolutions are matched to days by class only, so
// callers with per-day classification records should build
// EvidenceDayInput themselves.
func EvidenceDaysFromReport(report ReplayReport, detectedAt, now time.Time) []EvidenceDay {
	byDate := map[string]*EvidenceDayInput{}
	var dates []string
	for _, o := range report.Outcomes {
		if !o.Counted {
			continue
		}
		bar := o.Decision.BarTime.UTC()
		key := bar.Format("2006-01-02")
		in, ok := byDate[key]
		if !ok {
			in = &EvidenceDayInput{
				Date:       time.Date(bar.Year(), bar.Month(), bar.Day(), 0, 0, 0, 0, time.UTC),
				Counts:     map[ReplayClass]int{},
				GateCounts: map[ReplayClass]int{},
				DetectedAt: detectedAt,
			}
			byDate[key] = in
			dates = append(dates, key)
		}
		in.Counted++
		in.Counts[o.Class]++
		if o.GateChecked {
			in.GateChecked++
			in.GateCounts[o.GateClass]++
		}
	}
	sort.Strings(dates)
	days := make([]EvidenceDay, 0, len(dates))
	for _, key := range dates {
		days = append(days, ClassifyEvidenceDay(*byDate[key], now))
	}
	return days
}
