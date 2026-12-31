package trader

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/moomoo-trading/core/market"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func samples(group string, totals ...float64) []DeviationSample {
	out := make([]DeviationSample, len(totals))
	for i, v := range totals {
		out[i] = DeviationSample{Group: group, TotalSen: v}
	}
	return out
}

func repeat(group string, n int, v float64) []DeviationSample {
	out := make([]DeviationSample, n)
	for i := range out {
		out[i] = DeviationSample{Group: group, TotalSen: v}
	}
	return out
}

func TestSummarizeDeviationsGateReady(t *testing.T) {
	all := append(repeat(GroupGotobi, 5, 0.2), repeat(GroupProbe, 15, 0.4)...)
	got := SummarizeDeviations(all)
	assert.Equal(t, 20, got.TotalN)
	assert.Equal(t, 5, got.Gotobi.N)
	assert.Equal(t, 15, got.Probe.N)
	require.NotNil(t, got.CombinedMean)
	assert.InDelta(t, 0.35, *got.CombinedMean, 1e-9)
	require.NotNil(t, got.GroupDiffSen)
	assert.InDelta(t, 0.2, *got.GroupDiffSen, 1e-9)
	assert.False(t, got.PoolingStopped)
	assert.True(t, got.GateReady)
	assert.Empty(t, got.Unmet)
}

func TestSummarizeDeviationsUnmetConditions(t *testing.T) {
	// 20 probe trades but only 4 gotobi: the gotobi floor is not met.
	all := append(repeat(GroupGotobi, 4, 0), repeat(GroupProbe, 16, 0)...)
	got := SummarizeDeviations(all)
	assert.False(t, got.GateReady)
	assert.Contains(t, got.Unmet, "gotobi measured below 5")

	// Mean above the 0.5 sen line.
	all = append(repeat(GroupGotobi, 5, 1), repeat(GroupProbe, 15, 1)...)
	got = SummarizeDeviations(all)
	assert.False(t, got.GateReady)
	assert.Contains(t, got.Unmet, "combined mean above 0.5 sen or unmeasured")

	// Below 20 total.
	got = SummarizeDeviations(repeat(GroupProbe, 19, 0))
	assert.False(t, got.GateReady)
	assert.Contains(t, got.Unmet, "measured total below 20")
}

func TestSummarizeDeviationsPoolingStopped(t *testing.T) {
	all := append(samples(GroupGotobi, 0, 0.2, -0.2, 0.1, -0.1),
		repeat(GroupProbe, 15, 2.5)...)
	got := SummarizeDeviations(all)
	assert.True(t, got.PoolingStopped)
	assert.False(t, got.GateReady)
	require.NotNil(t, got.GroupDiffSE)
	assert.Greater(t, *got.GroupDiffSE, 0.0)
}

func TestSummarizeDeviationsIgnoresUnknownGroup(t *testing.T) {
	all := append(repeat(GroupGotobi, 5, 0), repeat("mystery", 30, 0)...)
	got := SummarizeDeviations(all)
	assert.Equal(t, 5, got.TotalN)
	assert.False(t, got.GateReady)
}

func TestSummarizeDeviationsDecompositionMeans(t *testing.T) {
	delay, slip := 1.2, 0.6
	got := SummarizeDeviations([]DeviationSample{
		{Group: GroupGotobi, TotalSen: 0.8, DelaySen: &delay, SlipSen: &slip},
		{Group: GroupGotobi, TotalSen: -0.2},
	})
	require.NotNil(t, got.Gotobi.DelayMean)
	assert.InDelta(t, 1.2, *got.Gotobi.DelayMean, 1e-9)
	require.NotNil(t, got.Gotobi.SlipMean)
	assert.InDelta(t, 0.6, *got.Gotobi.SlipMean, 1e-9)
	assert.Nil(t, got.Probe.MeanSen)
	assert.Nil(t, got.GroupDiffSen)
}

func TestGroupDiffStandardError(t *testing.T) {
	// Gotobi variance 2 (values 0,2), probe variance 2 (values 1,3):
	// SE = sqrt(2/2 + 2/2) = sqrt(2).
	all := append(samples(GroupGotobi, 0, 2), samples(GroupProbe, 1, 3)...)
	got := SummarizeDeviations(all)
	require.NotNil(t, got.GroupDiffSE)
	assert.InDelta(t, math.Sqrt2, *got.GroupDiffSE, 1e-9)
}

func probeDeployment() Deployment {
	return Deployment{
		ID: "probe-1", Name: "probe", Broker: "paper", AccountID: "default",
		Symbol: "USD_JPY", Timeframe: market.Timeframe("5m"),
		Units: decimal.NewFromInt(100), Enabled: true,
		Purpose: PurposeExecutionProbe, EntryOrder: EntryMarket,
	}
}

func TestProbeConfigOK(t *testing.T) {
	assert.True(t, ProbeConfigOK(probeDeployment()))

	strategy := probeDeployment()
	strategy.Purpose = PurposeStrategy
	strategy.Broker = "gmofx"
	assert.True(t, ProbeConfigOK(strategy), "strategy deployments are unconstrained here")

	for name, mutate := range map[string]func(*Deployment){
		"live broker":  func(d *Deployment) { d.Broker = "gmofx" },
		"other symbol": func(d *Deployment) { d.Symbol = "EUR_JPY" },
		"other bar":    func(d *Deployment) { d.Timeframe = market.Timeframe("15m") },
		"other units":  func(d *Deployment) { d.Units = decimal.NewFromInt(1000) },
		"limit entry":  func(d *Deployment) { d.EntryOrder = EntryLimit },
	} {
		d := probeDeployment()
		mutate(&d)
		assert.False(t, ProbeConfigOK(d), name)
	}
}

// A misconfigured probe keeps a runner (so an open position's exit is still
// managed) but its entries are forced off.
func TestManagerForcesOffMisconfiguredProbe(t *testing.T) {
	h := newHarness(t, Config{})
	bad := probeDeployment()
	bad.StrategyID = "strat-1"
	bad.Units = decimal.NewFromInt(1000)
	h.store.deployments = []Deployment{bad}
	// An open position keeps the runner alive for exit management even
	// though entries are forced off.
	h.store.positions = []*memPosition{{Position: Position{
		ID: "open-1", DeploymentID: bad.ID, Broker: "paper", AccountID: "default",
		Symbol: "USD_JPY",
	}}}
	runners, err := h.mgr.sync(context.Background())
	require.NoError(t, err)
	require.Len(t, runners, 1)
	assert.False(t, runners[0].dep.Enabled)
	assert.True(t, h.logged("entries forced off"))
}

// Probe trades stay out of strategy counts and PnL summaries.
func TestProbeExcludedFromStrategyAggregates(t *testing.T) {
	store := newMemStore()
	probe := probeDeployment()
	strat := probeDeployment()
	strat.ID, strat.Purpose = "strat-1", PurposeStrategy
	store.deployments = []Deployment{probe, strat}
	closed := func(id, depID string, pnl int64) *memPosition {
		return &memPosition{
			Position: Position{
				ID: id, DeploymentID: depID, Broker: "paper", AccountID: "default",
				Symbol: "USD_JPY", StrategyVersionID: "v1",
			},
			Closed: true, RealizedPnL: decimal.NewFromInt(pnl),
			ClosedAt: time.Date(2027, 1, 5, 2, 0, 0, 0, time.UTC),
		}
	}
	store.positions = []*memPosition{
		closed("p1", probe.ID, -50),
		closed("s1", strat.ID, 120),
	}
	n, err := store.PaperTradeCount(context.Background(), "v1", "USD_JPY")
	require.NoError(t, err)
	assert.Equal(t, 1, n, "probe trade must not count as strategy evidence")

	ops := &memOps{store: store}
	day := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	count, pnl, err := ops.ClosedSummary(context.Background(), day, day.Add(24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.InDelta(t, 120, pnl, 1e-9)
}
