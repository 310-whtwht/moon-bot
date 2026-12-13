package main

import (
	"testing"
	"time"

	"github.com/moomoo-trading/core/market"
)

func TestDedupFirstTickAlwaysRecorded(t *testing.T) {
	f := newDedupFilter(time.Minute)
	now := time.Date(2026, 12, 14, 9, 40, 0, 0, jst)
	if !f.accept(testTick("USD_JPY", "161.315", "161.481", now), now) {
		t.Fatal("first tick for a symbol must be recorded")
	}
	if !f.accept(testTick("EUR_JPY", "173.973", "174.082", now), now) {
		t.Fatal("first tick for another symbol must be recorded")
	}
}

func TestDedupUnchangedDropped(t *testing.T) {
	f := newDedupFilter(time.Minute)
	now := time.Date(2026, 12, 14, 9, 40, 0, 0, jst)
	tick := testTick("USD_JPY", "161.315", "161.481", now)
	if !f.accept(tick, now) {
		t.Fatal("first tick must be recorded")
	}
	// Same quote 100ms later, server time advanced: not a change.
	later := now.Add(100 * time.Millisecond)
	same := testTick("USD_JPY", "161.315", "161.481", later)
	if f.accept(same, later) {
		t.Fatal("unchanged quote (server_ms only) must be dropped")
	}
	// Numeric comparison: trailing zero is the same price.
	zero := testTick("USD_JPY", "161.3150", "161.4810", later)
	if f.accept(zero, later) {
		t.Fatal("numerically equal quote must be dropped")
	}
}

func TestDedupChangesRecorded(t *testing.T) {
	f := newDedupFilter(time.Minute)
	now := time.Date(2026, 12, 14, 9, 40, 0, 0, jst)
	base := testTick("USD_JPY", "161.315", "161.481", now)
	if !f.accept(base, now) {
		t.Fatal("first tick must be recorded")
	}
	step := now
	for name, tick := range map[string]market.Tick{
		"bid only":    testTick("USD_JPY", "161.316", "161.481", now),
		"ask only":    testTick("USD_JPY", "161.316", "161.482", now),
		"status only": {Key: base.Key, Bid: base.Bid, Ask: base.Ask, Time: now, Status: market.StatusClosed},
	} {
		step = step.Add(100 * time.Millisecond)
		// status-only case compares against the ask-only row, so use a
		// fresh filter seeded with the same quote but OPEN status.
		if name == "status only" {
			f2 := newDedupFilter(time.Minute)
			seed := testTick("USD_JPY", "161.315", "161.481", now)
			f2.accept(seed, now)
			if !f2.accept(tick, step) {
				t.Errorf("%s: change must be recorded", name)
			}
			continue
		}
		if !f.accept(tick, step) {
			t.Errorf("%s: change must be recorded", name)
		}
	}
}

func TestDedupHeartbeat(t *testing.T) {
	f := newDedupFilter(time.Minute)
	now := time.Date(2026, 12, 13, 3, 0, 0, 0, jst) // weekend, frozen quote
	tick := testTick("USD_JPY", "161.315", "161.481", now)
	if !f.accept(tick, now) {
		t.Fatal("first tick must be recorded")
	}
	// Unchanged ticks every second: dropped until 60s, then heartbeat.
	recorded := 0
	for i := 1; i <= 180; i++ {
		if f.accept(tick, now.Add(time.Duration(i)*time.Second)) {
			recorded++
		}
	}
	if recorded != 3 {
		t.Errorf("expected 3 heartbeat rows in 180s, got %d", recorded)
	}
}

func TestDedupHeartbeatDisabled(t *testing.T) {
	f := newDedupFilter(0)
	now := time.Date(2026, 12, 13, 3, 0, 0, 0, jst)
	tick := testTick("USD_JPY", "161.315", "161.481", now)
	f.accept(tick, now)
	// Keep the stream alive (1s cadence) but unchanged for 10 minutes.
	for i := 1; i <= 600; i++ {
		if f.accept(tick, now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("heartbeat disabled: unchanged tick at +%ds must be dropped", i)
		}
	}
}

func TestDedupReconnectGapForcesRecord(t *testing.T) {
	f := newDedupFilter(time.Minute)
	now := time.Date(2026, 12, 14, 9, 40, 0, 0, jst)
	tick := testTick("USD_JPY", "161.315", "161.481", now)
	f.accept(tick, now)
	// Stream silent for 30s (disconnect + reconnect), same quote, and
	// heartbeat not yet due: still recorded, so the gap stays visible.
	if !f.accept(tick, now.Add(30*time.Second)) {
		t.Fatal("first tick after a reconnect gap must be recorded")
	}
	// Normal cadence resumes: unchanged again dropped.
	if f.accept(tick, now.Add(30*time.Second+100*time.Millisecond)) {
		t.Fatal("unchanged tick after reconnect row must be dropped")
	}
}

func TestDedupResetForcesRecord(t *testing.T) {
	f := newDedupFilter(time.Minute)
	now := time.Date(2026, 12, 14, 23, 59, 59, 0, jst)
	tick := testTick("USD_JPY", "161.315", "161.481", now)
	f.accept(tick, now)
	f.reset() // JST date rotation
	if !f.accept(tick, now.Add(2*time.Second)) {
		t.Fatal("first tick after rotation must be recorded")
	}
}
