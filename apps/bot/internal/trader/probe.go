package trader

import (
	"math"

	"github.com/shopspring/decimal"
)

// Execution-probe separation (案B, pre-registered 2026-12-27).
//
// A probe deployment repeats the validated strategy's execution conditions
// (USD/JPY, sell entry and buy-back exit, 100 units, same bar timing and
// order path) on non-gotobi weekdays, purely to measure Paper fill
// deviation faster than gotobi trades alone allow. The measurement needs
// no strategy expectancy; what must match is the execution path.
//
// Pre-registered gate rules, fixed before the probe starts:
//   - at least 20 measured round trips in total, at least 5 of them gotobi
//     strategy trades;
//   - combined mean deviation at most 0.5 sen per trade;
//   - if the probe-group and gotobi-group means differ by more than 2 sen,
//     pooled judgment stops until the cause is understood;
//   - probe trades never enter strategy PnL, the e-process or the trial
//     ledger (enforced by the purpose column and the store queries);
//   - an order accident on the probe stops the probe and is reported;
//     restarting is the owner's decision.
//
// This file is the pure grouped-aggregation logic. The daily aggregator
// (outside this repo) feeds it measured samples grouped by deployment
// purpose; the same rules are written out in docs/execution-probe.md.

var probeUnits = decimal.NewFromInt(100)

// Deviation groups. GroupGotobi is the strategy group; GroupProbe is the
// execution-probe group.
const (
	GroupGotobi = "gotobi"
	GroupProbe  = "execution_probe"
)

// Pre-registered gate thresholds (sen per round trip).
const (
	ProbeGateTotalN    = 20
	ProbeGateGotobiN   = 5
	ProbeGateMeanSen   = 0.5
	ProbeGroupDiffStop = 2.0
)

// DeviationSample is one measured round trip's fill deviation, adverse
// positive, in sen. DelaySen and SlipSen are the decomposition (delay move
// and execution slip, entry plus exit); nil when the quote-at-send was not
// recorded for that trade.
type DeviationSample struct {
	Group    string // GroupGotobi or GroupProbe
	TotalSen float64
	DelaySen *float64
	SlipSen  *float64
}

// GroupSummary is one group's measured-deviation summary. Means are nil
// when the group has no measured samples (or none with the decomposition).
type GroupSummary struct {
	N         int
	MeanSen   *float64
	DelayMean *float64
	SlipMean  *float64
}

// ProbeSummary is the grouped gate judgment over both groups.
type ProbeSummary struct {
	Gotobi GroupSummary
	Probe  GroupSummary

	TotalN       int
	CombinedMean *float64
	// GroupDiffSen is probe mean minus gotobi mean; nil unless both
	// groups have measured samples.
	GroupDiffSen *float64
	// GroupDiffSE is the standard error of the difference; nil unless
	// both groups have at least two measured samples.
	GroupDiffSE *float64
	// PoolingStopped is true when the group difference exceeds the
	// pre-registered 2 sen line: pooled judgment must stop.
	PoolingStopped bool
	// GateReady is true only when every pre-registered condition holds.
	GateReady bool
	// Unmet lists, in plain words, each gate condition not yet met.
	Unmet []string
}

func groupSummary(samples []DeviationSample) GroupSummary {
	out := GroupSummary{N: len(samples)}
	if len(samples) == 0 {
		return out
	}
	var total, delay, slip float64
	var nDelay, nSlip int
	for _, s := range samples {
		total += s.TotalSen
		if s.DelaySen != nil {
			delay += *s.DelaySen
			nDelay++
		}
		if s.SlipSen != nil {
			slip += *s.SlipSen
			nSlip++
		}
	}
	mean := total / float64(len(samples))
	out.MeanSen = &mean
	if nDelay > 0 {
		m := delay / float64(nDelay)
		out.DelayMean = &m
	}
	if nSlip > 0 {
		m := slip / float64(nSlip)
		out.SlipMean = &m
	}
	return out
}

// sampleVariance returns the unbiased sample variance; ok is false below
// two samples.
func sampleVariance(samples []DeviationSample, mean float64) (float64, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	var ss float64
	for _, s := range samples {
		d := s.TotalSen - mean
		ss += d * d
	}
	return ss / float64(len(samples)-1), true
}

// SummarizeDeviations applies the pre-registered grouped gate rules to
// measured samples. Samples with an unknown group are ignored rather than
// silently pooled: an unidentified trade must not count toward the gate.
func SummarizeDeviations(samples []DeviationSample) ProbeSummary {
	var gotobi, probe []DeviationSample
	for _, s := range samples {
		switch s.Group {
		case GroupGotobi:
			gotobi = append(gotobi, s)
		case GroupProbe:
			probe = append(probe, s)
		}
	}
	out := ProbeSummary{
		Gotobi: groupSummary(gotobi),
		Probe:  groupSummary(probe),
	}
	out.TotalN = out.Gotobi.N + out.Probe.N
	if out.TotalN > 0 {
		var total float64
		for _, s := range gotobi {
			total += s.TotalSen
		}
		for _, s := range probe {
			total += s.TotalSen
		}
		mean := total / float64(out.TotalN)
		out.CombinedMean = &mean
	}
	if out.Gotobi.MeanSen != nil && out.Probe.MeanSen != nil {
		diff := *out.Probe.MeanSen - *out.Gotobi.MeanSen
		out.GroupDiffSen = &diff
		out.PoolingStopped = math.Abs(diff) > ProbeGroupDiffStop
		gv, gok := sampleVariance(gotobi, *out.Gotobi.MeanSen)
		pv, pok := sampleVariance(probe, *out.Probe.MeanSen)
		if gok && pok {
			se := math.Sqrt(gv/float64(len(gotobi)) + pv/float64(len(probe)))
			out.GroupDiffSE = &se
		}
	}

	if out.TotalN < ProbeGateTotalN {
		out.Unmet = append(out.Unmet, "measured total below 20")
	}
	if out.Gotobi.N < ProbeGateGotobiN {
		out.Unmet = append(out.Unmet, "gotobi measured below 5")
	}
	if out.CombinedMean == nil || *out.CombinedMean > ProbeGateMeanSen {
		out.Unmet = append(out.Unmet, "combined mean above 0.5 sen or unmeasured")
	}
	if out.PoolingStopped {
		out.Unmet = append(out.Unmet, "group difference above 2 sen: pooling stopped")
	}
	out.GateReady = len(out.Unmet) == 0
	return out
}

// ProbeConfigOK reports whether a deployment's configuration matches the
// pre-registered probe conditions: Paper only, USD/JPY 5m, 100 units,
// market entry. A probe outside these conditions does not measure the
// strategy's execution and must not enter; the manager forces such a
// deployment's entries off while still managing any open position's exit.
func ProbeConfigOK(d Deployment) bool {
	if d.Purpose != PurposeExecutionProbe {
		return true // not a probe; nothing to constrain here
	}
	return d.Broker == "paper" &&
		d.Symbol == "USD_JPY" &&
		string(d.Timeframe) == "5m" &&
		d.Units.Equal(probeUnits) &&
		(d.EntryOrder == "" || d.EntryOrder == EntryMarket)
}
