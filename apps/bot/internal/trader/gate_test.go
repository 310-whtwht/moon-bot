package trader

// Unit tests for the pure layer-2 gate decisions (R3b). These pin the
// staged input requests (short-circuit order), reason codes, message
// text and plans as pure input/output; end-to-end gate behaviour is
// covered by gate_characterization_test.go.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/paper"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/shopspring/decimal"
)

func intentReason(t *testing.T, effects []gateEffect) (string, string) {
	t.Helper()
	for _, e := range effects {
		if e.Kind == effectSetIntent {
			return e.IntentClass, e.IntentReason
		}
	}
	t.Fatalf("no setIntent effect in %+v", effects)
	return "", ""
}

func TestDecideFreshnessOrder(t *testing.T) {
	bar := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	base := FreshnessInput{
		DeploymentName: "dep", Action: strategy.EnterLong,
		BarOpenTime: bar, BarLen: time.Hour, Index: 0, BatchLen: 1,
		MaxSignalAge: 5 * time.Minute,
	}

	// Strategy error wins over Hold and freshness, and never asks for
	// the clock. First report notifies; a repeat does not.
	in := base
	in.Action = strategy.Hold
	in.StrategyErr = errors.New("boom")
	d := DecideFreshness(in)
	if d.Outcome != freshnessStrategyError || d.Need != needNone || d.RecordFreshness {
		t.Fatalf("strategy error: %+v", d)
	}
	if class, reason := intentReason(t, d.Effects); class != "strategy_error" || reason != "boom" {
		t.Fatalf("intent = %s/%s", class, reason)
	}
	notifies := 0
	for _, e := range d.Effects {
		if e.Kind == effectNotify {
			notifies++
			if e.Message != "strategy stopped: boom" {
				t.Fatalf("notify = %q", e.Message)
			}
		}
	}
	if notifies != 1 {
		t.Fatalf("notifies = %d, want 1", notifies)
	}
	in.StrategyErrReported = true
	for _, e := range DecideFreshness(in).Effects {
		if e.Kind == effectNotify || e.Kind == effectRememberStrategyErr {
			t.Fatalf("repeat strategy error still notifies: %+v", e)
		}
	}

	// Hold never asks for the clock and records nothing.
	in = base
	in.Action = strategy.Hold
	if d := DecideFreshness(in); d.Outcome != freshnessHold || d.Need != needNone || d.RecordFreshness || len(d.Effects) != 0 {
		t.Fatalf("hold: %+v", d)
	}

	// A signal asks for now exactly at the freshness stage.
	if d := DecideFreshness(base); d.Need != needNow {
		t.Fatalf("need = %s, want now", d.Need)
	}
	now := bar.Add(time.Hour + 4*time.Minute)
	in = base
	in.Now = &now
	if d := DecideFreshness(in); d.Outcome != freshnessProceed || !d.Fresh || !d.RecordFreshness || d.Age != 4*time.Minute {
		t.Fatalf("fresh: %+v", d)
	}

	// Not the last bar of the batch is stale even within the age limit.
	in.Index, in.BatchLen = 0, 2
	d = DecideFreshness(in)
	if d.Outcome != freshnessStale || d.Fresh {
		t.Fatalf("not last bar: %+v", d)
	}
	if class, reason := intentReason(t, d.Effects); class != "skipped" || reason != "stale_signal" {
		t.Fatalf("intent = %s/%s", class, reason)
	}

	// Age past the limit is stale; exactly at the limit is fresh.
	now = bar.Add(time.Hour + 5*time.Minute)
	in = base
	in.Now = &now
	if d := DecideFreshness(in); d.Outcome != freshnessProceed {
		t.Fatalf("age == limit: %+v", d)
	}
	now = now.Add(time.Nanosecond)
	if d := DecideFreshness(in); d.Outcome != freshnessStale {
		t.Fatalf("age > limit: %+v", d)
	}
}

func entryPreBase() EntryPreInput {
	return EntryPreInput{
		DeploymentName: "dep", Enabled: true, Side: broker.SideBuy,
		StopDistance: 0.5, Broker: paper.BrokerName,
		Units: decimal.NewFromInt(1000), MaxSpread: decimal.RequireFromString("0.01"),
	}
}

func openTick() market.Tick {
	return market.Tick{
		Bid: decimal.RequireFromString("150.000"), Ask: decimal.RequireFromString("150.004"),
		Status: market.StatusOpen,
	}
}

// The staged needs are the short-circuit order: paper trades, guard,
// unresolved, live, quote — and a refusal at any stage asks for nothing
// further (in particular, no quote before the earlier checks pass).
func TestDecideEntryPreStagedNeeds(t *testing.T) {
	in := entryPreBase()
	steps := []struct {
		need gateNeed
		fill func()
	}{
		{needPaperTrades, func() { in.PaperTrades = &paperTradesFetch{Count: 3} }},
		{needGuard, func() { in.Guard = &verdictFetch{Allowed: true} }},
		{needUnresolved, func() { in.Unresolved = &verdictFetch{Allowed: true} }},
		{needLive, func() { in.Live = &verdictFetch{Allowed: true} }},
		{needQuote, func() { in.Quote = &quoteFetch{Tick: openTick()} }},
	}
	for _, step := range steps {
		d := DecideEntryPre(in)
		if d.Need != step.need {
			t.Fatalf("need = %s, want %s", d.Need, step.need)
		}
		step.fill()
	}
	d := DecideEntryPre(in)
	if !d.Proceed || !d.RecordUnits || !d.RecordSpread {
		t.Fatalf("proceed: %+v", d)
	}
	if !d.Plan.Price.Equal(decimal.RequireFromString("150.004")) ||
		!d.Plan.Spread.Equal(decimal.RequireFromString("0.004")) {
		t.Fatalf("plan price/spread = %s/%s", d.Plan.Price, d.Plan.Spread)
	}

	// Sell side prices at BID.
	in.Side = broker.SideSell
	if d := DecideEntryPre(in); !d.Plan.Price.Equal(decimal.RequireFromString("150.000")) {
		t.Fatalf("sell price = %s", d.Plan.Price)
	}
}

func TestDecideEntryPreRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*EntryPreInput)
		reason string
		need   gateNeed
	}{
		{"disabled asks for nothing", func(in *EntryPreInput) { in.Enabled = false }, "deployment_disabled", needNone},
		{"guard", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: false, Reason: "kill switch global (x)"}
		}, "entry_blocked_guard", needNone},
		{"unresolved", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: true}
			in.Unresolved = &verdictFetch{Allowed: false, Reason: "entry refused: order o1"}
		}, "entry_blocked_unresolved", needNone},
		{"invalid stop before units record", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: true}
			in.Unresolved = &verdictFetch{Allowed: true}
			in.StopDistance = 0
		}, "invalid_stop_loss", needNone},
		{"hard cap", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: true}
			in.Unresolved = &verdictFetch{Allowed: true}
			in.Broker = "gmo"
			in.Units = decimal.NewFromInt(HardMaxLiveUnits + 1)
		}, "hard_cap_exceeded", needNone},
		{"live", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: true}
			in.Unresolved = &verdictFetch{Allowed: true}
			in.Live = &verdictFetch{Allowed: false, Reason: "entry refused: version v1"}
		}, "live_not_allowed", needNone},
		{"market closed records no spread", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: true}
			in.Unresolved = &verdictFetch{Allowed: true}
			in.Live = &verdictFetch{Allowed: true}
			tick := openTick()
			tick.Status = market.StatusClosed
			in.Quote = &quoteFetch{Tick: tick}
		}, "market_not_open", needNone},
		{"spread", func(in *EntryPreInput) {
			in.PaperTrades = &paperTradesFetch{}
			in.Guard = &verdictFetch{Allowed: true}
			in.Unresolved = &verdictFetch{Allowed: true}
			in.Live = &verdictFetch{Allowed: true}
			in.MaxSpread = decimal.RequireFromString("0.003")
			in.Quote = &quoteFetch{Tick: openTick()}
		}, "spread_too_wide", needNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := entryPreBase()
			tc.mutate(&in)
			d := DecideEntryPre(in)
			if d.Proceed || d.Need != tc.need || d.Err != nil {
				t.Fatalf("decision: %+v", d)
			}
			if class, reason := intentReason(t, d.Effects); class != "skipped" || reason != tc.reason {
				t.Fatalf("intent = %s/%s, want skipped/%s", class, reason, tc.reason)
			}
			if tc.reason == "invalid_stop_loss" && d.RecordUnits {
				t.Fatal("units recorded before the stop-distance check passed")
			}
			if tc.reason == "market_not_open" && d.RecordSpread {
				t.Fatal("spread recorded for a closed market")
			}
			if tc.reason == "spread_too_wide" && !d.RecordSpread {
				t.Fatal("spread not recorded for the spread refusal")
			}
		})
	}

	// A paper-trade read failure is recording-only and never blocks.
	in := entryPreBase()
	in.PaperTrades = &paperTradesFetch{Err: errors.New("db down")}
	if d := DecideEntryPre(in); d.Need != needGuard {
		t.Fatalf("paper trades error: need = %s, want guard", d.Need)
	}

	// A quote failure is an error return with a quote_error recording,
	// not a skip.
	in.PaperTrades = &paperTradesFetch{}
	in.Guard = &verdictFetch{Allowed: true}
	in.Unresolved = &verdictFetch{Allowed: true}
	in.Live = &verdictFetch{Allowed: true}
	quoteErr := errors.New("quote: no tick for USD_JPY")
	in.Quote = &quoteFetch{Err: quoteErr}
	d := DecideEntryPre(in)
	if !errors.Is(d.Err, quoteErr) || len(d.Effects) != 1 ||
		d.Effects[0].Kind != effectGateError || d.Effects[0].GateErrorKey != "quote_error" {
		t.Fatalf("quote error: %+v", d)
	}
}

func TestDecideGuardUnresolvedLive(t *testing.T) {
	if ok, why := decideGuard(guardInput{EnvActive: true}, "gmo"); ok ||
		why != "kill switch (KILL_SWITCH environment variable)" {
		t.Fatalf("env guard: %v %q", ok, why)
	}
	if ok, why := decideGuard(guardInput{SwitchesRead: true, ReadErr: errors.New("db")}, "gmo"); ok ||
		why != "kill switch state unknown: db" {
		t.Fatalf("read-failure guard: %v %q", ok, why)
	}
	rows := []KillSwitch{
		{Scope: "other", Active: true, Reason: "x"},
		{Scope: GlobalScope, Active: false, Reason: "y"},
		{Scope: "gmo", Active: true},
	}
	if ok, why := decideGuard(guardInput{SwitchesRead: true, Switches: rows}, "gmo"); ok ||
		why != "kill switch gmo (no reason given)" {
		t.Fatalf("row guard: %v %q", ok, why)
	}
	if ok, _ := decideGuard(guardInput{SwitchesRead: true, Switches: rows[:2]}, "gmo"); !ok {
		t.Fatal("inactive/other rows must not block")
	}

	if blocked, _ := decideUnresolved(nil, nil); blocked {
		t.Fatal("no unresolved orders must not block")
	}
	if blocked, why := decideUnresolved(nil, errors.New("db")); !blocked ||
		why != "entry refused: unresolved orders could not be read (db)" {
		t.Fatalf("unresolved read failure: %v %q", blocked, why)
	}
	o := UnresolvedOrder{Status: "unknown"}
	o.ClientOrderID, o.SettleType, o.Side, o.Symbol = "o1", "open", broker.SideBuy, "USD_JPY"
	if blocked, why := decideUnresolved([]UnresolvedOrder{o}, nil); !blocked ||
		!strings.Contains(why, "order o1 (open BUY USD_JPY) is unknown") {
		t.Fatalf("unresolved: %v %q", blocked, why)
	}

	// Live: paper broker and zero requirement are not applicable; an
	// unreadable count refuses; too few refuses with the counts.
	if ok, _ := decideLiveAllowed(paper.BrokerName, 20, "v1", "USD_JPY", 0, errors.New("db")); !ok {
		t.Fatal("paper broker must not be live-checked")
	}
	if ok, _ := decideLiveAllowed("gmo", 0, "v1", "USD_JPY", 0, nil); !ok {
		t.Fatal("zero requirement must not be live-checked")
	}
	if ok, why := decideLiveAllowed("gmo", 20, "v1", "USD_JPY", 0, errors.New("db")); ok ||
		why != "entry refused: paper trades of this version could not be counted (db)" {
		t.Fatalf("live count failure: %v %q", ok, why)
	}
	if ok, why := decideLiveAllowed("gmo", 20, "v1", "USD_JPY", 7, nil); ok ||
		why != "entry refused: version v1 has 7 closed paper trades on USD_JPY; 20 are required before real-money trading" {
		t.Fatalf("live too few: %v %q", ok, why)
	}
	if ok, _ := decideLiveAllowed("gmo", 20, "v1", "USD_JPY", 20, nil); !ok {
		t.Fatal("enough paper trades must pass")
	}
}

func entryPostBase() EntryPostInput {
	return EntryPostInput{
		DeploymentName: "dep", ClientOrderID: "o1", Side: broker.SideBuy,
		Units: decimal.NewFromInt(1000), Symbol: "USD_JPY",
		Price: decimal.RequireFromString("150.004"), Tick: openTick(),
		StopDistance: 0.5, EntryOrder: EntryMarket,
		Leverage: 25, MarginBuffer: 0.5,
	}
}

func TestDecideEntryPostOrder(t *testing.T) {
	in := entryPostBase()
	if d := DecideEntryPost(in); d.Need != needCreateOrder {
		t.Fatalf("need = %s, want create_order", d.Need)
	}

	// An existing row stops before any risk input is requested.
	in.Create = &createOrderFetch{Created: false}
	d := DecideEntryPost(in)
	if d.Need != needNone || d.Proceed {
		t.Fatalf("already acted: %+v", d)
	}
	if _, reason := intentReason(t, d.Effects); reason != "already_acted" {
		t.Fatalf("reason = %s", reason)
	}

	// A create failure records create_order_error and wraps the error.
	createErr := errors.New("db down")
	in.Create = &createOrderFetch{Err: createErr}
	d = DecideEntryPost(in)
	if !errors.Is(d.Err, createErr) || d.Err.Error() != "record order: db down" ||
		len(d.Effects) != 1 || d.Effects[0].GateErrorKey != "create_order_error" {
		t.Fatalf("create error: %+v", d)
	}

	// Created: risk inputs are requested next.
	in.Create = &createOrderFetch{Created: true}
	if d := DecideEntryPost(in); d.Need != needRiskInputs {
		t.Fatalf("need = %s, want risk_inputs", d.Need)
	}

	// A risk read failure records risk_error, marks the order rejected
	// (error ignored) and returns the error, with no intent effect.
	riskErr := errors.New("assets: broker down")
	in.RiskInputs = &riskInputsFetch{Err: riskErr}
	d = DecideEntryPost(in)
	if !errors.Is(d.Err, riskErr) || len(d.Effects) != 2 ||
		d.Effects[0].GateErrorKey != "risk_error" ||
		d.Effects[1].Kind != effectMarkOrderRejected || d.Effects[1].ReturnMarkError {
		t.Fatalf("risk read failure: %+v", d)
	}

	// A risk rejection notifies, classifies risk_rejected and marks the
	// order rejected, returning the mark's error.
	in.RiskInputs = &riskInputsFetch{
		Assets: broker.Assets{AvailableMargin: decimal.NewFromInt(1000)},
	}
	d = DecideEntryPost(in)
	if d.Err != nil || d.Proceed || len(d.Effects) != 3 {
		t.Fatalf("risk rejection: %+v", d)
	}
	if class, reason := intentReason(t, d.Effects); class != "rejected" ||
		!strings.HasPrefix(reason, "risk_rejected: risk: account margin:") {
		t.Fatalf("intent = %s/%s", class, reason)
	}
	if last := d.Effects[2]; last.Kind != effectMarkOrderRejected || !last.ReturnMarkError {
		t.Fatalf("mark effect: %+v", last)
	}
}

func TestDecideEntryPostPlans(t *testing.T) {
	in := entryPostBase()
	in.Create = &createOrderFetch{Created: true}
	in.RiskInputs = &riskInputsFetch{
		Assets: broker.Assets{AvailableMargin: decimal.NewFromInt(1000000)},
	}
	if d := DecideEntryPost(in); !d.Proceed || d.Plan.Limit {
		t.Fatalf("market plan: %+v", d)
	}

	// Limit buy rests at BID, planned stop below it, default wait.
	in.EntryOrder = EntryLimit
	d := DecideEntryPost(in)
	if !d.Proceed || !d.Plan.Limit ||
		!d.Plan.LimitPrice.Equal(decimal.RequireFromString("150.000")) ||
		!d.Plan.PlannedStop.Equal(decimal.RequireFromString("149.500")) ||
		d.Plan.Wait != defaultLimitWait {
		t.Fatalf("limit buy plan: %+v", d.Plan)
	}

	// Limit sell rests at ASK, planned stop above it, configured wait.
	in.Side = broker.SideSell
	in.LimitWait = 90 * time.Second
	d = DecideEntryPost(in)
	if !d.Plan.LimitPrice.Equal(decimal.RequireFromString("150.004")) ||
		!d.Plan.PlannedStop.Equal(decimal.RequireFromString("150.504")) ||
		d.Plan.Wait != 90*time.Second {
		t.Fatalf("limit sell plan: %+v", d.Plan)
	}

	// The market fallback overrides a limit deployment.
	in.AtMarket = true
	if d := DecideEntryPost(in); !d.Proceed || d.Plan.Limit {
		t.Fatalf("fallback plan: %+v", d)
	}

	// Exposure limits are part of the pure risk verdict.
	in.AtMarket = false
	in.AccountLimits = risk.Limits{MaxOpenPositions: 1}
	in.RiskInputs.Account = risk.Exposure{OpenPositions: 1}
	if d := DecideEntryPost(in); d.Proceed {
		t.Fatalf("exposure limit must reject: %+v", d)
	}
}

func TestDecideCloseOrder(t *testing.T) {
	in := CloseInput{
		DeploymentName: "dep", Reason: "signal", PositionSide: broker.SideBuy,
		PositionUnits: decimal.NewFromInt(1000), ClientOrderID: "c1",
	}
	if d := DecideClose(in); d.Need != needQuote {
		t.Fatalf("need = %s, want quote", d.Need)
	}

	// Closed market defers: pendingExit set, intent classified, logged
	// only when the pending reason changes.
	tick := openTick()
	tick.Status = market.StatusClosed
	in.Quote = &quoteFetch{Tick: tick}
	d := DecideClose(in)
	if _, reason := intentReason(t, d.Effects); reason != "market_closed_deferred" {
		t.Fatalf("reason = %s", reason)
	}
	logs := 0
	for _, e := range d.Effects {
		if e.Kind == effectLog {
			logs++
		}
		if e.Kind == effectSetPendingExit && e.PendingExit != "signal" {
			t.Fatalf("pendingExit = %q", e.PendingExit)
		}
	}
	if logs != 1 {
		t.Fatalf("deferral logs = %d, want 1", logs)
	}
	in.PendingExitBefore = "signal"
	for _, e := range DecideClose(in).Effects {
		if e.Kind == effectLog {
			t.Fatal("repeated deferral must not log again")
		}
	}

	// Open market: cancel-stop result is requested next; its error
	// defers and records cancel_stop_error.
	in.Quote = &quoteFetch{Tick: openTick()}
	if d := DecideClose(in); d.Need != needCancelStop {
		t.Fatalf("need = %s, want cancel_stop", d.Need)
	}
	cancelErr := errors.New("cancel failed")
	in.CancelStop = &cancelStopFetch{Err: cancelErr}
	d = DecideClose(in)
	if !errors.Is(d.Err, cancelErr) || len(d.Effects) != 2 ||
		d.Effects[0].Kind != effectSetPendingExit ||
		d.Effects[1].GateErrorKey != "cancel_stop_error" {
		t.Fatalf("cancel error: %+v", d)
	}

	// Position already gone after the cancel.
	in.CancelStop = &cancelStopFetch{StillOpen: false}
	d = DecideClose(in)
	if _, reason := intentReason(t, d.Effects); reason != "position_already_closed" {
		t.Fatalf("reason = %s", reason)
	}

	// Still open: the plan (opposite side) is available before the
	// order row is created, then an existing row is already_acted.
	in.CancelStop = &cancelStopFetch{StillOpen: true}
	d = DecideClose(in)
	if d.Need != needCreateOrder || d.Plan.Side != broker.SideSell ||
		!d.Plan.Units.Equal(decimal.NewFromInt(1000)) {
		t.Fatalf("close plan stage: %+v", d)
	}
	in.Create = &createOrderFetch{Created: false}
	if _, reason := intentReason(t, DecideClose(in).Effects); reason != "already_acted" {
		t.Fatalf("reason = %s", reason)
	}
	in.Create = &createOrderFetch{Created: true}
	if d := DecideClose(in); !d.Proceed || d.Plan.Side != broker.SideSell {
		t.Fatalf("proceed: %+v", d)
	}

	// Closing a short buys.
	in.PositionSide = broker.SideSell
	if d := DecideClose(in); d.Plan.Side != broker.SideBuy {
		t.Fatalf("short close side = %s", d.Plan.Side)
	}

	// Quote failure is an error with a quote_error recording.
	quoteErr := errors.New("quote: down")
	in.Quote = &quoteFetch{Err: quoteErr}
	d = DecideClose(in)
	if !errors.Is(d.Err, quoteErr) || len(d.Effects) != 1 ||
		d.Effects[0].GateErrorKey != "quote_error" {
		t.Fatalf("quote error: %+v", d)
	}
}
