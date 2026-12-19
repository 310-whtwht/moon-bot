package trader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/shopspring/decimal"
)

// Config holds the trader settings shared by all runners.
type Config struct {
	AccountLimits risk.Limits
	GlobalLimits  risk.Limits
	// MarginBuffer is the share of available margin one order may use.
	MarginBuffer float64
	Leverage     float64
	// WarmupBars is how many closed bars are replayed to prime indicators.
	WarmupBars int
	// MaxSignalAge: a signal is only acted on if its bar closed this recently.
	// Older signals (bot was down, data was late) are skipped.
	MaxSignalAge time.Duration
	// FillPollInterval / FillPollAttempts: after an order is accepted, its fills
	// are polled this often, this many times. Also used to look up an order
	// whose result is unknown.
	FillPollInterval time.Duration
	FillPollAttempts int
	// ReconcileInterval is how often positions are compared with the broker.
	ReconcileInterval time.Duration
	// Data is the outside data scripts read with data(name) (optional).
	Data strategy.Data
	// LiveMinPaperTrades: a real-money broker only takes entries once the
	// strategy version has this many closed paper trades on the same symbol.
	// Zero turns the check off.
	LiveMinPaperTrades int
	// CodeRevision is the git revision of the running code, recorded on
	// each strategy session for replay. Empty records as "unknown"; it is
	// never guessed.
	CodeRevision string
}

// HardMaxLiveUnits caps the size of any order sent to a real-money broker,
// whatever the configuration says. Raise it deliberately, in code.
const HardMaxLiveUnits = 10000

func (c Config) withDefaults() Config {
	if c.WarmupBars == 0 {
		c.WarmupBars = 500
	}
	if c.MaxSignalAge == 0 {
		c.MaxSignalAge = 5 * time.Minute
	}
	if c.Leverage == 0 {
		c.Leverage = 25
	}
	if c.MarginBuffer == 0 {
		c.MarginBuffer = 0.5
	}
	if c.FillPollInterval == 0 {
		c.FillPollInterval = 500 * time.Millisecond
	}
	if c.FillPollAttempts == 0 {
		c.FillPollAttempts = 10
	}
	if c.ReconcileInterval == 0 {
		c.ReconcileInterval = 5 * time.Minute
	}
	return c
}

// Runner trades one deployment.
//
// Version switching: the runner uses the strategy's active version. When the
// active version changes while a position is open, the runner keeps the
// version that opened the position until it is closed, so a position is always
// exited by the rules it was entered with.
type Runner struct {
	dep      Deployment
	broker   broker.Broker
	store    Store
	guard    Guard
	notifier Notifier
	cfg      Config
	now      func() time.Time
	logf     func(format string, args ...any)
	// halt stops new entries on a broker (kill switch). Called when an
	// order's outcome cannot be determined.
	halt func(ctx context.Context, brokerName, reason string)

	mu      sync.Mutex
	strat   strategy.Strategy
	version Version
	// resolvedParams are the parameters the current strategy instance was
	// created with (defaults applied), for replay recording.
	resolvedParams strategy.Params
	// sessionID identifies the current strategy instance in replay
	// records; dataRec remembers the data(name) answers of the bar being
	// judged; pending is that bar's decision record while the gate runs.
	sessionID string
	dataRec   *recordingData
	pending   *pendingDecision
	// lastWorking is the latest working-entry resolution, for replay
	// recording of the bar decision that forced it (R3a).
	lastWorking *workingOutcome
	// replayFailures counts replay recording failures. Recording never
	// blocks trading; the count is logged with each failure.
	replayFailures int
	lastBar        time.Time // open time of the last bar fed to the strategy
	pos            *Position
	loaded         bool
	// pendingExit is the reason of an exit that could not be executed yet
	// (market closed, broker error). It is retried on every poll and tick.
	// working is a limit entry waiting for its fill (nil when there is none).
	working *workingEntry
	// decision is the bar decision being acted on, so a limit entry resolved
	// later can add its outcome to the same record.
	decision *BarDecision
	// pollStartedAt / barsFetchedAt stamp the current Poll for the latency
	// breakdown recorded on each BarDecision it judges.
	pollStartedAt time.Time
	barsFetchedAt time.Time
	// outcomes collects what happened while acting on the current bar's signal.
	outcomes []string
	// strategyErr is the last strategy failure reported, so it is reported once.
	strategyErr string
	pendingExit string

	lastReconcile time.Time
	lastMismatch  string // the mismatch already reported, to avoid repeating it
	// unresolvedNotified is the last unresolved state reported per order, so
	// periodic re-lookups do not repeat the same notice.
	unresolvedNotified map[string]map[string]bool
	tickSize           decimal.Decimal
	tickLoaded         bool
}

// SetDeployment updates the deployment settings (e.g. enabled flag).
func (r *Runner) SetDeployment(d Deployment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dep = d
}

// Busy reports whether the runner holds a position or has an entry waiting at
// the broker: either way it must keep running.
func (r *Runner) Busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pos != nil || r.working != nil
}

// HasPosition reports whether the runner currently holds a position.
func (r *Runner) HasPosition() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pos != nil
}

// Poll processes bars that closed since the last call. Call it periodically.
func (r *Runner) Poll(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pollStartedAt, r.barsFetchedAt = r.now(), time.Time{}

	if !r.loaded {
		pos, err := r.store.OpenPosition(ctx, r.dep.ID)
		if err != nil {
			return fmt.Errorf("load position: %w", err)
		}
		r.pos, r.loaded = pos, true
		r.withdrawLeftoverOrders(ctx)
		r.scanUnresolvedAtStartUp(ctx)
	}
	if err := r.checkWorking(ctx, false); err != nil {
		return err
	}
	if r.now().Sub(r.lastReconcile) >= r.cfg.ReconcileInterval {
		// Not fatal: a failed check is logged and tried again on the next poll.
		if err := r.reconcile(ctx); err != nil {
			r.lastReconcile = time.Time{}
			r.logf("%s: %v", r.dep.Name, err)
		}
	}
	if err := r.retryPendingExit(ctx); err != nil {
		return err
	}
	if err := r.ensureStrategy(ctx); err != nil {
		return err
	}

	barLen, _ := r.dep.Timeframe.Duration()
	// The bar after lastBar cannot have closed before lastBar + 2 bars; skip the API call until then.
	if r.now().Before(r.lastBar.Add(2 * barLen)) {
		return nil
	}
	bars, err := r.closedBarsSince(ctx, r.lastBar)
	if err != nil {
		return err
	}
	r.barsFetchedAt = r.now()
	for i, bar := range bars {
		view := r.view()
		r.dataRecorder().reset()
		sig := r.strat.OnBar(toStrategyBar(bar), view)
		r.lastBar = bar.OpenTime
		decision := r.logBar(ctx, bar, sig)
		pending := r.beginDecision(bar, view, sig, decision.Detail, i, len(bars))
		r.pending = pending
		r.outcomes = nil
		r.decision = &decision
		// Strategy error, then Hold, then freshness (DecideFreshness).
		// The clock is read only when the decision asks for it, after
		// the error and Hold checks, exactly once, as before.
		freshIn := FreshnessInput{
			DeploymentName: r.dep.Name, Action: sig.Action,
			BarOpenTime: bar.OpenTime, BarLen: barLen,
			Index: i, BatchLen: len(bars), MaxSignalAge: r.cfg.MaxSignalAge,
		}
		if f, ok := r.strat.(strategy.Failer); ok && f.Err() != nil {
			freshIn.StrategyErr = f.Err()
			freshIn.StrategyErrReported = f.Err().Error() == r.strategyErr
		}
		fresh := DecideFreshness(freshIn)
		if fresh.Need == needNow {
			now := r.now()
			freshIn.Now = &now
			fresh = DecideFreshness(freshIn)
		}
		if fresh.RecordFreshness {
			r.gateSet("bar_age_ns", int64(fresh.Age))
			r.gateSet("fresh", fresh.Fresh)
		}
		_ = r.runGateEffects(ctx, "", fresh.Effects)
		switch fresh.Outcome {
		case freshnessStrategyError, freshnessHold:
			r.finishDecision(ctx, pending)
			continue
		case freshnessStale:
			r.recordResult(ctx, decision)
			r.finishDecision(ctx, pending)
			continue
		}
		// A new signal replaces an entry that is still waiting for its price.
		// Resolving the old entry is not part of this bar's decision, so its
		// gate capture is suspended meanwhile.
		r.pending = nil
		r.lastWorking = nil
		err := r.checkWorking(ctx, true)
		r.pending = pending
		r.gateSet("check_working", r.lastWorking.canonical())
		if err != nil {
			r.setIntent("error", "check_working: "+err.Error())
			r.finishDecision(ctx, pending)
			return err
		}
		err = r.act(ctx, sig, bar)
		if err != nil {
			r.notify("error", err.Error())
			r.setIntent("error", err.Error())
		}
		if r.working != nil {
			// What follows (fill, cancel) is added to this bar's record later.
			r.working.notes = append([]string(nil), r.outcomes...)
		}
		r.recordResult(ctx, decision)
		r.finishDecision(ctx, pending)
		if err != nil {
			return err
		}
	}
	if r.working == nil {
		// The decision is settled; do not let a later tick-driven close stamp
		// its order times onto this bar. A working limit entry keeps it.
		r.decision = nil
	}
	return nil
}

// logBar records every bar the strategy has judged, including the ones with
// no signal, so the log and the UI show that bars are being processed and why
// nothing was traded.
func (r *Runner) logBar(ctx context.Context, bar market.Bar, sig strategy.Signal) BarDecision {
	d := BarDecision{
		DeploymentID: r.dep.ID, BarTime: bar.OpenTime, Close: bar.Close,
		Action: string(sig.Action), DecidedAt: r.now(),
	}
	if !r.pollStartedAt.IsZero() {
		t := r.pollStartedAt
		d.PollStartedAt = &t
	}
	if !r.barsFetchedAt.IsZero() {
		t := r.barsFetchedAt
		d.BarsFetchedAt = &t
	}
	holding := "flat"
	if r.pos != nil {
		d.Holding = r.pos.Side
		holding = "holding " + string(r.pos.Side)
	}
	seen := ""
	if e, ok := r.strat.(strategy.Explainer); ok {
		d.Detail = e.Explain()
		seen = " [" + d.Detail + "]"
	}
	r.logf("%s: bar %s close %s -> %s (%s)%s",
		r.dep.Name, bar.OpenTime.Format(time.RFC3339), bar.Close.String(), sig.Action, holding, seen)

	r.recordBar(ctx, d)
	return d
}

func (r *Runner) recordBar(ctx context.Context, d BarDecision) {
	if rec, ok := r.store.(BarRecorder); ok {
		if err := rec.RecordBar(ctx, d); err != nil {
			r.logf("%s: record bar decision: %v", r.dep.Name, err)
		}
	}
}

// recordResult adds what became of a bar's signal to its decision: every
// notice raised while acting on it (opened, skipped, rejected, ...).
func (r *Runner) recordResult(ctx context.Context, d BarDecision) {
	if len(r.outcomes) == 0 && d.OrderSentAt == nil {
		return
	}
	d.Result = strings.Join(r.outcomes, " / ")
	if len(d.Result) > maxResultLen {
		d.Result = d.Result[:maxResultLen]
	}
	r.outcomes = nil
	r.recordBar(ctx, d)
}

// markOrderSent / markAck / markFilled stamp the latency breakdown on the
// bar decision being acted on. A signal can send two orders (a reversal
// closes, then opens): the first send is kept, ack and fill track the last
// order. Recording only; a nil decision (tick-driven close, retry) is fine.
func (r *Runner) markOrderSent() {
	if r.decision != nil && r.decision.OrderSentAt == nil {
		t := r.now()
		r.decision.OrderSentAt = &t
	}
}

func (r *Runner) markAck() {
	if r.decision != nil {
		t := r.now()
		r.decision.AckAt = &t
	}
}

func (r *Runner) markFilled(at time.Time) {
	markFilledOn(r.decision, at, r.now)
}

// markFilledOn stamps the broker-reported execution time (falling back to
// the observation time when the broker did not report one).
func markFilledOn(d *BarDecision, at time.Time, now func() time.Time) {
	if d == nil {
		return
	}
	if at.IsZero() {
		at = now()
	}
	d.FilledAt = &at
}

// note keeps one line of what happened to the signal being acted on.
func (r *Runner) note(kind, msg string) {
	r.outcomes = append(r.outcomes, kind+": "+msg)
}

const maxResultLen = 600

// retryPendingExit re-attempts an exit that failed or was deferred. The order
// ID changes every minute, so a rejected attempt does not block the next one.
func (r *Runner) retryPendingExit(ctx context.Context) error {
	if r.pendingExit == "" {
		return nil
	}
	if r.pos == nil {
		r.pendingExit = ""
		return nil
	}
	tag := fmt.Sprintf("retry-%s-%d", r.pos.ID[:8], r.now().Unix()/60)
	return r.close(ctx, tag, r.pendingExit)
}

// ensureStrategy builds the strategy on first use and when the active version
// changes while flat, then warms it up on history without trading.
func (r *Runner) ensureStrategy(ctx context.Context) error {
	want, err := r.wantedVersion(ctx)
	if err != nil {
		return err
	}
	if r.strat != nil && want.ID == r.version.ID {
		return nil
	}
	if r.strat != nil && r.working != nil {
		// An entry is waiting at the broker: the position it may become
		// belongs to the version that asked for it, so the switch waits.
		return nil
	}

	def, err := strategy.Define(want.Type, want.Script)
	if err != nil {
		return fmt.Errorf("version %s: %w", want.ID, err)
	}
	strat, resolved, err := def.WithData(r.dataRecorder()).New(want.Params)
	if err != nil {
		return fmt.Errorf("version %s: %w", want.ID, err)
	}

	barLen, err := r.dep.Timeframe.Duration()
	if err != nil {
		return err
	}
	// Twice the bar count in calendar time covers weekend gaps.
	since := r.now().Add(-time.Duration(r.cfg.WarmupBars*2) * barLen)
	bars, err := r.closedBarsSince(ctx, since)
	if err != nil {
		return fmt.Errorf("warmup: %w", err)
	}
	if len(bars) > r.cfg.WarmupBars {
		bars = bars[len(bars)-r.cfg.WarmupBars:]
	}
	r.lastBar = since
	warmup := make([]any, 0, len(bars))
	for _, bar := range bars {
		r.dataRecorder().reset()
		strat.OnBar(toStrategyBar(bar), nil) // prime indicators; signals are ignored
		warmup = append(warmup, barCanonical(bar, r.dataRecorder().snapshot()))
		r.lastBar = bar.OpenTime
	}

	reason := "start"
	if r.strat != nil {
		reason = "version_switch"
		r.logf("%s: switched strategy version %s -> %s", r.dep.Name, r.version.ID, want.ID)
	}
	r.strat, r.version, r.resolvedParams = strat, want, resolved
	r.recordSession(ctx, reason, want, resolved, bars, warmup)
	// A script that failed on history is kept (it only holds) rather than
	// retried on every poll: it will not run on live bars either. Activating a
	// fixed version replaces it.
	r.strategyErr = ""
	if f, ok := strat.(strategy.Failer); ok && f.Err() != nil {
		r.strategyErr = f.Err().Error()
		r.logf("%s: strategy stopped during warm-up: %s", r.dep.Name, r.strategyErr)
		r.notify("error", "strategy stopped: "+r.strategyErr)
	}
	r.logf("%s: strategy %s ready (version %s, %d warmup bars, last bar %s)",
		r.dep.Name, want.Type, want.ID, len(bars), r.lastBar.Format(time.RFC3339))
	return nil
}

// wantedVersion is the position's version while a position is open, else the active one.
func (r *Runner) wantedVersion(ctx context.Context) (Version, error) {
	if r.pos != nil && r.pos.StrategyVersionID != "" {
		if r.strat != nil && r.version.ID == r.pos.StrategyVersionID {
			return r.version, nil
		}
		return r.store.Version(ctx, r.pos.StrategyVersionID)
	}
	return r.store.ActiveVersion(ctx, r.dep.StrategyID)
}

// closedBarsSince returns BID bars that opened after `after` and have fully closed.
func (r *Runner) closedBarsSince(ctx context.Context, after time.Time) ([]market.Bar, error) {
	barLen, err := r.dep.Timeframe.Duration()
	if err != nil {
		return nil, err
	}
	now := r.now()
	from := after.Add(time.Nanosecond)
	if !from.Before(now) {
		return nil, nil
	}
	bars, err := r.broker.Bars(ctx, broker.BarsRequest{
		Symbol: r.dep.Symbol, Timeframe: r.dep.Timeframe, PriceType: market.PriceBid, From: from, To: now,
	})
	if errors.Is(err, broker.ErrNoData) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bars: %w", err)
	}
	closed := bars[:0]
	for _, b := range bars {
		if !b.OpenTime.Add(barLen).After(now) {
			closed = append(closed, b)
		}
	}
	return closed, nil
}

func (r *Runner) view() *strategy.Position {
	if r.pos == nil {
		return nil
	}
	side := strategy.Long
	if r.pos.Side == broker.SideSell {
		side = strategy.Short
	}
	return &strategy.Position{Side: side, EntryPrice: r.pos.OpenPrice.InexactFloat64(), EntryTime: r.pos.OpenedAt}
}

func toStrategyBar(b market.Bar) strategy.Bar {
	return strategy.Bar{
		Time: b.OpenTime, Open: b.Open.InexactFloat64(), High: b.High.InexactFloat64(),
		Low: b.Low.InexactFloat64(), Close: b.Close.InexactFloat64(),
	}
}

func (r *Runner) act(ctx context.Context, sig strategy.Signal, bar market.Bar) error {
	tag := fmt.Sprintf("%d", bar.OpenTime.Unix())
	switch sig.Action {
	case strategy.Exit:
		if r.pos != nil {
			return r.close(ctx, tag, "signal")
		}
		r.setIntent("skipped", "exit_without_position")
	case strategy.EnterLong, strategy.EnterShort:
		side := broker.SideBuy
		if sig.Action == strategy.EnterShort {
			side = broker.SideSell
		}
		if r.pos != nil {
			if r.pos.Side == side {
				r.setIntent("skipped", "already_holding_same_side")
				return nil
			}
			if err := r.close(ctx, tag, "signal"); err != nil {
				return err
			}
			if r.pos != nil {
				r.setIntent("skipped", "close_did_not_happen")
				return nil // close did not happen (e.g. market closed); do not stack positions
			}
		}
		stopDistance := bar.Close.InexactFloat64() - sig.StopLoss
		if side == broker.SideSell {
			stopDistance = sig.StopLoss - bar.Close.InexactFloat64()
		}
		return r.open(ctx, tag, side, stopDistance, sig.Reason, false)
	}
	return nil
}

// errNoQuote: the broker answered but carried no tick for the symbol, as
// opposed to the quote read itself failing. The message is unchanged.
var errNoQuote = errors.New("no tick")

func (r *Runner) quote(ctx context.Context) (market.Tick, error) {
	ticks, err := r.broker.Ticks(ctx)
	if err != nil {
		return market.Tick{}, fmt.Errorf("quote: %w", err)
	}
	for _, t := range ticks {
		if t.Key.Symbol == r.dep.Symbol {
			return t, nil
		}
	}
	return market.Tick{}, fmt.Errorf("quote: %w for %s", errNoQuote, r.dep.Symbol)
}

// deploymentKey is a short, stable stand-in for a deployment ID in order IDs.
// It is a hash of the whole ID rather than its first characters: deployment
// IDs can share a prefix (the seeded ones do), and two deployments acting on
// the same bar must never produce the same order ID.
func deploymentKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:4])
}

// clientOrderID is deterministic per deployment, bar and action, so retrying
// the same decision can never place a second order.
func (r *Runner) clientOrderID(tag, action string) string {
	return fmt.Sprintf("%s-%s-%s", deploymentKey(r.dep.ID), tag, action)
}

// open sends an entry. atMarket forces a market order whatever the deployment
// says (the fallback after a limit entry was not filled).
func (r *Runner) open(ctx context.Context, tag string, side broker.Side, stopDistance float64, reason string, atMarket bool) error {
	if atMarket {
		r.gateSection("open_fallback")
	} else {
		r.gateSection("open")
	}
	r.gateSet("side", string(side))
	r.gateSet("stop_distance", canonFloat(stopDistance))
	r.gateSet("at_market", atMarket)
	r.gateSet("deployment_enabled", r.dep.Enabled)

	// Pre-order gate (DecideEntryPre), staged: each input is fetched
	// only when the decision reaches it, in the previous order, with
	// the same gate recording at fetch time. In particular the quote
	// is read only after the guard, unresolved-order, stop-distance,
	// hard-cap and live checks pass.
	preIn := EntryPreInput{
		DeploymentName: r.dep.Name, Enabled: r.dep.Enabled, Side: side,
		StopDistance: stopDistance, Broker: r.dep.Broker,
		Units: r.dep.Units, MaxSpread: r.dep.MaxSpread,
	}
	var pre EntryPreDecision
	recordedUnits, recordedSpread := false, false
	for {
		pre = DecideEntryPre(preIn)
		if pre.RecordUnits && !recordedUnits {
			recordedUnits = true
			r.gateSet("units", canonDecimal(r.dep.Units))
			r.gateSet("hard_max_live_units", HardMaxLiveUnits)
		}
		if pre.RecordSpread && !recordedSpread {
			recordedSpread = true
			r.gateSet("spread", canonDecimal(pre.Plan.Spread))
			r.gateSet("max_spread", canonDecimal(r.dep.MaxSpread))
		}
		switch pre.Need {
		case needNone:
		case needPaperTrades:
			// Paper trade count is gate evidence even on the paper
			// broker, where the live check does not consult it.
			// Recording only: a read failure is recorded, never
			// acted on.
			n, err := r.store.PaperTradeCount(ctx, r.version.ID, r.dep.Symbol)
			if err != nil {
				r.gateError("paper_trades_error", err, "read_failure")
			} else {
				r.gateSet("paper_trades", n)
			}
			preIn.PaperTrades = &paperTradesFetch{Count: n, Err: err}
			continue
		case needGuard:
			// Record the guard input itself (switch rows, environment
			// switch, read failure), not only its verdict, so the
			// decision can be re-run from the record (R3a). Guards
			// that cannot report their input record that fact
			// instead of a guess.
			var ok bool
			var why string
			if sg, isSwitch := r.guard.(interface {
				entriesAllowedDetail(context.Context, string) (bool, string, guardInput)
			}); isSwitch {
				var in guardInput
				ok, why, in = sg.entriesAllowedDetail(ctx, r.dep.Broker)
				r.gateSet("guard_input", guardInputCanonical(in))
			} else {
				ok, why = r.guard.EntriesAllowed(ctx, r.dep.Broker)
				r.gateSet("guard_input", map[string]any{"detail_available": false})
			}
			r.gateSet("guard_allowed", ok)
			r.gateSet("guard_reason", why)
			preIn.Guard = &verdictFetch{Allowed: ok, Reason: why}
			continue
		case needUnresolved:
			// An unresolved order on the account blocks new entries
			// even after the kill switch is released. Exits never
			// pass through here.
			blocked, why := r.entriesBlockedByUnresolved(ctx)
			r.gateSet("unresolved_blocked", blocked)
			r.gateSet("unresolved_reason", why)
			preIn.Unresolved = &verdictFetch{Allowed: !blocked, Reason: why}
			continue
		case needLive:
			ok, why := r.liveAllowed(ctx)
			preIn.Live = &verdictFetch{Allowed: ok, Reason: why}
			continue
		case needQuote:
			tick, err := r.quote(ctx)
			if err == nil {
				r.gateSet("quote", quoteCanonical(tick))
			}
			preIn.Quote = &quoteFetch{Tick: tick, Err: err}
			continue
		default:
			return fmt.Errorf("entry gate: unexpected input request %s", pre.Need)
		}
		break
	}
	if err := r.runGateEffects(ctx, "", pre.Effects); err != nil {
		return err
	}
	if pre.Err != nil {
		return pre.Err
	}
	if !pre.Proceed {
		return nil
	}
	tick, price := pre.Plan.Tick, pre.Plan.Price

	order := Order{
		ClientOrderID: r.clientOrderID(tag, "open"), DeploymentID: r.dep.ID,
		Broker: r.dep.Broker, AccountID: r.dep.AccountID,
		StrategyID: r.dep.StrategyID, StrategyVersionID: r.version.ID,
		Symbol: r.dep.Symbol, Side: side, SettleType: "open", Units: r.dep.Units,
	}

	// Post-order gate (DecideEntryPost), staged the same way: assets
	// and exposure are read only after the order row was created, and
	// not at all when the row already exists.
	postIn := EntryPostInput{
		DeploymentName: r.dep.Name, ClientOrderID: order.ClientOrderID,
		Side: side, Units: r.dep.Units, Symbol: r.dep.Symbol, Price: price,
		Tick: tick, StopDistance: stopDistance,
		EntryOrder: r.dep.EntryOrder, AtMarket: atMarket, LimitWait: r.dep.LimitWait,
		Leverage: r.cfg.Leverage, MarginBuffer: r.cfg.MarginBuffer,
		AccountLimits: r.cfg.AccountLimits, GlobalLimits: r.cfg.GlobalLimits,
	}
	var post EntryPostDecision
	for {
		post = DecideEntryPost(postIn)
		switch post.Need {
		case needNone:
		case needCreateOrder:
			created, err := r.store.CreateOrder(ctx, order)
			if err == nil {
				r.noteOrderIntent(order, created)
			}
			postIn.Create = &createOrderFetch{Created: created, Err: err}
			continue
		case needRiskInputs:
			postIn.RiskInputs = r.fetchRiskInputs(ctx, price)
			continue
		default:
			return fmt.Errorf("entry gate: unexpected input request %s", post.Need)
		}
		break
	}
	if err := r.runGateEffects(ctx, order.ClientOrderID, post.Effects); err != nil {
		return err
	}
	if post.Err != nil {
		return post.Err
	}
	if !post.Proceed {
		return nil
	}

	if post.Plan.Limit {
		return r.placeLimit(ctx, tag, order, tick, stopDistance, reason, post.Plan)
	}

	fill, err := r.send(ctx, order, func() (broker.OrderAck, error) {
		return r.broker.PlaceOpen(ctx, broker.OpenOrder{
			ClientOrderID: order.ClientOrderID, Symbol: order.Symbol, Side: side,
			Type: broker.OrderMarket, Size: order.Units, StrategyVersionID: r.version.ID,
		})
	})
	if errors.Is(err, errPartialFill) {
		r.setIntent("order_placed", "partial_fill")
		return r.openPartial(ctx, order, fill, side, tick, stopDistance, reason, err)
	}
	if errors.Is(err, errUnresolved) {
		r.setIntent("order_placed", "outcome_unknown")
		return r.unresolved(ctx, order, fill.BrokerOrderID, err)
	}
	if err != nil {
		r.notify("rejected", err.Error())
		r.setIntent("rejected", "broker_rejected: "+err.Error())
		return r.store.MarkOrderRejected(ctx, order.ClientOrderID, err.Error())
	}
	r.setIntent("order_placed", "filled")
	if err := r.store.MarkOrderFilled(ctx, order, fill); err != nil {
		return fmt.Errorf("record fill: %w", err)
	}

	return r.enter(ctx, fill, side, tick, stopDistance, reason)
}

// enter records the position a filled entry created and protects it.
func (r *Runner) enter(ctx context.Context, fill Fill, side broker.Side, tick market.Tick, stopDistance float64, reason string) error {
	// Keep the stop distance the strategy chose, anchored at the price the
	// position can actually be closed at.
	dist := decimal.NewFromFloat(stopDistance)
	stop := tick.Bid.Sub(dist)
	if side == broker.SideSell {
		stop = tick.Ask.Add(dist)
	}
	stop = r.roundToTick(ctx, stop)
	pos := Position{
		ID: uuid.NewString(), DeploymentID: r.dep.ID, Broker: r.dep.Broker, AccountID: r.dep.AccountID,
		BrokerPositionID: fill.BrokerPositionID, Symbol: r.dep.Symbol, Side: side, Units: fill.Size,
		OpenPrice: fill.Price, StopPrice: stop, ExpectedOpenPrice: expectedFill(side, tick), Fees: fill.Fee,
		StrategyID: r.dep.StrategyID, StrategyVersionID: r.version.ID, OpenedAt: fill.At,
	}
	// The stop goes to the broker first, so the position row already carries
	// the stop order's ID when it is written.
	r.placeProtectiveStop(ctx, &pos)
	if err := r.store.InsertPosition(ctx, pos); err != nil {
		return fmt.Errorf("record position: %w", err)
	}
	r.pos = &pos
	r.notify("opened", fmt.Sprintf("%s %s %s @ %s, stop %s (%s)",
		side, fill.Size.String(), r.dep.Symbol, fill.Price.String(), stop.StringFixed(3), reason))
	return nil
}

// expectedFill is the quote an order on this side is expected to fill at.
func expectedFill(side broker.Side, tick market.Tick) decimal.Decimal {
	if side == broker.SideSell {
		return tick.Bid
	}
	return tick.Ask
}

// liveAllowed fetches the paper-trade count (only when the check
// applies) and records it; the verdict itself is decideLiveAllowed.
func (r *Runner) liveAllowed(ctx context.Context) (bool, string) {
	need := r.cfg.LiveMinPaperTrades
	r.gateSet("live_min_paper_trades", need)
	if !liveCheckApplicable(r.dep.Broker, need) {
		r.gateSet("live_check", "not_applicable")
		return decideLiveAllowed(r.dep.Broker, need, r.version.ID, r.dep.Symbol, 0, nil)
	}
	n, err := r.store.PaperTradeCount(ctx, r.version.ID, r.dep.Symbol)
	if err != nil {
		r.gateError("live_check_error", err, "read_failure")
	} else {
		r.gateSet("live_paper_trades", n)
	}
	return decideLiveAllowed(r.dep.Broker, need, r.version.ID, r.dep.Symbol, n, err)
}

// fetchRiskInputs reads assets, then exposure, recording each failure and
// the risk snapshot exactly where checkRisk used to; the risk verdict
// itself is risk.CheckOpen inside DecideEntryPost.
func (r *Runner) fetchRiskInputs(ctx context.Context, price decimal.Decimal) *riskInputsFetch {
	assets, err := r.broker.Assets(ctx)
	if err != nil {
		r.gateError("assets_error", err, "broker_read_failure")
		return &riskInputsFetch{Err: fmt.Errorf("assets: %w", err)}
	}
	now := r.now()
	account, global, err := r.store.Exposure(ctx, r.dep.Broker, r.dep.AccountID, risk.TradingDayStart(now), risk.TradingWeekStart(now))
	if err != nil {
		r.gateError("exposure_error", err, "read_failure")
		return &riskInputsFetch{Err: fmt.Errorf("exposure: %w", err)}
	}
	r.gateSet("risk", map[string]any{
		"price":              canonDecimal(price),
		"available_margin":   canonDecimal(assets.AvailableMargin),
		"equity":             canonDecimal(assets.Equity),
		"account_exposure":   exposureCanonical(account),
		"global_exposure":    exposureCanonical(global),
		"account_limits":     limitsCanonical(r.cfg.AccountLimits),
		"global_limits":      limitsCanonical(r.cfg.GlobalLimits),
		"leverage":           canonFloat(r.cfg.Leverage),
		"margin_buffer":      canonFloat(r.cfg.MarginBuffer),
		"trading_day_start":  canonTime(risk.TradingDayStart(now)),
		"trading_week_start": canonTime(risk.TradingWeekStart(now)),
		"risk_checked_at":    canonTime(now),
	})
	return &riskInputsFetch{Assets: assets, Account: account, Global: global}
}

// errUnresolved: the order was sent but nobody can tell whether it executed.
var errUnresolved = errors.New("order outcome could not be determined")

// errPartialFill: part of the order filled and the remainder is not (yet)
// accounted for. The fill that did happen is returned with it.
var errPartialFill = errors.New("order partially filled")

// Order statuses a broker can report on an acknowledgement (GMO's set; the
// paper broker reports the same words).
func ackTerminal(status string) bool { return status == "CANCELED" || status == "EXPIRED" }

func ackKnown(status string) bool {
	switch status {
	case "", "WAITING", "ORDERED", "MODIFYING", "EXECUTED", "CANCELED", "EXPIRED":
		return true
	}
	return false
}

// send places an order and collects its fill.
//
// A real broker reports fills a moment after accepting a market order, so
// they are polled until the full size has filled. If the broker's answer
// never arrived (ErrUnknownResult), the order is looked up by its client
// order ID instead of being sent again. The acknowledgement's status is
// checked: an order that ended CANCELED/EXPIRED is a definite outcome (any
// partial fill is still collected), and an unrecognised status is treated
// as unknown. When neither gives an answer, errUnresolved is returned with
// whatever broker order ID became known, so the order can be re-looked-up.
func (r *Runner) send(ctx context.Context, order Order, place func() (broker.OrderAck, error)) (Fill, error) {
	r.markOrderSent()
	ack, err := place()
	if err == nil {
		r.markAck()
	}
	switch {
	case errors.Is(err, broker.ErrUnknownResult):
		r.logf("%s: order %s: no answer from broker (%v); looking it up", r.dep.Name, order.ClientOrderID, err)
		execs, lookupErr := r.lookup(ctx, order)
		return r.fillResult(order, execs, lookupErr)
	case err != nil:
		return Fill{}, err // a definite rejection
	case !ackKnown(ack.Status):
		execs, lookupErr := r.lookup(ctx, order)
		if lookupErr == nil && filledSize(execs).GreaterThanOrEqual(order.Units) {
			return r.fillResult(order, execs, nil)
		}
		return Fill{BrokerOrderID: ack.OrderID},
			fmt.Errorf("%w: order %s answered with unrecognised status %q", errUnresolved, ack.OrderID, ack.Status)
	case ackTerminal(ack.Status):
		// The order ended without (fully) filling. Collect any partial
		// fill; with none, this is a definite rejection, not an unknown.
		execs, execErr := r.awaitFills(ctx, ack.OrderID, order.Units)
		if execErr != nil {
			return Fill{BrokerOrderID: ack.OrderID},
				fmt.Errorf("%w: order %s ended %s but its fills could not be read: %v", errUnresolved, ack.OrderID, ack.Status, execErr)
		}
		if len(execs) == 0 {
			return Fill{}, fmt.Errorf("order %s ended %s without a fill", ack.OrderID, ack.Status)
		}
		return r.fillResult(order, execs, nil)
	default:
		execs, execErr := r.awaitFills(ctx, ack.OrderID, order.Units)
		if execErr != nil {
			return Fill{BrokerOrderID: ack.OrderID},
				fmt.Errorf("%w: order %s was accepted (%s) but %v", errUnresolved, ack.OrderID, ack.Status, execErr)
		}
		if len(execs) == 0 {
			return Fill{BrokerOrderID: ack.OrderID},
				fmt.Errorf("%w: order %s was accepted (%s) but no fill was reported", errUnresolved, ack.OrderID, ack.Status)
		}
		return r.fillResult(order, execs, nil)
	}
}

// fillResult turns collected executions into a fill, classifying a short
// total as a partial fill and a lookup failure as unresolved.
func (r *Runner) fillResult(order Order, execs []broker.Execution, lookupErr error) (Fill, error) {
	if len(execs) == 0 {
		if lookupErr != nil {
			return Fill{}, fmt.Errorf("%w: %v", errUnresolved, lookupErr)
		}
		return Fill{}, errUnresolved
	}
	fill := fillOf(execs)
	r.markFilled(fill.At)
	if fill.Size.LessThan(order.Units) {
		return fill, fmt.Errorf("%w: filled %s of %s", errPartialFill, fill.Size.String(), order.Units.String())
	}
	return fill, nil
}

// cancelRemainder tries to withdraw the unfilled remainder of a partially
// filled order and then re-reads its fills, which may have completed while
// the cancel was on its way. remainderGone reports whether nothing more can
// fill: the cancel was accepted, or the fills now cover the whole order.
func (r *Runner) cancelRemainder(ctx context.Context, order Order, fill Fill) (total Fill, remainderGone bool) {
	if fill.BrokerOrderID == "" {
		return fill, false
	}
	cancelErr := r.broker.Cancel(ctx, fill.BrokerOrderID)
	execs, err := r.broker.Executions(ctx, fill.BrokerOrderID)
	if err == nil && filledSize(execs).GreaterThan(fill.Size) {
		fill = fillOf(execs)
	}
	if fill.Size.GreaterThanOrEqual(order.Units) {
		return fill, true
	}
	return fill, cancelErr == nil && err == nil
}

// openPartial books a partially filled entry. The filled part becomes a
// position of that size (protected as usual); if the remainder could not be
// withdrawn, the order stays partial, new entries halt, and reconciliation
// keeps tracking the remainder.
func (r *Runner) openPartial(ctx context.Context, order Order, fill Fill, side broker.Side, tick market.Tick, stopDistance float64, reason string, cause error) error {
	fill, remainderGone := r.cancelRemainder(ctx, order, fill)
	if fill.Size.GreaterThanOrEqual(order.Units) {
		if err := r.store.MarkOrderFilled(ctx, order, fill); err != nil {
			return fmt.Errorf("record fill: %w", err)
		}
		return r.enter(ctx, fill, side, tick, stopDistance, reason)
	}
	if remainderGone {
		if err := r.store.MarkOrderFilled(ctx, order, fill); err != nil {
			return fmt.Errorf("record fill: %w", err)
		}
		r.note("partial", fmt.Sprintf("filled %s of %s; the rest was cancelled", fill.Size.String(), order.Units.String()))
		return r.enter(ctx, fill, side, tick, stopDistance, reason)
	}
	if err := r.store.MarkOrderPartial(ctx, order, fill, cause.Error()); err != nil {
		r.logf("%s: record partial fill of %s: %v", r.dep.Name, order.ClientOrderID, err)
	}
	if err := r.enter(ctx, fill, side, tick, stopDistance, reason); err != nil {
		return err
	}
	msg := fmt.Sprintf("注文 %s は %s / %s だけ約定し、残りを取り消せませんでした", order.ClientOrderID, fill.Size.String(), order.Units.String())
	if r.halt != nil {
		r.halt(ctx, r.dep.Broker, msg)
	}
	r.notify("error", msg+"。新規発注を停止しました。ブローカーの画面で確認してください")
	return cause
}

// fillOf sums executions into one fill at the size-weighted average price.
func fillOf(execs []broker.Execution) Fill {
	fill := Fill{BrokerOrderID: execs[0].OrderID, BrokerPositionID: execs[0].PositionID, At: execs[len(execs)-1].ExecutedAt}
	notional := decimal.Zero
	for _, e := range execs {
		notional = notional.Add(e.Price.Mul(e.Size))
		fill.Size = fill.Size.Add(e.Size)
		fill.Fee = fill.Fee.Add(e.Fee)
	}
	fill.Price = notional.Div(fill.Size)
	return fill
}

func (r *Runner) pause(ctx context.Context) error {
	t := time.NewTimer(r.cfg.FillPollInterval)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// awaitFills polls the fills of an accepted order until the full size has
// filled or the attempts run out. A short total at the end is returned as
// is (the caller classifies it as a partial fill); an empty total with read
// errors is an error.
func (r *Runner) awaitFills(ctx context.Context, orderID string, units decimal.Decimal) ([]broker.Execution, error) {
	var lastErr error
	var execs []broker.Execution
	for attempt := 0; attempt < r.cfg.FillPollAttempts; attempt++ {
		if attempt > 0 {
			if err := r.pause(ctx); err != nil {
				return execs, err
			}
		}
		got, err := r.broker.Executions(ctx, orderID)
		if err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		execs = got
		if filledSize(execs).GreaterThanOrEqual(units) {
			return execs, nil
		}
	}
	if len(execs) == 0 && lastErr != nil {
		return nil, fmt.Errorf("its fills could not be read: %v", lastErr)
	}
	return execs, nil
}

// lookup finds the fills of an order whose result is unknown, polling until
// the full size has filled or the attempts run out.
func (r *Runner) lookup(ctx context.Context, order Order) ([]broker.Execution, error) {
	finder, ok := r.broker.(broker.OrderLookup)
	if !ok {
		return nil, errors.New("broker cannot look orders up")
	}
	var lastErr error
	var execs []broker.Execution
	known := false
	for attempt := 0; attempt < r.cfg.FillPollAttempts; attempt++ {
		if attempt > 0 {
			if err := r.pause(ctx); err != nil {
				return execs, err
			}
		}
		fills, found, err := finder.FindOrder(ctx, order.Symbol, order.ClientOrderID)
		if err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		known = known || found
		if len(fills) > 0 {
			execs = fills
			if filledSize(execs).GreaterThanOrEqual(order.Units) {
				return execs, nil
			}
		}
	}
	if len(execs) > 0 {
		return execs, nil // partial: the caller classifies it
	}
	switch {
	case lastErr != nil:
		return nil, fmt.Errorf("lookup failed: %v", lastErr)
	case known:
		return nil, errors.New("broker has the order but reports no fill")
	default:
		return nil, errors.New("broker has no trace of the order")
	}
}

// unresolved handles an order whose outcome is unknown: it is recorded, new
// entries on the broker are halted and a human is told. Nothing is re-sent.
func (r *Runner) unresolved(ctx context.Context, order Order, brokerOrderID string, cause error) error {
	msg := fmt.Sprintf("order %s (%s %s %s): %v — 新規発注を停止しました。ブローカーの画面で状態を確認してください",
		order.ClientOrderID, order.SettleType, order.Side, order.Symbol, cause)
	if err := r.store.MarkOrderUnknown(ctx, order.ClientOrderID, brokerOrderID, cause.Error()); err != nil {
		r.logf("%s: record unknown order: %v", r.dep.Name, err)
	}
	if r.halt != nil {
		r.halt(ctx, r.dep.Broker, "発注結果が不明: "+order.ClientOrderID)
	}
	r.notify("error", msg)
	return cause
}

// close exits the current position at market. It is never blocked by the
// guard or the enabled flag.
func (r *Runner) close(ctx context.Context, tag, reason string) error {
	pos := r.pos
	r.gateSection("close")
	r.gateSet("reason", reason)
	// The full position entity, not only the strategy's view of it, so
	// the close plan can be recomputed from the record (R3a).
	r.gateSet("position", positionCanonical(pos))

	// Close gate (DecideClose), staged: quote, market open,
	// protective-stop cancel, order row, each fetched only when the
	// decision reaches it.
	in := CloseInput{
		DeploymentName: r.dep.Name, Reason: reason,
		PendingExitBefore: r.pendingExit,
		PositionSide:      pos.Side, PositionUnits: pos.Units,
		ClientOrderID: r.clientOrderID(tag, "close"),
	}
	var order Order
	var decision CloseDecision
	for {
		decision = DecideClose(in)
		switch decision.Need {
		case needNone:
		case needQuote:
			tick, err := r.quote(ctx)
			if err == nil {
				r.gateSet("quote", quoteCanonical(tick))
			}
			in.Quote = &quoteFetch{Tick: tick, Err: err}
			continue
		case needCancelStop:
			stillOpen, err := r.cancelProtectiveStop(ctx)
			if err == nil {
				r.gateSet("position_still_open", stillOpen)
			}
			in.CancelStop = &cancelStopFetch{StillOpen: stillOpen, Err: err}
			continue
		case needCreateOrder:
			order = Order{
				ClientOrderID: in.ClientOrderID, DeploymentID: r.dep.ID,
				Broker: pos.Broker, AccountID: pos.AccountID,
				StrategyID: pos.StrategyID, StrategyVersionID: pos.StrategyVersionID,
				Symbol: pos.Symbol, Side: decision.Plan.Side, SettleType: "close", Units: pos.Units,
				BrokerPositionID: pos.BrokerPositionID,
			}
			created, err := r.store.CreateOrder(ctx, order)
			if err == nil {
				r.noteOrderIntent(order, created)
			}
			in.Create = &createOrderFetch{Created: created, Err: err}
			continue
		default:
			return fmt.Errorf("close gate: unexpected input request %s", decision.Need)
		}
		break
	}
	if err := r.runGateEffects(ctx, in.ClientOrderID, decision.Effects); err != nil {
		return err
	}
	if decision.Err != nil {
		return decision.Err
	}
	if !decision.Proceed {
		return nil
	}
	side, tick := decision.Plan.Side, decision.Plan.Tick

	fill, err := r.send(ctx, order, func() (broker.OrderAck, error) {
		return r.broker.PlaceClose(ctx, broker.CloseOrder{
			ClientOrderID: order.ClientOrderID, Symbol: pos.Symbol, PositionID: pos.BrokerPositionID,
			Side: side, Type: broker.OrderMarket, Size: pos.Units,
		})
	})
	if errors.Is(err, errPartialFill) {
		r.setIntent("order_placed", "partial_fill")
		return r.closePartial(ctx, pos, order, fill, tick, reason, err)
	}
	if errors.Is(err, errUnresolved) {
		// Do not keep retrying: if this close did execute, another close order
		// would act on a position that no longer exists.
		r.pendingExit = ""
		r.setIntent("order_placed", "outcome_unknown")
		return r.unresolved(ctx, order, fill.BrokerOrderID, err)
	}
	if err != nil {
		_ = r.store.MarkOrderRejected(ctx, order.ClientOrderID, err.Error())
		r.pendingExit = reason
		r.setIntent("rejected", "broker_rejected: "+err.Error())
		return fmt.Errorf("close position: %w", err)
	}
	r.setIntent("order_placed", "filled")
	if err := r.store.MarkOrderFilled(ctx, order, fill); err != nil {
		return fmt.Errorf("record fill: %w", err)
	}
	return r.settleClose(ctx, pos, fill, expectedFill(side, tick), reason)
}

// settleClose records a fully filled close against the position on record.
func (r *Runner) settleClose(ctx context.Context, pos *Position, fill Fill, expected decimal.Decimal, reason string) error {
	gross := fill.Price.Sub(pos.OpenPrice).Mul(pos.Units)
	if pos.Side == broker.SideSell {
		gross = gross.Neg()
	}
	net := gross.Sub(pos.Fees).Sub(fill.Fee)
	closing := Closing{Price: fill.Price, RealizedPnL: net, Fee: fill.Fee, At: fill.At,
		Expected: expected, Reason: reason}
	if err := r.store.ClosePosition(ctx, pos.ID, closing); err != nil {
		return fmt.Errorf("record close: %w", err)
	}
	r.pos, r.pendingExit = nil, ""
	r.notify("closed", fmt.Sprintf("%s %s closed @ %s (%s), P&L %s JPY",
		pos.Side, pos.Symbol, fill.Price.String(), reason, net.StringFixed(0)))
	return nil
}

// closePartial handles a close that only partly filled. The remainder is
// withdrawn if possible; either way the position stays on record at its
// full size (a partial close cannot be booked against it yet), the order
// stays partial, new entries halt, and reconciliation keeps tracking the
// remainder: if it fills, the close is settled from the total fill.
func (r *Runner) closePartial(ctx context.Context, pos *Position, order Order, fill Fill, tick market.Tick, reason string, cause error) error {
	fill, _ = r.cancelRemainder(ctx, order, fill)
	if fill.Size.GreaterThanOrEqual(order.Units) {
		if err := r.store.MarkOrderFilled(ctx, order, fill); err != nil {
			return fmt.Errorf("record fill: %w", err)
		}
		side := broker.SideSell
		if pos.Side == broker.SideSell {
			side = broker.SideBuy
		}
		return r.settleClose(ctx, pos, fill, expectedFill(side, tick), reason)
	}
	// Do not keep retrying the exit: part of it executed, and another close
	// order would act on a position whose remaining size is not yet known.
	r.pendingExit = ""
	if err := r.store.MarkOrderPartial(ctx, order, fill, cause.Error()); err != nil {
		r.logf("%s: record partial fill of %s: %v", r.dep.Name, order.ClientOrderID, err)
	}
	msg := fmt.Sprintf("決済注文 %s は %s / %s だけ約定しました", order.ClientOrderID, fill.Size.String(), order.Units.String())
	if r.halt != nil {
		r.halt(ctx, r.dep.Broker, msg)
	}
	r.notify("error", msg+"。新規発注を停止しました。ブローカーの画面で確認してください")
	return cause
}

// ForceClose exits the current position at market (kill switch). If it cannot
// be closed now, it stays pending and is retried on every poll and tick.
func (r *Runner) ForceClose(ctx context.Context, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Getting flat includes not leaving an entry waiting at the broker.
	if err := r.checkWorking(ctx, true); err != nil {
		return err
	}
	if r.pos == nil {
		return nil
	}
	r.pendingExit = reason
	return r.retryPendingExit(ctx)
}

// OnTick checks the protective stop against a new quote and closes the
// position when it is hit.
func (r *Runner) OnTick(ctx context.Context, tick market.Tick) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if tick.Key.Symbol != r.dep.Symbol {
		return nil
	}
	if r.working != nil {
		// Quotes drive the wait: a fill or the deadline is noticed within a second.
		return r.checkWorking(ctx, false)
	}
	if r.pos == nil || tick.Status != market.StatusOpen {
		return nil
	}
	if r.pendingExit != "" {
		return r.retryPendingExit(ctx)
	}
	hit := tick.Bid.LessThanOrEqual(r.pos.StopPrice)
	if r.pos.Side == broker.SideSell {
		hit = tick.Ask.GreaterThanOrEqual(r.pos.StopPrice)
	}
	if !hit {
		return nil
	}
	if r.pos.StopOrderID != "" {
		// The broker holds the stop and executes it itself; sending our own
		// close would race with it. Just learn the outcome (at most every 5 s).
		if r.now().Sub(r.lastReconcile) < 5*time.Second {
			return nil
		}
		return r.reconcile(ctx)
	}
	// One order ID per position and minute: a burst of ticks cannot double-close.
	tag := fmt.Sprintf("stop-%s-%d", r.pos.ID[:8], r.now().Unix()/60)
	if err := r.close(ctx, tag, "stop"); err != nil {
		r.notify("error", err.Error())
		return err
	}
	return nil
}

// roundToTick rounds a price to the instrument's tick size (a stop price off
// the tick grid is rejected by real brokers). The tick size is read once.
func (r *Runner) roundToTick(ctx context.Context, price decimal.Decimal) decimal.Decimal {
	if !r.tickLoaded {
		r.tickLoaded = true
		instruments, err := r.broker.Instruments(ctx)
		if err != nil {
			r.tickLoaded = false
			r.logf("%s: instruments: %v", r.dep.Name, err)
		}
		for _, in := range instruments {
			if in.Key.Symbol == r.dep.Symbol {
				r.tickSize = in.TickSize
			}
		}
	}
	if !r.tickSize.IsPositive() {
		return price
	}
	return price.DivRound(r.tickSize, 0).Mul(r.tickSize)
}

func (r *Runner) notify(kind, msg string) {
	r.note(kind, msg)
	r.logf("%s: %s: %s", r.dep.Name, kind, msg)
	r.notifier.Notify(Event{Kind: kind, Deployment: r.dep, Message: msg, At: r.now()})
}
