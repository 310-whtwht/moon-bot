package trader

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
)

// Manager runs one Runner per deployment and feeds them bars and quotes.
type Manager struct {
	Store    Store
	Brokers  map[string]broker.Broker // by deployment broker name (e.g. "paper")
	Guard    Guard
	Notifier Notifier
	Config   Config
	Now      func() time.Time
	Logf     func(format string, args ...any)

	// Kills, when set, makes the manager close positions for kill switches
	// activated with close_positions, and report switch changes.
	Kills KillStore
	// Ops, when set, receives heartbeats and provides the daily summary.
	Ops OpsStore
	// Instance identifies this bot in heartbeats.
	Instance     string
	PollInterval time.Duration
	// BarBoundaryOffset, when set, adds a poll at each bar boundary plus
	// this offset, on top of the PollInterval safety poll. Nil means the
	// default of 2s; a negative value disables boundary polling.
	BarBoundaryOffset *time.Duration

	mu          sync.Mutex
	runners     map[string]*Runner
	startedAt   time.Time
	activeKills map[string]bool
	killSeen    map[string]time.Time // last updated_at seen per scope
	killsRead   bool                 // the switches have been read at least once
	summaryDay  time.Time
}

// OpsStore is the operational bookkeeping around trading.
type OpsStore interface {
	Heartbeat(ctx context.Context, instance string, startedAt, now time.Time, pollInterval time.Duration, runners int) error
	// ClosedSummary returns the number of positions closed in [from, to) and their net P&L.
	ClosedSummary(ctx context.Context, from, to time.Time) (closed int, pnlJPY float64, err error)
}

func (m *Manager) defaults() {
	if m.Guard == nil {
		m.Guard = AllowAll{}
	}
	if m.Notifier == nil {
		m.Notifier = NoNotify{}
	}
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.Logf == nil {
		m.Logf = log.Printf
	}
	if m.runners == nil {
		m.runners = map[string]*Runner{}
	}
	if m.activeKills == nil {
		m.activeKills = map[string]bool{}
		m.killSeen = map[string]time.Time{}
	}
	if m.startedAt.IsZero() {
		m.startedAt = m.Now()
	}
	if m.BarBoundaryOffset == nil {
		offset := 2 * time.Second
		m.BarBoundaryOffset = &offset
	}
	m.Config = m.Config.withDefaults()
}

// sync reconciles runners with the deployments table. A disabled deployment
// keeps its runner while it still holds a position, so the position is still
// stopped out or exited; it just cannot open new ones.
func (m *Manager) sync(ctx context.Context) ([]*Runner, error) {
	deployments, err := m.Store.Deployments(ctx)
	if err != nil {
		return nil, fmt.Errorf("load deployments: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaults()

	seen := map[string]bool{}
	for _, d := range deployments {
		seen[d.ID] = true
		if !ProbeConfigOK(d) {
			// A probe outside its pre-registered conditions (Paper,
			// USD/JPY 5m, 100 units, market entry) must not enter: it
			// would not measure the strategy's execution. Entries are
			// forced off; an open position's exit is still managed.
			if d.Enabled {
				m.Logf("%s: execution probe outside pre-registered conditions, entries forced off", d.Name)
			}
			d.Enabled = false
		}
		if r, ok := m.runners[d.ID]; ok {
			r.SetDeployment(d)
			continue
		}
		br, ok := m.Brokers[d.Broker]
		if !ok {
			m.Logf("%s: broker %q is not available, deployment ignored", d.Name, d.Broker)
			continue
		}
		if !d.Enabled {
			// Only worth a runner if a position is still open from before.
			pos, err := m.Store.OpenPosition(ctx, d.ID)
			if err != nil {
				return nil, err
			}
			if pos == nil {
				continue
			}
		}
		m.runners[d.ID] = &Runner{
			dep: d, broker: br, store: m.Store, guard: m.Guard, notifier: m.Notifier,
			cfg: m.Config, now: m.Now, logf: m.Logf, halt: m.haltBroker,
		}
		m.Logf("%s: runner started (%s %s %s, %s units, enabled=%v)",
			d.Name, d.Broker, d.Symbol, d.Timeframe, d.Units.String(), d.Enabled)
	}

	var active []*Runner
	for id, r := range m.runners {
		r.mu.Lock()
		drop := !seen[id] || (!r.dep.Enabled && r.loaded && r.pos == nil && r.working == nil)
		if drop {
			// A deleted deployment must not leave an entry waiting at the broker.
			if err := r.checkWorking(ctx, true); err != nil {
				m.Logf("%s: withdraw waiting entry: %v", r.dep.Name, err)
			}
		}
		r.mu.Unlock()
		if drop {
			delete(m.runners, id)
			m.Logf("runner %s stopped", id)
			continue
		}
		active = append(active, r)
	}
	sort.Slice(active, func(i, j int) bool { return active[i].dep.ID < active[j].dep.ID })
	return active, nil
}

// KillSetter can activate a kill switch (implemented by the MySQL store).
type KillSetter interface {
	SetKillSwitch(ctx context.Context, k KillSwitch) error
}

// haltBroker turns the broker's kill switch on. It is what a runner calls
// when it can no longer trust its picture of an order.
func (m *Manager) haltBroker(ctx context.Context, brokerName, reason string) {
	setter, ok := m.Kills.(KillSetter)
	if !ok {
		m.Logf("trader: cannot halt %s (no kill switch store): %s", brokerName, reason)
		return
	}
	err := setter.SetKillSwitch(ctx, KillSwitch{Scope: brokerName, Active: true, Reason: reason, UpdatedBy: "bot"})
	if err != nil {
		m.Logf("trader: halt %s failed: %v", brokerName, err)
	}
}

// PollOnce syncs deployments and lets every runner process newly closed bars.
// One failing runner does not stop the others.
func (m *Manager) PollOnce(ctx context.Context) error {
	runners, err := m.sync(ctx)
	if err != nil {
		return err
	}
	for _, r := range runners {
		if err := r.Poll(ctx); err != nil {
			m.Logf("%s: poll failed: %v", r.dep.Name, err)
		}
	}
	m.checkStopsFromREST(ctx, runners)
	m.applyKillSwitches(ctx, runners)
	m.housekeeping(ctx, len(runners))
	return nil
}

// announceStart tells the operator that the bot is up and what it picked up.
// It doubles as proof that notifications reach them, and makes an unexpected
// restart visible.
func (m *Manager) announceStart() {
	m.mu.Lock()
	enabled, holding := 0, 0
	for _, r := range m.runners {
		if r.dep.Enabled {
			enabled++
		}
		if r.HasPosition() {
			holding++
		}
	}
	m.mu.Unlock()
	m.Notifier.Notify(Event{
		Kind:    "started",
		Message: fmt.Sprintf("bot を起動しました（稼働中の割り当て %d 件、保有中の建玉 %d 件）", enabled, holding),
		At:      m.Now(),
	})
}

// applyKillSwitches reports switch changes and, for switches activated with
// close_positions, closes the positions they cover. (New entries are blocked
// separately, by the Guard, right before each order.)
func (m *Manager) applyKillSwitches(ctx context.Context, runners []*Runner) {
	if m.Kills == nil {
		return
	}
	switches, err := m.Kills.KillSwitches(ctx)
	if err != nil {
		m.Logf("trader: kill switches: %v", err)
		return
	}

	m.mu.Lock()
	for _, k := range switches {
		// What is there at start-up is the baseline; a row that appears later is news.
		seen, known := m.killSeen[k.Scope]
		known = known || m.killsRead
		m.killSeen[k.Scope] = k.UpdatedAt

		msg := ""
		switch {
		case k.Active != m.activeKills[k.Scope]:
			m.activeKills[k.Scope] = k.Active
			state := "解除"
			if k.Active {
				state = "発動"
				if k.ClosePositions {
					state += "（全決済）"
				}
			}
			msg = fmt.Sprintf("Kill Switch %s: %s", k.Scope, state)
		case known && !k.Active && k.UpdatedAt.After(seen):
			// Written while staying off: typically turned on and off again between
			// two polls. The bot never saw it active, so nothing was blocked, but
			// the operator should still hear back.
			msg = fmt.Sprintf("Kill Switch %s: 操作がありました。現在は解除されています（bot が発動を確認する前に解除されたため、売買への影響はありません）", k.Scope)
		}
		if msg == "" {
			continue
		}
		if k.Reason != "" {
			msg += " — " + k.Reason
		}
		m.Logf("%s", msg)
		m.Notifier.Notify(Event{Kind: "kill_switch", Message: msg, At: m.Now()})
	}
	m.killsRead = true
	m.mu.Unlock()

	for _, r := range runners {
		for _, k := range switches {
			if k.covers(r.dep.Broker) && k.ClosePositions && r.Busy() {
				if err := r.ForceClose(ctx, "kill switch"); err != nil {
					m.Logf("%s: kill switch close failed: %v", r.dep.Name, err)
				}
				break
			}
		}
	}
}

// housekeeping writes the heartbeat and sends the daily summary once the
// trading day (06:00 JST) rolls over.
func (m *Manager) housekeeping(ctx context.Context, runners int) {
	if m.Ops == nil {
		return
	}
	now := m.Now()
	if err := m.Ops.Heartbeat(ctx, m.Instance, m.startedAt, now, m.PollInterval, runners); err != nil {
		m.Logf("trader: heartbeat: %v", err)
	}

	today := risk.TradingDayStart(now)
	m.mu.Lock()
	previous := m.summaryDay
	m.summaryDay = today
	m.mu.Unlock()
	if previous.IsZero() || !today.After(previous) {
		return
	}
	closed, pnl, err := m.Ops.ClosedSummary(ctx, previous, today)
	if err != nil {
		m.Logf("trader: daily summary: %v", err)
		return
	}
	msg := fmt.Sprintf("日次サマリ（%s 〜）: 決済 %d 件、損益 %+.0f 円",
		previous.In(time.FixedZone("JST", 9*60*60)).Format("1/2 15:04"), closed, pnl)
	m.Logf("%s", msg)
	m.Notifier.Notify(Event{Kind: "daily_summary", Message: msg, At: now})
}

// checkStopsFromREST is the safety net for the quote stream: every poll it
// fetches current quotes over REST and runs the stop-loss check, so a silent
// WebSocket outage cannot leave a position unprotected for long.
func (m *Manager) checkStopsFromREST(ctx context.Context, runners []*Runner) {
	checked := map[string]bool{}
	for _, r := range runners {
		if !r.Busy() || checked[r.dep.Broker] {
			continue
		}
		checked[r.dep.Broker] = true
		ticks, err := r.broker.Ticks(ctx)
		if err != nil {
			m.Logf("trader: quotes for stop check: %v", err)
			continue
		}
		for _, tick := range ticks {
			m.OnTick(ctx, tick)
		}
	}
}

// OnTick forwards a quote to every runner (stop-loss checks).
func (m *Manager) OnTick(ctx context.Context, tick market.Tick) {
	m.mu.Lock()
	runners := make([]*Runner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	m.mu.Unlock()

	for _, r := range runners {
		if err := r.OnTick(ctx, tick); err != nil {
			m.Logf("%s: stop check failed: %v", r.dep.Name, err)
		}
	}
}

// OnExecution reacts to a fill reported by a broker's execution stream: the
// runners trading that symbol on that broker reconcile at once, so a stop
// order executed at the broker is settled within moments rather than at the
// next periodic check. The bot's own fills arrive here too; reconciling after
// them is harmless.
func (m *Manager) OnExecution(ctx context.Context, brokerName string, e broker.Execution) {
	m.mu.Lock()
	var affected []*Runner
	for _, r := range m.runners {
		if r.dep.Broker == brokerName && r.dep.Symbol == e.Symbol {
			affected = append(affected, r)
		}
	}
	m.mu.Unlock()

	for _, r := range affected {
		if err := r.Reconcile(ctx); err != nil {
			m.Logf("%s: reconcile after execution: %v", r.dep.Name, err)
		}
	}
}

// WatchExecutions forwards a broker's execution stream to OnExecution until
// the stream ends or ctx is cancelled.
func (m *Manager) WatchExecutions(ctx context.Context, brokerName string, events <-chan broker.Execution) {
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-events:
			if !ok {
				m.Logf("trader: %s execution stream ended; relying on periodic reconciliation", brokerName)
				return
			}
			m.OnExecution(ctx, brokerName, e)
		}
	}
}

// boundaryRetryInterval / boundaryMaxRetries bound the short retries after a
// boundary poll that did not see the just-closed bar yet (the broker may
// publish it a few seconds late). Retrying here, rather than waiting for the
// next safety poll, keeps the worst case near the boundary instead of up to
// PollInterval after it.
const (
	boundaryRetryInterval = 2 * time.Second
	boundaryMaxRetries    = 4
)

// nextBoundaryFire returns the next bar boundary (aligned to the Unix epoch,
// as bar open times are) and when to poll for it: boundary + offset.
func nextBoundaryFire(now time.Time, barLen, offset time.Duration) (fire, boundary time.Time) {
	elapsed := now.Add(-offset).UnixNano()
	step := barLen.Nanoseconds()
	boundary = time.Unix(0, (elapsed/step+1)*step).UTC()
	return boundary.Add(offset), boundary
}

// boundaryPlan picks the next boundary poll from the runners' timeframes:
// the smallest bar length wins, so every deployment is polled at its own
// boundary. Daily bars are excluded; their boundary is not epoch-aligned
// for every broker, and the safety poll covers them.
func (m *Manager) boundaryPlan(now time.Time) (fire, boundary time.Time, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaults()
	if *m.BarBoundaryOffset < 0 {
		return time.Time{}, time.Time{}, false
	}
	var minLen time.Duration
	for _, r := range m.runners {
		r.mu.Lock()
		barLen, err := r.dep.Timeframe.Duration()
		r.mu.Unlock()
		if err != nil || barLen >= 24*time.Hour {
			continue
		}
		if minLen == 0 || barLen < minLen {
			minLen = barLen
		}
	}
	if minLen == 0 {
		return time.Time{}, time.Time{}, false
	}
	fire, boundary = nextBoundaryFire(now, minLen, *m.BarBoundaryOffset)
	return fire, boundary, true
}

// boundarySatisfied reports whether every runner whose bar closes at
// boundary has already processed that bar. If not, the broker has not
// published it yet (or the market is closed) and a short retry is due.
func (m *Manager) boundarySatisfied(boundary time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runners {
		r.mu.Lock()
		barLen, err := r.dep.Timeframe.Duration()
		lastBar := r.lastBar
		r.mu.Unlock()
		if err != nil || barLen >= 24*time.Hour {
			continue
		}
		if boundary.Unix()%int64(barLen/time.Second) != 0 {
			continue // this runner's bar does not close at boundary
		}
		if lastBar.Before(boundary.Add(-barLen)) {
			return false
		}
	}
	return true
}

// Run polls on an interval and watches quotes until ctx is cancelled.
// Stop-losses are enforced from quotes, so pass the broker's tick stream for
// every symbol that can hold a position.
//
// Two poll triggers run side by side: the interval ticker is the safety net
// (heartbeat, kill switches, REST stop checks, deployments appearing), and
// a boundary timer polls at each bar boundary plus BarBoundaryOffset so a
// signal is acted on seconds after its bar closes instead of up to one
// interval later. PollOnce itself is unchanged and stays sequential, so
// aligning the trigger does not raise API concurrency.
func (m *Manager) Run(ctx context.Context, interval time.Duration, quotes <-chan market.Tick) error {
	m.mu.Lock()
	m.defaults()
	m.mu.Unlock()

	if err := m.PollOnce(ctx); err != nil {
		m.Logf("trader: %v", err)
	}
	m.announceStart()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	boundaryTimer := time.NewTimer(time.Hour)
	if !boundaryTimer.Stop() {
		<-boundaryTimer.C
	}
	defer boundaryTimer.Stop()
	var pendingBoundary time.Time
	retries := 0
	resetBoundary := func(d time.Duration) {
		if !boundaryTimer.Stop() {
			select {
			case <-boundaryTimer.C:
			default:
			}
		}
		boundaryTimer.Reset(d)
	}
	scheduleBoundary := func() {
		fire, boundary, ok := m.boundaryPlan(m.Now())
		if !ok {
			return
		}
		pendingBoundary, retries = boundary, 0
		resetBoundary(time.Until(fire))
	}
	scheduleBoundary()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := m.PollOnce(ctx); err != nil {
				m.Logf("trader: %v", err)
			}
			scheduleBoundary()
		case <-boundaryTimer.C:
			if err := m.PollOnce(ctx); err != nil {
				m.Logf("trader: %v", err)
			}
			if retries < boundaryMaxRetries && !m.boundarySatisfied(pendingBoundary) {
				retries++
				resetBoundary(boundaryRetryInterval)
			} else {
				scheduleBoundary()
			}
		case tick, ok := <-quotes:
			if !ok {
				quotes = nil // stream ended; keep polling
				m.Logf("trader: quote stream ended; stop-loss checks are no longer running")
				continue
			}
			m.OnTick(ctx, tick)
		}
	}
}
