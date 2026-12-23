package trader

// Replay recording (R0): append-only snapshots of everything a decision was
// made from, so a later replay can re-run the same inputs and check that the
// same decision comes out. Recording only: nothing here influences trading,
// and a recording failure is counted and logged, never fatal.
//
// The unit of reproduction is a strategy session (one strategy instance,
// from warm-up to replacement), not a single bar: indicators carry state.
// strategy_sessions holds the session start conditions including the warm-up
// bars themselves; decision_log holds one row per judged bar with the bar,
// the position view, the data(name) answers the script actually read, the
// signal, and — for signals that were acted on — the gate inputs and the
// intent classification. Rows are only ever inserted; a re-judged bar is a
// new row, so re-judging itself leaves evidence.
//
// Hashes are SHA-256 over canonical JSON (keys sorted, no HTML escaping).
// Prices and quantities enter as decimal strings, float64 values as their
// bit pattern in hex, times as UTC RFC3339Nano, so a hash never depends on
// float formatting. The code revision is recorded beside the hashes, not
// inside them, so a code change and an input revision stay distinguishable.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/shopspring/decimal"
)

// StrategySession is one strategy instance's start conditions.
type StrategySession struct {
	ID                string
	DeploymentID      string
	StartedAt         time.Time
	Reason            string // "start" or "version_switch"
	StrategyVersionID string
	StrategyType      string
	// ParamsJSON is the canonical form of the resolved parameters the
	// instance was created with (defaults applied).
	ParamsJSON string
	// Script is the script body for script strategies (empty for built-in
	// types). The body is copied, not just referenced, so a later edit of
	// the version row cannot change what a past session ran.
	Script       string
	ScriptSHA256 string
	// WarmupFirstBar / WarmupLastBar bound the warm-up bars; nil when there
	// were none. WarmupJSON holds every warm-up bar and the data answers
	// read while priming on it.
	WarmupFirstBar *time.Time
	WarmupLastBar  *time.Time
	WarmupBars     int
	WarmupJSON     string
	WarmupHash     string
	// CodeRevision is the git revision of the running code, or "unknown"
	// when it was not stamped in. Never guessed.
	CodeRevision string
	// ConfigJSON is the canonical deployment + trader + strategy
	// configuration at session start; ConfigHash is its hash.
	ConfigJSON string
	ConfigHash string
}

// DecisionRecord is one judged bar: its inputs, its signal, and what the
// gate made of the signal.
type DecisionRecord struct {
	DeploymentID string
	// SessionID is the session that judged the bar. It is recorded even
	// when the session row itself failed to record, so the gap is visible
	// as decisions pointing at a missing session.
	SessionID string
	BarTime   time.Time
	DecidedAt time.Time
	Action    string
	// IntentClass is what became of the signal: hold, skipped, rejected,
	// order_placed, strategy_error or error. IntentReason is a stable
	// reason code (free text only where the code carries an error message).
	IntentClass   string
	IntentReason  string
	ClientOrderID string // the last order this decision created, if any
	// InputJSON: the bar, the position view and the data answers read.
	// GateJSON: gate inputs, only for non-HOLD signals (empty for HOLD).
	// ResultJSON: action, stopLoss, reason, detail.
	InputJSON  string
	GateJSON   string
	ResultJSON string
	InputHash  string
	ConfigHash string
	ResultHash string
	RecordedAt time.Time
}

// ReplayRecorder is optionally implemented by a Store to keep replay
// records. Trading never depends on it: a failure is counted and logged.
type ReplayRecorder interface {
	RecordSession(ctx context.Context, s StrategySession) error
	RecordDecision(ctx context.Context, d DecisionRecord) error
}

// DataAnswer is one data(name) answer as the script received it.
type DataAnswer struct {
	Name  string
	AsOf  time.Time // the bar open time the answer was as of
	Found bool
	Value float64
	// AvailableAt is when the value became public, when the data source
	// can say (strategy.DataPoint). HasAvailableAt is false otherwise.
	AvailableAt    time.Time
	HasAvailableAt bool
}

func (a DataAnswer) canonical() map[string]any {
	m := map[string]any{
		"name":  a.Name,
		"as_of": canonTime(a.AsOf),
		"found": a.Found,
	}
	if a.Found {
		m["value"] = canonFloat(a.Value)
	} else {
		m["value"] = nil
	}
	if a.HasAvailableAt {
		m["available_at"] = canonTime(a.AvailableAt)
	} else {
		m["available_at"] = nil
	}
	return m
}

// recordingData wraps strategy.Data and remembers every answer given during
// one bar, so the decision record holds exactly what the script read. The
// same name read twice in one bar gets the same answer: the first answer is
// kept and replayed, which is also what makes the recorded answers
// sufficient to reproduce the bar.
type recordingData struct {
	inner strategy.Data

	mu      sync.Mutex
	answers map[string]DataAnswer
}

func newRecordingData(inner strategy.Data) *recordingData {
	return &recordingData{inner: inner, answers: map[string]DataAnswer{}}
}

// reset forgets the previous bar's answers. Call before every OnBar,
// warm-up bars included.
func (d *recordingData) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answers = map[string]DataAnswer{}
}

// snapshot returns the answers given since reset, sorted by name.
func (d *recordingData) snapshot() []DataAnswer {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DataAnswer, 0, len(d.answers))
	for _, a := range d.answers {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (d *recordingData) At(name string, t time.Time) (float64, bool) {
	d.mu.Lock()
	if a, ok := d.answers[name]; ok {
		d.mu.Unlock()
		return a.Value, a.Found
	}
	d.mu.Unlock()

	a := DataAnswer{Name: name, AsOf: t}
	if d.inner != nil {
		if p, ok := d.inner.(strategy.DataPoint); ok {
			v, at, found := p.AtPoint(name, t)
			a.Value, a.Found = v, found
			if found {
				a.AvailableAt, a.HasAvailableAt = at, true
			}
		} else {
			a.Value, a.Found = d.inner.At(name, t)
		}
	}

	d.mu.Lock()
	if prev, ok := d.answers[name]; ok {
		// Another goroutine answered first; keep one answer per name.
		d.mu.Unlock()
		return prev.Value, prev.Found
	}
	d.answers[name] = a
	d.mu.Unlock()
	return a.Value, a.Found
}

// --- canonical form and hashes ----------------------------------------------

func canonFloat(v float64) map[string]any {
	return map[string]any{"$f64": fmt.Sprintf("%016x", math.Float64bits(v))}
}

func canonTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func canonDecimal(d decimal.Decimal) string { return d.String() }

// canonicalJSON marshals v with sorted map keys and no HTML escaping.
// Floats must already be encoded with canonFloat by the caller.
func canonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func hashCanonical(v any) (string, []byte, error) {
	raw, err := canonicalJSON(v)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

func paramsCanonical(p strategy.Params) map[string]any {
	out := make(map[string]any, len(p))
	for name, v := range p {
		out[name] = canonFloat(v)
	}
	return out
}

func barCanonical(bar market.Bar, answers []DataAnswer) map[string]any {
	data := make([]any, 0, len(answers))
	for _, a := range answers {
		data = append(data, a.canonical())
	}
	return map[string]any{
		"symbol":     bar.Key.Symbol,
		"timeframe":  string(bar.Timeframe),
		"price_type": string(bar.PriceType),
		"time":       canonTime(bar.OpenTime),
		"open":       canonDecimal(bar.Open),
		"high":       canonDecimal(bar.High),
		"low":        canonDecimal(bar.Low),
		"close":      canonDecimal(bar.Close),
		"data":       data,
	}
}

func positionViewCanonical(pos *strategy.Position) any {
	if pos == nil {
		return nil
	}
	return map[string]any{
		"side":        string(pos.Side),
		"entry_price": canonFloat(pos.EntryPrice),
		"entry_time":  canonTime(pos.EntryTime),
	}
}

func limitsCanonical(l risk.Limits) map[string]any {
	return map[string]any{
		"max_units_per_position": canonFloat(l.MaxUnitsPerPosition),
		"max_open_positions":     l.MaxOpenPositions,
		"max_daily_loss_jpy":     canonFloat(l.MaxDailyLossJPY),
		"max_weekly_loss_jpy":    canonFloat(l.MaxWeeklyLossJPY),
	}
}

func deploymentCanonical(d Deployment) map[string]any {
	return map[string]any{
		"id":             d.ID,
		"name":           d.Name,
		"strategy_id":    d.StrategyID,
		"broker":         d.Broker,
		"account_id":     d.AccountID,
		"symbol":         d.Symbol,
		"timeframe":      string(d.Timeframe),
		"units":          canonDecimal(d.Units),
		"enabled":        d.Enabled,
		"entry_order":    d.EntryOrder,
		"limit_wait_ns":  int64(d.LimitWait),
		"limit_fallback": d.LimitFallback,
		"max_spread":     canonDecimal(d.MaxSpread),
	}
}

// configCanonical is everything besides the bar inputs that can change a
// decision: deployment settings, trader settings and risk limits, and the
// strategy definition. The code revision is deliberately excluded (it is
// recorded beside the hash).
func (r *Runner) configCanonical(version Version, resolved strategy.Params) map[string]any {
	scriptHash := sha256.Sum256([]byte(version.Script))
	return map[string]any{
		"deployment": deploymentCanonical(r.dep),
		"trader": map[string]any{
			"account_limits":        limitsCanonical(r.cfg.AccountLimits),
			"global_limits":         limitsCanonical(r.cfg.GlobalLimits),
			"margin_buffer":         canonFloat(r.cfg.MarginBuffer),
			"leverage":              canonFloat(r.cfg.Leverage),
			"warmup_bars":           r.cfg.WarmupBars,
			"max_signal_age_ns":     int64(r.cfg.MaxSignalAge),
			"fill_poll_interval_ns": int64(r.cfg.FillPollInterval),
			"fill_poll_attempts":    r.cfg.FillPollAttempts,
			"reconcile_interval_ns": int64(r.cfg.ReconcileInterval),
			"live_min_paper_trades": r.cfg.LiveMinPaperTrades,
			"hard_max_live_units":   HardMaxLiveUnits,
		},
		"strategy": map[string]any{
			"version_id":    version.ID,
			"type":          version.Type,
			"params":        paramsCanonical(resolved),
			"script_sha256": hex.EncodeToString(scriptHash[:]),
		},
	}
}

// --- runner side --------------------------------------------------------------

// dataRecorder returns the runner's recording wrapper around cfg.Data,
// creating it on first use. The same wrapper serves every session of this
// runner; answers are reset per bar.
func (r *Runner) dataRecorder() *recordingData {
	if r.dataRec == nil {
		r.dataRec = newRecordingData(r.cfg.Data)
	}
	return r.dataRec
}

func (r *Runner) replayRecorder() (ReplayRecorder, bool) {
	rec, ok := r.store.(ReplayRecorder)
	return rec, ok
}

// recordReplayFailure counts a recording failure and logs it with the
// running total, so a silently broken record path is visible in the log
// and countable for SLO purposes. Trading continues regardless.
func (r *Runner) recordReplayFailure(what string, err error) {
	r.replayFailures++
	r.logf("%s: replay record %s failed (%d total): %v", r.dep.Name, what, r.replayFailures, err)
}

// recordSession stores a new session's start conditions and remembers its
// ID for the decisions that follow. Called from ensureStrategy after
// warm-up; warmup holds one canonical entry per warm-up bar.
func (r *Runner) recordSession(ctx context.Context, reason string, version Version, resolved strategy.Params, bars []market.Bar, warmup []any) {
	r.sessionID = uuid.NewString()
	rec, ok := r.replayRecorder()
	if !ok {
		return
	}
	scriptHash := sha256.Sum256([]byte(version.Script))
	_, paramsJSON, err := hashCanonical(paramsCanonical(resolved))
	if err != nil {
		r.recordReplayFailure("session params", err)
		return
	}
	warmupHash, warmupJSON, err := hashCanonical(warmup)
	if err != nil {
		r.recordReplayFailure("session warmup", err)
		return
	}
	configHash, configJSON, err := hashCanonical(r.configCanonical(version, resolved))
	if err != nil {
		r.recordReplayFailure("session config", err)
		return
	}
	codeRevision := r.cfg.CodeRevision
	if codeRevision == "" {
		codeRevision = "unknown"
	}
	s := StrategySession{
		ID:                r.sessionID,
		DeploymentID:      r.dep.ID,
		StartedAt:         r.now(),
		Reason:            reason,
		StrategyVersionID: version.ID,
		StrategyType:      version.Type,
		ParamsJSON:        string(paramsJSON),
		Script:            version.Script,
		ScriptSHA256:      hex.EncodeToString(scriptHash[:]),
		WarmupBars:        len(bars),
		WarmupJSON:        string(warmupJSON),
		WarmupHash:        warmupHash,
		CodeRevision:      codeRevision,
		ConfigJSON:        string(configJSON),
		ConfigHash:        configHash,
	}
	if len(bars) > 0 {
		first, last := bars[0].OpenTime, bars[len(bars)-1].OpenTime
		s.WarmupFirstBar, s.WarmupLastBar = &first, &last
	}
	if err := rec.RecordSession(ctx, s); err != nil {
		r.recordReplayFailure("session", err)
	}
}

// pendingDecision accumulates one bar's record while the gate runs.
type pendingDecision struct {
	rec     DecisionRecord
	input   map[string]any
	result  map[string]any
	gate    map[string]any // nil for HOLD
	section string         // gate sub-map being filled: "", "close", "open", "open_fallback"
	orders  []any
}

// beginDecision starts the record for a judged bar. detail is the
// strategy's Explain output for the bar ("" when it has none).
func (r *Runner) beginDecision(bar market.Bar, view *strategy.Position, sig strategy.Signal, detail string, batchIndex, batchCount int) *pendingDecision {
	p := &pendingDecision{
		rec: DecisionRecord{
			DeploymentID: r.dep.ID,
			SessionID:    r.sessionID,
			BarTime:      bar.OpenTime,
			DecidedAt:    r.now(),
			Action:       string(sig.Action),
		},
		input: map[string]any{
			"bar":      barCanonical(bar, r.dataRecorder().snapshot()),
			"position": positionViewCanonical(view),
		},
		result: map[string]any{
			"action":    string(sig.Action),
			"stop_loss": canonFloat(sig.StopLoss),
			"reason":    sig.Reason,
			"detail":    detail,
		},
	}
	if sig.Action != strategy.Hold {
		// Gate inputs are only needed when there is a signal to gate.
		p.gate = map[string]any{
			"now":               canonTime(r.now()),
			"batch_index":       batchIndex,
			"batch_count":       batchCount,
			"deployment":        deploymentCanonical(r.dep),
			"working_entry":     r.working != nil,
			"max_signal_age_ns": int64(r.cfg.MaxSignalAge),
			// R3a: the deferred-exit state around this decision. The
			// after value is stamped in finishDecision.
			"pending_exit_before": r.pendingExit,
		}
	}
	return p
}

// gateSet records one gate input on the decision being acted on. Outside a
// bar decision (tick-driven closes, retries) it does nothing.
func (r *Runner) gateSet(key string, value any) {
	p := r.pending
	if p == nil || p.gate == nil {
		return
	}
	if p.section == "" {
		p.gate[key] = value
		return
	}
	sub, ok := p.gate[p.section].(map[string]any)
	if !ok {
		sub = map[string]any{}
		p.gate[p.section] = sub
	}
	sub[key] = value
}

// gateSection selects the gate sub-map subsequent gateSet calls fill, so a
// reversal's close and open inputs do not overwrite each other.
func (r *Runner) gateSection(name string) {
	if r.pending != nil {
		r.pending.section = name
	}
}

var intentRank = map[string]int{
	"hold": 1, "skipped": 2, "rejected": 2, "error": 2, "strategy_error": 2,
	"order_placed": 3,
}

// setIntent classifies what became of the signal. An order actually placed
// outranks an earlier refusal in the same decision (a reversal closes
// first, then may be refused entry); otherwise the first classification
// stands, matching the order the gate checks run in.
func (r *Runner) setIntent(class, reason string) {
	p := r.pending
	if p == nil {
		return
	}
	if intentRank[class] > intentRank[p.rec.IntentClass] {
		p.rec.IntentClass = class
		p.rec.IntentReason = reason
	}
}

// noteOrderIntent records an order this decision created (or found already
// created) in the gate snapshot.
func (r *Runner) noteOrderIntent(order Order, created bool) {
	p := r.pending
	if p == nil || p.gate == nil {
		return
	}
	p.orders = append(p.orders, map[string]any{
		"client_order_id": order.ClientOrderID,
		"settle_type":     order.SettleType,
		"side":            string(order.Side),
		"units":           canonDecimal(order.Units),
		"created":         created,
	})
	p.gate["orders"] = p.orders
	if created {
		p.rec.ClientOrderID = order.ClientOrderID
	}
}

// finishDecision hashes and stores the bar's record. It runs after the gate
// has settled, so a process death mid-act loses this row; the orders table
// still holds what was sent, and the missing row is itself detectable as a
// gap against bar_decisions.
func (r *Runner) finishDecision(ctx context.Context, p *pendingDecision) {
	if r.pending == p {
		r.pending = nil
	}
	if p.rec.IntentClass == "" {
		if p.rec.Action == string(strategy.Hold) {
			p.rec.IntentClass, p.rec.IntentReason = "hold", ""
		} else {
			p.rec.IntentClass, p.rec.IntentReason = "error", "unclassified"
		}
	}
	if p.gate != nil {
		p.gate["pending_exit_after"] = r.pendingExit
	}
	rec, ok := r.replayRecorder()
	if !ok {
		return
	}
	inputHash, inputJSON, err := hashCanonical(p.input)
	if err != nil {
		r.recordReplayFailure("decision input", err)
		return
	}
	resultHash, resultJSON, err := hashCanonical(p.result)
	if err != nil {
		r.recordReplayFailure("decision result", err)
		return
	}
	configHash, _, err := hashCanonical(r.configCanonical(r.version, r.resolvedParams))
	if err != nil {
		r.recordReplayFailure("decision config", err)
		return
	}
	p.rec.InputJSON, p.rec.InputHash = string(inputJSON), inputHash
	p.rec.ResultJSON, p.rec.ResultHash = string(resultJSON), resultHash
	p.rec.ConfigHash = configHash
	if p.gate != nil {
		gateJSON, err := canonicalJSON(p.gate)
		if err != nil {
			r.recordReplayFailure("decision gate", err)
			return
		}
		p.rec.GateJSON = string(gateJSON)
	}
	p.rec.RecordedAt = r.now()
	if err := rec.RecordDecision(ctx, p.rec); err != nil {
		r.recordReplayFailure("decision", err)
	}
}

func quoteCanonical(tick market.Tick) map[string]any {
	return map[string]any{
		"bid":    canonDecimal(tick.Bid),
		"ask":    canonDecimal(tick.Ask),
		"status": string(tick.Status),
		"time":   canonTime(tick.Time),
	}
}

func exposureCanonical(e risk.Exposure) map[string]any {
	return map[string]any{
		"open_positions": e.OpenPositions,
		"daily_pnl_jpy":  canonFloat(e.DailyPnLJPY),
		"weekly_pnl_jpy": canonFloat(e.WeeklyPnLJPY),
	}
}

// --- R3a: gate input entities and error kinds ------------------------------
//
// R0 recorded some gate outcomes only as strings (guard_reason,
// unresolved_reason, *_error). A string cannot be parsed back into the
// input the decision was made from, and must not be: replay would break
// silently when a message changes. R3a records the entities themselves —
// guard input, unresolved orders, the position, the working-entry
// resolution, pendingExit before/after — plus a kind code beside every
// recorded error string. Recording only; no decision path changes.

// errorKind classifies a recorded error without depending on its message.
// fallback is the caller's context (what operation failed); recognised
// sentinel errors win over it.
func errorKind(err error, fallback string) string {
	switch {
	case errors.Is(err, broker.ErrUnknownResult), errors.Is(err, errUnresolved):
		return "unknown_result"
	case errors.Is(err, errPartialFill):
		return "partial_fill"
	case errors.Is(err, errNoQuote):
		return "no_quote"
	case errors.Is(err, broker.ErrNotSupported):
		return "not_supported"
	case errors.Is(err, broker.ErrNoData):
		return "no_data"
	case fallback != "":
		return fallback
	default:
		return "other"
	}
}

// gateError records an error string and its kind code side by side:
// "<key>" and "<key>_kind".
func (r *Runner) gateError(key string, err error, fallback string) {
	r.gateSet(key, err.Error())
	r.gateSet(key+"_kind", errorKind(err, fallback))
}

func guardInputCanonical(in guardInput) map[string]any {
	switches := make([]any, 0, len(in.Switches))
	for _, k := range in.Switches {
		switches = append(switches, map[string]any{
			"scope":           k.Scope,
			"active":          k.Active,
			"close_positions": k.ClosePositions,
			"reason":          k.Reason,
		})
	}
	m := map[string]any{
		"detail_available": true,
		"env_active":       in.EnvActive,
		"switches_read":    in.SwitchesRead,
		"switches":         switches,
	}
	if in.ReadErr != nil {
		m["read_error"] = in.ReadErr.Error()
		m["read_error_kind"] = errorKind(in.ReadErr, "read_failure")
	}
	return m
}

// unresolvedInputCanonical is the unresolved-order input an entry decision
// was made from: the count (the decision itself is only empty-or-not) and
// the first order, which is the one the refusal message names.
func unresolvedInputCanonical(orders []UnresolvedOrder, readErr error) map[string]any {
	m := map[string]any{"count": len(orders), "first": nil}
	if len(orders) > 0 {
		o := orders[0]
		m["first"] = map[string]any{
			"client_order_id": o.ClientOrderID,
			"settle_type":     o.SettleType,
			"side":            string(o.Side),
			"symbol":          o.Symbol,
			"status":          o.Status,
		}
	}
	if readErr != nil {
		m["read_error"] = readErr.Error()
		m["read_error_kind"] = errorKind(readErr, "read_failure")
	}
	return m
}

// positionCanonical is the full position entity a close decision acts on,
// beyond the strategy's position view (side, entry price, entry time).
func positionCanonical(pos *Position) any {
	if pos == nil {
		return nil
	}
	return map[string]any{
		"id":                  pos.ID,
		"deployment_id":       pos.DeploymentID,
		"broker":              pos.Broker,
		"account_id":          pos.AccountID,
		"broker_position_id":  pos.BrokerPositionID,
		"symbol":              pos.Symbol,
		"side":                string(pos.Side),
		"units":               canonDecimal(pos.Units),
		"open_price":          canonDecimal(pos.OpenPrice),
		"stop_price":          canonDecimal(pos.StopPrice),
		"expected_open_price": canonDecimal(pos.ExpectedOpenPrice),
		"stop_order_id":       pos.StopOrderID,
		"fees":                canonDecimal(pos.Fees),
		"strategy_id":         pos.StrategyID,
		"strategy_version_id": pos.StrategyVersionID,
		"opened_at":           canonTime(pos.OpenedAt),
	}
}

// workingOutcome is how a waiting limit entry resolved, for replay
// recording: filled, cancelled, continued (still waiting) or error, or
// none when there was no waiting entry to resolve.
type workingOutcome struct {
	target  *workingEntry
	outcome string
	checked bool // the broker was actually asked (not throttled, not absent)
	partial bool
	err     error
}

func (o *workingOutcome) canonical() map[string]any {
	if o == nil {
		return map[string]any{"target_present": false, "outcome": "none", "checked": false, "target": nil}
	}
	m := map[string]any{
		"target_present": o.target != nil,
		"outcome":        o.outcome,
		"checked":        o.checked,
		"target":         nil,
	}
	if o.target != nil {
		w := o.target
		m["target"] = map[string]any{
			"client_order_id": w.order.ClientOrderID,
			"broker_order_id": w.brokerOrderID,
			"side":            string(w.side),
			"symbol":          w.order.Symbol,
			"limit_price":     canonDecimal(w.limit),
			"wait_ns":         int64(w.wait),
			"deadline":        canonTime(w.deadline),
		}
	}
	if o.outcome == "filled" {
		m["partial"] = o.partial
	}
	if o.err != nil {
		m["error"] = o.err.Error()
		m["error_kind"] = errorKind(o.err, "other")
	}
	return m
}

// noteWorkingOutcome remembers the latest working-entry resolution so the
// bar decision that forced it can record it. Recording only.
func (r *Runner) noteWorkingOutcome(w *workingEntry, outcome string, checked bool, err error) {
	r.lastWorking = &workingOutcome{target: w, outcome: outcome, checked: checked, err: err}
}
