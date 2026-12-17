package trader

import (
	"testing"
	"time"

	"github.com/moomoo-trading/core/market"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNextBoundaryFire(t *testing.T) {
	jst := time.FixedZone("JST", 9*60*60)
	at := func(h, m, s int) time.Time {
		return time.Date(2026, 12, 16, h, m, s, 0, jst)
	}
	cases := []struct {
		name         string
		now          time.Time
		barLen       time.Duration
		offset       time.Duration
		wantBoundary time.Time
	}{
		{"mid-bar waits for the close", at(9, 54, 0), 5 * time.Minute, 2 * time.Second, at(9, 55, 0)},
		{"just before the offset still targets this boundary", at(9, 55, 1), 5 * time.Minute, 2 * time.Second, at(9, 55, 0)},
		{"at the fire time the next boundary is next", at(9, 55, 2), 5 * time.Minute, 2 * time.Second, at(10, 0, 0)},
		{"after the fire time the next boundary is next", at(9, 55, 30), 5 * time.Minute, 2 * time.Second, at(10, 0, 0)},
		{"one-minute bars", at(9, 54, 30), time.Minute, 2 * time.Second, at(9, 55, 0)},
		{"zero offset fires on the boundary", at(9, 54, 59), 5 * time.Minute, 0, at(9, 55, 0)},
		{"hourly bars align to the hour", at(9, 54, 0), time.Hour, 2 * time.Second, at(10, 0, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fire, boundary := nextBoundaryFire(tc.now, tc.barLen, tc.offset)
			assert.True(t, boundary.Equal(tc.wantBoundary), "boundary %s, want %s", boundary, tc.wantBoundary)
			assert.True(t, fire.Equal(tc.wantBoundary.Add(tc.offset)), "fire %s", fire)
			assert.True(t, fire.After(tc.now), "fire %s must be after now %s", fire, tc.now)
		})
	}
}

func boundaryManager(offset time.Duration, runners ...*Runner) *Manager {
	m := &Manager{BarBoundaryOffset: &offset, runners: map[string]*Runner{}}
	for i, r := range runners {
		m.runners[string(rune('a'+i))] = r
	}
	return m
}

func TestBoundaryPlanUsesSmallestTimeframe(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 54, 0, 0, time.UTC)
	m := boundaryManager(2*time.Second,
		&Runner{dep: Deployment{Timeframe: market.TF1Hour}},
		&Runner{dep: Deployment{Timeframe: market.TF5Min}},
	)
	fire, boundary, ok := m.boundaryPlan(now)
	require.True(t, ok)
	assert.True(t, boundary.Equal(time.Date(2026, 12, 16, 9, 55, 0, 0, time.UTC)))
	assert.True(t, fire.Equal(boundary.Add(2*time.Second)))
}

func TestBoundaryPlanDisabledAndDailyOnly(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 54, 0, 0, time.UTC)
	disabled := boundaryManager(-time.Second, &Runner{dep: Deployment{Timeframe: market.TF5Min}})
	_, _, ok := disabled.boundaryPlan(now)
	assert.False(t, ok, "negative offset disables boundary polling")

	daily := boundaryManager(2*time.Second, &Runner{dep: Deployment{Timeframe: market.TF1Day}})
	_, _, ok = daily.boundaryPlan(now)
	assert.False(t, ok, "daily bars are left to the safety poll")

	none := boundaryManager(2 * time.Second)
	_, _, ok = none.boundaryPlan(now)
	assert.False(t, ok, "no runners, no boundary poll")
}

func TestBoundarySatisfied(t *testing.T) {
	boundary := time.Date(2026, 12, 16, 9, 55, 0, 0, time.UTC)
	fiveMin := func(lastBar time.Time) *Runner {
		return &Runner{dep: Deployment{Timeframe: market.TF5Min}, lastBar: lastBar}
	}

	processed := boundaryManager(2*time.Second, fiveMin(boundary.Add(-5*time.Minute)))
	assert.True(t, processed.boundarySatisfied(boundary), "the 09:50 bar is processed")

	late := boundaryManager(2*time.Second, fiveMin(boundary.Add(-10*time.Minute)))
	assert.False(t, late.boundarySatisfied(boundary), "the 09:50 bar is not published yet")

	// An hourly runner does not close at 09:55, so it must not force retries.
	hourly := boundaryManager(2*time.Second,
		fiveMin(boundary.Add(-5*time.Minute)),
		&Runner{dep: Deployment{Timeframe: market.TF1Hour}, lastBar: boundary.Add(-time.Hour)},
	)
	assert.True(t, hourly.boundarySatisfied(boundary))
}
