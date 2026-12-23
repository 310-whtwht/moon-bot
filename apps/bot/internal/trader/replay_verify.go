package trader

// Replay verification (R1): re-run recorded sessions from their recorded
// inputs and check that the same decisions come out. This is the reader
// side of the R0 recording in replay.go; it never writes anything and
// never talks to a broker. The data(name) answers a script reads are
// answered from the record itself (substitute Data), so a later revision
// of the underlying series cannot change a past replay.
//
// Layer 1 (the signal) is verified here, and layer 2 (the gate) in
// replay_gate.go: a decision whose signal reproduces has its recorded
// gate inputs re-run through the pure gate decisions. A decision whose
// layer 1 already mismatches is not gate-checked, so one failure is
// never counted twice. A mismatch is classified, never repaired: the
// record is evidence and stays as it is.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moomoo-trading/core/strategy"
)

// ReplayClass is the verdict for one recorded decision.
type ReplayClass string

const (
	// ReplayMatch: the recorded inputs reproduce the recorded result.
	ReplayMatch ReplayClass = "match"
	// ReplayInputMissing: a session row, a decision row or a data answer
	// needed to reproduce the decision is not in the record.
	ReplayInputMissing ReplayClass = "input_missing"
	// ReplayCodeChange: the code that would run now differs from the code
	// that recorded the decision (revision, script hash, read set, or a
	// configuration change inside the session).
	ReplayCodeChange ReplayClass = "code_change"
	// ReplayDataRevision: a stored record no longer hashes to its stored
	// hash, so it was revised after it was written.
	ReplayDataRevision ReplayClass = "data_revision"
	// ReplayNondeterminism: inputs and code check out, yet the result
	// differs. The heaviest class: the decision is not verified.
	ReplayNondeterminism ReplayClass = "nondeterminism"
	// ReplayRecordOverwrite: the UI log (bar_decisions, overwrite type)
	// disagrees with the append-only decision_log for the same bar, the
	// signature of a re-judged bar overwriting the earlier record.
	ReplayRecordOverwrite ReplayClass = "record_overwrite"
)

// ReplayClasses lists every class in report order.
var ReplayClasses = []ReplayClass{
	ReplayMatch,
	ReplayInputMissing,
	ReplayCodeChange,
	ReplayDataRevision,
	ReplayNondeterminism,
	ReplayRecordOverwrite,
}

// ReplayOutcome is the verdict for one decision row. For a bar that
// bar_decisions has but decision_log does not, Decision carries only the
// bar time and deployment.
type ReplayOutcome struct {
	Decision DecisionRecord
	// Counted is false for decisions before the requested period: they
	// are replayed to prime the strategy state but not counted.
	Counted bool
	Class   ReplayClass
	// Matched reports whether the replayed result equals the recorded
	// result, whatever the class (an integrity failure can classify a
	// matching decision as data_revision, for example).
	Matched bool
	Detail  string
	// GateChecked reports whether the layer-2 gate was re-executed.
	// It is false when layer 1 did not reproduce (the gate verdict
	// would double-count that failure) and for rows with no decision.
	GateChecked bool
	// GateMatched reports whether the replayed gate reproduced the
	// recorded intent, reason code and order plan.
	GateMatched bool
	// GateClass is the gate verdict in the same classification
	// vocabulary; empty when the gate was not checked. A non-match
	// gate class is also merged into Class.
	GateClass  ReplayClass
	GateDetail string
}

// ReplayReport is the result of verifying a set of recorded decisions.
type ReplayReport struct {
	Outcomes []ReplayOutcome
	// Sessions is how many recorded sessions the decisions referenced.
	Sessions int
	// Counted is how many outcomes fall in the requested period.
	Counted int
	// Priming is how many decisions were replayed only to prime state.
	Priming int
	// Counts tallies counted outcomes by class. A layer-2 gate
	// mismatch is merged into the decision's class, so it is counted
	// here exactly once.
	Counts map[ReplayClass]int
	// GateChecked is how many counted decisions had their layer-2
	// gate re-executed (layer 1 reproduced).
	GateChecked int
	// GateCounts tallies counted, gate-checked outcomes by gate class.
	GateCounts map[ReplayClass]int
}

// OK reports whether every counted decision matched.
func (r ReplayReport) OK() bool {
	return r.Counted > 0 && r.Counts[ReplayMatch] == r.Counted
}

// ReplayOptions bounds a verification run.
type ReplayOptions struct {
	// From and To bound the counted period by bar time, [From, To).
	// Zero means unbounded. Decisions before From are still replayed,
	// to prime the strategy state, but not counted.
	From, To time.Time
	// CurrentRevision is the git revision of the code doing the replay,
	// or "unknown"/"" when it was not stamped in. A known revision that
	// differs from a session's recorded revision turns a mismatch into
	// code_change instead of nondeterminism.
	CurrentRevision string
	// BarDecisions optionally maps bar time to the action in the UI log
	// (bar_decisions). It enables two checks the append-only log cannot
	// make alone: a bar the UI log has but decision_log lacks is
	// input_missing, and a disagreement on the last decision for a bar
	// is record_overwrite.
	BarDecisions map[time.Time]string
}

func (o ReplayOptions) counted(barTime time.Time) bool {
	if !o.From.IsZero() && barTime.Before(o.From) {
		return false
	}
	if !o.To.IsZero() && !barTime.Before(o.To) {
		return false
	}
	return true
}

// VerifyReplay replays every session referenced by decisions, in the
// order decisions are given (callers pass decision_log id order), and
// classifies each decision. Sessions not referenced are ignored.
func VerifyReplay(sessions []StrategySession, decisions []DecisionRecord, opts ReplayOptions) ReplayReport {
	byID := make(map[string]StrategySession, len(sessions))
	for _, s := range sessions {
		byID[s.ID] = s
	}

	// Group decision indexes by session, preserving recorded order.
	var sessionOrder []string
	grouped := map[string][]int{}
	for i, d := range decisions {
		if _, ok := grouped[d.SessionID]; !ok {
			sessionOrder = append(sessionOrder, d.SessionID)
		}
		grouped[d.SessionID] = append(grouped[d.SessionID], i)
	}

	// The last decision recorded for each bar is the one bar_decisions
	// should agree with; earlier rows are re-judging evidence.
	lastForBar := map[time.Time]int{}
	for i, d := range decisions {
		lastForBar[d.BarTime] = i
	}

	outcomes := make([]ReplayOutcome, len(decisions))
	usedSessions := 0
	for _, sessionID := range sessionOrder {
		idxs := grouped[sessionID]
		sess, ok := byID[sessionID]
		if !ok {
			for _, i := range idxs {
				outcomes[i] = ReplayOutcome{
					Decision: decisions[i],
					Counted:  opts.counted(decisions[i].BarTime),
					Class:    ReplayInputMissing,
					Detail:   fmt.Sprintf("session %s is not recorded", sessionID),
				}
			}
			continue
		}
		usedSessions++
		verifySession(sess, decisions, idxs, opts, lastForBar, outcomes)
	}

	// Bars the UI log judged but decision_log never recorded.
	if len(opts.BarDecisions) > 0 {
		seen := map[time.Time]bool{}
		for _, d := range decisions {
			seen[d.BarTime] = true
		}
		var missing []time.Time
		for barTime := range opts.BarDecisions {
			if !seen[barTime] && opts.counted(barTime) {
				missing = append(missing, barTime)
			}
		}
		sort.Slice(missing, func(i, j int) bool { return missing[i].Before(missing[j]) })
		for _, barTime := range missing {
			outcomes = append(outcomes, ReplayOutcome{
				Decision: DecisionRecord{BarTime: barTime},
				Counted:  true,
				Class:    ReplayInputMissing,
				Detail:   "bar_decisions has this bar but decision_log does not",
			})
		}
	}

	report := ReplayReport{
		Outcomes:   outcomes,
		Sessions:   usedSessions,
		Counts:     map[ReplayClass]int{},
		GateCounts: map[ReplayClass]int{},
	}
	for _, o := range outcomes {
		if o.Counted {
			report.Counted++
			report.Counts[o.Class]++
			if o.GateChecked {
				report.GateChecked++
				report.GateCounts[o.GateClass]++
			}
		} else {
			report.Priming++
		}
	}
	return report
}

// sessionIssue is a session-level finding that applies to its decisions.
type sessionIssue struct {
	class  ReplayClass
	detail string
}

func verifySession(sess StrategySession, decisions []DecisionRecord, idxs []int, opts ReplayOptions, lastForBar map[time.Time]int, outcomes []ReplayOutcome) {
	var issues []sessionIssue
	if sum := sha256.Sum256([]byte(sess.Script)); hex.EncodeToString(sum[:]) != sess.ScriptSHA256 {
		issues = append(issues, sessionIssue{ReplayCodeChange, "script body does not hash to script_sha256"})
	}
	if hashOf(sess.WarmupJSON) != sess.WarmupHash {
		issues = append(issues, sessionIssue{ReplayDataRevision, "warmup_json does not hash to warmup_hash"})
	}
	if hashOf(sess.ConfigJSON) != sess.ConfigHash {
		issues = append(issues, sessionIssue{ReplayDataRevision, "config_json does not hash to config_hash"})
	}
	revisionDiffers := opts.CurrentRevision != "" && opts.CurrentRevision != "unknown" &&
		sess.CodeRevision != "" && sess.CodeRevision != "unknown" &&
		opts.CurrentRevision != sess.CodeRevision

	failAll := func(class ReplayClass, detail string) {
		for _, i := range idxs {
			outcomes[i] = ReplayOutcome{
				Decision: decisions[i],
				Counted:  opts.counted(decisions[i].BarTime),
				Class:    class,
				Detail:   detail,
			}
		}
	}

	params, err := parseParamsJSON(sess.ParamsJSON)
	if err != nil {
		failAll(ReplayInputMissing, "params_json: "+err.Error())
		return
	}
	warmup, err := parseWarmupJSON(sess.WarmupJSON)
	if err != nil {
		failAll(ReplayInputMissing, "warmup_json: "+err.Error())
		return
	}
	if len(warmup) != sess.WarmupBars {
		issues = append(issues, sessionIssue{ReplayDataRevision,
			fmt.Sprintf("warmup_json holds %d bars, warmup_bars says %d", len(warmup), sess.WarmupBars)})
	}

	sub := &replayData{}
	def, err := strategy.Define(sess.StrategyType, sess.Script)
	if err != nil {
		failAll(ReplayCodeChange, "strategy definition: "+err.Error())
		return
	}
	strat, _, err := def.WithData(sub).New(params)
	if err != nil {
		failAll(ReplayCodeChange, "strategy parameters: "+err.Error())
		return
	}

	// Prime on the recorded warm-up bars, exactly as the session did.
	tainted := ""
	for _, wb := range warmup {
		sub.set(wb.answers)
		strat.OnBar(wb.bar, nil)
		if taint := sub.taint(wb.bar.Time); taint != "" && tainted == "" {
			tainted = "warm-up: " + taint
		}
		if extra := sub.unread(); len(extra) > 0 {
			issues = append(issues, sessionIssue{ReplayCodeChange,
				fmt.Sprintf("warm-up bar %s recorded data reads the replay did not make: %s",
					wb.bar.Time.Format(time.RFC3339), strings.Join(extra, ", "))})
			break
		}
	}

	for _, i := range idxs {
		d := decisions[i]
		out := ReplayOutcome{Decision: d, Counted: opts.counted(d.BarTime)}
		var reasons []string
		class := ReplayMatch

		note := func(c ReplayClass, detail string) {
			reasons = append(reasons, detail)
			if classRank(c) > classRank(class) {
				class = c
			}
		}
		for _, issue := range issues {
			note(issue.class, issue.detail)
		}
		if hashOf(d.InputJSON) != d.InputHash {
			note(ReplayDataRevision, "input_json does not hash to input_hash")
		}
		if hashOf(d.ResultJSON) != d.ResultHash {
			note(ReplayDataRevision, "result_json does not hash to result_hash")
		}
		if d.ConfigHash != sess.ConfigHash {
			note(ReplayCodeChange, "config_hash differs from the session's (configuration changed mid-session)")
		}

		bar, answers, pos, err := parseInputJSON(d.InputJSON)
		if err != nil {
			note(ReplayInputMissing, "input_json: "+err.Error())
			tainted = firstNonEmpty(tainted, "an earlier decision input could not be replayed")
			out.Class, out.Detail = class, strings.Join(reasons, "; ")
			outcomes[i] = out
			continue
		}
		if tainted != "" {
			note(ReplayInputMissing, "strategy state is not reproducible: "+tainted)
		}

		sub.set(answers)
		sig := strat.OnBar(bar, pos)
		if taint := sub.taint(bar.Time); taint != "" {
			note(ReplayInputMissing, taint)
			tainted = firstNonEmpty(tainted, taint)
		}
		if extra := sub.unread(); len(extra) > 0 {
			note(ReplayCodeChange, "recorded data reads the replay did not make: "+strings.Join(extra, ", "))
		}

		detail := ""
		if e, ok := strat.(strategy.Explainer); ok {
			detail = e.Explain()
		}
		result := map[string]any{
			"action":    string(sig.Action),
			"stop_loss": canonFloat(sig.StopLoss),
			"reason":    sig.Reason,
			"detail":    detail,
		}
		resultHash, _, err := hashCanonical(result)
		if err != nil {
			note(ReplayNondeterminism, "replayed result cannot be hashed: "+err.Error())
		} else if resultHash == d.ResultHash {
			out.Matched = true
		} else {
			diff := resultDiff(d.ResultJSON, sig, detail)
			if revisionDiffers {
				note(ReplayCodeChange, fmt.Sprintf("result differs (%s); code revision %s != recorded %s",
					diff, opts.CurrentRevision, sess.CodeRevision))
			} else {
				note(ReplayNondeterminism, "result differs: "+diff)
			}
		}

		// Layer 2: re-execute the gate from its recorded inputs, but
		// only when layer 1 reproduced cleanly. A layer-1 mismatch is
		// already classified above; gate-checking it too would count
		// one failure twice.
		if out.Matched && class == ReplayMatch {
			gateClass, gateMatched, gateDetail := verifyGateReplay(sess, d, sig, bar, pos, revisionDiffers)
			out.GateChecked = true
			out.GateMatched = gateMatched
			out.GateClass = gateClass
			out.GateDetail = gateDetail
			if gateClass != ReplayMatch {
				note(gateClass, "gate: "+gateDetail)
			}
		} else {
			out.GateDetail = "gate not checked: layer 1 did not reproduce cleanly"
		}

		if opts.BarDecisions != nil && lastForBar[d.BarTime] == i {
			if action, ok := opts.BarDecisions[d.BarTime]; ok && action != d.Action {
				note(ReplayRecordOverwrite,
					fmt.Sprintf("bar_decisions action %s != decision_log action %s", action, d.Action))
			}
		}
		if revisionDiffers && out.Matched {
			reasons = append(reasons, fmt.Sprintf("code revision %s != recorded %s (result still matches)",
				opts.CurrentRevision, sess.CodeRevision))
		}

		out.Class, out.Detail = class, strings.Join(reasons, "; ")
		outcomes[i] = out
	}
}

// classRank orders classes by how fundamental the finding is, so a
// decision with several findings carries the most serious one.
func classRank(c ReplayClass) int {
	switch c {
	case ReplayInputMissing:
		return 5
	case ReplayDataRevision:
		return 4
	case ReplayCodeChange:
		return 3
	case ReplayNondeterminism:
		return 2
	case ReplayRecordOverwrite:
		return 1
	default:
		return 0
	}
}

func hashOf(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// replayData answers data(name) from the recorded answers for one bar.
// A read with no recorded answer is an input gap: it is answered as
// not-found so the bar can finish, and reported through taint.
type replayData struct {
	answers map[string]DataAnswer
	read    map[string]bool
	missing []string
}

func (d *replayData) set(answers []DataAnswer) {
	d.answers = make(map[string]DataAnswer, len(answers))
	for _, a := range answers {
		d.answers[a.Name] = a
	}
	d.read = map[string]bool{}
	d.missing = nil
}

func (d *replayData) At(name string, _ time.Time) (float64, bool) {
	d.read[name] = true
	a, ok := d.answers[name]
	if !ok {
		d.missing = append(d.missing, name)
		return 0, false
	}
	return a.Value, a.Found
}

// taint reports why the strategy state after this bar cannot be trusted
// to equal the recorded session's state, or "" when it can.
func (d *replayData) taint(barTime time.Time) string {
	if len(d.missing) > 0 {
		return fmt.Sprintf("no recorded data answer for %s at %s",
			strings.Join(d.missing, ", "), barTime.Format(time.RFC3339))
	}
	for name, a := range d.answers {
		if d.read[name] && !a.AsOf.Equal(barTime) {
			return fmt.Sprintf("recorded data answer for %s is as of %s, not the bar time %s",
				name, a.AsOf.Format(time.RFC3339), barTime.Format(time.RFC3339))
		}
	}
	return ""
}

// unread lists recorded answers the replay never read: the recorded
// session read more than the current code does.
func (d *replayData) unread() []string {
	var out []string
	for name := range d.answers {
		if !d.read[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// --- parsing the canonical record -------------------------------------------

type warmupBar struct {
	bar     strategy.Bar
	answers []DataAnswer
}

func parseParamsJSON(raw string) (strategy.Params, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	out := make(strategy.Params, len(m))
	for name, v := range m {
		f, err := parseCanonFloat(v)
		if err != nil {
			return nil, fmt.Errorf("param %s: %w", name, err)
		}
		out[name] = f
	}
	return out, nil
}

func parseWarmupJSON(raw string) ([]warmupBar, error) {
	var list []any
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	out := make([]warmupBar, 0, len(list))
	for i, item := range list {
		bar, answers, err := parseBarCanonical(item)
		if err != nil {
			return nil, fmt.Errorf("warm-up bar %d: %w", i, err)
		}
		out = append(out, warmupBar{bar: bar, answers: answers})
	}
	return out, nil
}

func parseInputJSON(raw string) (strategy.Bar, []DataAnswer, *strategy.Position, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return strategy.Bar{}, nil, nil, err
	}
	bar, answers, err := parseBarCanonical(m["bar"])
	if err != nil {
		return strategy.Bar{}, nil, nil, err
	}
	pos, err := parsePositionCanonical(m["position"])
	if err != nil {
		return strategy.Bar{}, nil, nil, err
	}
	return bar, answers, pos, nil
}

func parseBarCanonical(v any) (strategy.Bar, []DataAnswer, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return strategy.Bar{}, nil, fmt.Errorf("bar is not an object")
	}
	barTime, err := parseCanonTime(m["time"])
	if err != nil {
		return strategy.Bar{}, nil, fmt.Errorf("bar time: %w", err)
	}
	bar := strategy.Bar{Time: barTime}
	for _, field := range []struct {
		name string
		dst  *float64
	}{
		{"open", &bar.Open}, {"high", &bar.High}, {"low", &bar.Low}, {"close", &bar.Close},
	} {
		s, ok := m[field.name].(string)
		if !ok {
			return strategy.Bar{}, nil, fmt.Errorf("bar %s is not a decimal string", field.name)
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return strategy.Bar{}, nil, fmt.Errorf("bar %s: %w", field.name, err)
		}
		*field.dst = f
	}
	answers, err := parseDataAnswers(m["data"])
	if err != nil {
		return strategy.Bar{}, nil, err
	}
	return bar, answers, nil
}

func parseDataAnswers(v any) ([]DataAnswer, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("data answers are not a list")
	}
	out := make([]DataAnswer, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("data answer is not an object")
		}
		name, _ := m["name"].(string)
		if name == "" {
			return nil, fmt.Errorf("data answer has no name")
		}
		asOf, err := parseCanonTime(m["as_of"])
		if err != nil {
			return nil, fmt.Errorf("data answer %s as_of: %w", name, err)
		}
		a := DataAnswer{Name: name, AsOf: asOf}
		a.Found, _ = m["found"].(bool)
		if a.Found {
			f, err := parseCanonFloat(m["value"])
			if err != nil {
				return nil, fmt.Errorf("data answer %s value: %w", name, err)
			}
			a.Value = f
		}
		if m["available_at"] != nil {
			at, err := parseCanonTime(m["available_at"])
			if err != nil {
				return nil, fmt.Errorf("data answer %s available_at: %w", name, err)
			}
			a.AvailableAt, a.HasAvailableAt = at, true
		}
		out = append(out, a)
	}
	return out, nil
}

func parsePositionCanonical(v any) (*strategy.Position, error) {
	if v == nil {
		return nil, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("position is not an object")
	}
	side, _ := m["side"].(string)
	if side != string(strategy.Long) && side != string(strategy.Short) {
		return nil, fmt.Errorf("position side %q", side)
	}
	entryPrice, err := parseCanonFloat(m["entry_price"])
	if err != nil {
		return nil, fmt.Errorf("position entry_price: %w", err)
	}
	entryTime, err := parseCanonTime(m["entry_time"])
	if err != nil {
		return nil, fmt.Errorf("position entry_time: %w", err)
	}
	return &strategy.Position{Side: strategy.Side(side), EntryPrice: entryPrice, EntryTime: entryTime}, nil
}

func parseCanonFloat(v any) (float64, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("not a canonical float")
	}
	s, ok := m["$f64"].(string)
	if !ok {
		return 0, fmt.Errorf("canonical float has no $f64")
	}
	bits, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(bits), nil
}

func parseCanonTime(v any) (time.Time, error) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("not a time string")
	}
	return time.Parse(time.RFC3339Nano, s)
}

// resultDiff describes how a replayed signal differs from the recorded
// result, field by field, for the report.
func resultDiff(recordedJSON string, sig strategy.Signal, detail string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(recordedJSON), &m); err != nil {
		return "recorded result_json does not parse"
	}
	var diffs []string
	if action, _ := m["action"].(string); action != string(sig.Action) {
		diffs = append(diffs, fmt.Sprintf("action recorded %s replayed %s", action, sig.Action))
	}
	if stop, err := parseCanonFloat(m["stop_loss"]); err != nil || math.Float64bits(stop) != math.Float64bits(sig.StopLoss) {
		diffs = append(diffs, fmt.Sprintf("stop_loss recorded %v replayed %v", stop, sig.StopLoss))
	}
	if reason, _ := m["reason"].(string); reason != sig.Reason {
		diffs = append(diffs, fmt.Sprintf("reason recorded %q replayed %q", reason, sig.Reason))
	}
	if recorded, _ := m["detail"].(string); recorded != detail {
		diffs = append(diffs, fmt.Sprintf("detail recorded %q replayed %q", recorded, detail))
	}
	if len(diffs) == 0 {
		return "hash differs but fields agree (canonical form changed?)"
	}
	return strings.Join(diffs, ", ")
}
