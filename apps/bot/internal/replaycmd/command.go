// Package replaycmd implements `bot replay`: re-run a deployment's
// recorded decisions from their recorded inputs and check that the same
// decisions come out (replay R1 layer 1, R3c layer-2 gate).
//
//	bot replay -deployment <id> [-from YYYY-MM-DD] [-to YYYY-MM-DD]
//
// Read-only: the database is opened in a read-only transaction, nothing
// is written, and no broker is contacted. Decisions before -from are
// still replayed to prime the strategy state; only the period is
// counted. The command exits non-zero when any counted decision does
// not match, so a daily job can report on failure alone.
package replaycmd

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/moomoo-trading/bot/internal/config"
	"github.com/moomoo-trading/bot/internal/trader"
)

// Run executes the command.
func Run(ctx context.Context, cfg *config.Config, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(out)
	depID := fs.String("deployment", "", "deployment ID (required)")
	from := fs.String("from", "", "only count decisions on bars opened on or after this date (YYYY-MM-DD, UTC)")
	to := fs.String("to", "", "only count decisions on bars opened before this date (YYYY-MM-DD, UTC)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *depID == "" {
		return errors.New("usage: bot replay -deployment <id> [-from YYYY-MM-DD] [-to YYYY-MM-DD]")
	}
	var fromT, toT time.Time
	var err error
	if *from != "" {
		if fromT, err = time.Parse("2006-01-02", *from); err != nil {
			return fmt.Errorf("invalid -from: %w", err)
		}
	}
	if *to != "" {
		if toT, err = time.Parse("2006-01-02", *to); err != nil {
			return fmt.Errorf("invalid -to: %w", err)
		}
	}
	if !fromT.IsZero() && !toT.IsZero() && !fromT.Before(toT) {
		return errors.New("-from must be before -to")
	}

	db, err := sql.Open("mysql", cfg.Database.DSN())
	if err != nil {
		return err
	}
	defer db.Close()

	sessions, decisions, barDecisions, err := load(ctx, db, *depID, toT)
	if err != nil {
		return err
	}
	if len(decisions) == 0 && len(barDecisions) == 0 {
		fmt.Fprintf(out, "deployment %s: no recorded decisions in the period\n", *depID)
		return nil
	}

	report := trader.VerifyReplay(sessions, decisions, trader.ReplayOptions{
		From:            fromT,
		To:              toT,
		CurrentRevision: cfg.Trader.CodeRevision,
		BarDecisions:    barDecisions,
	})
	printReport(out, *depID, fromT, toT, report)
	if !report.OK() {
		return fmt.Errorf("replay: %d of %d counted decisions did not match",
			report.Counted-report.Counts[trader.ReplayMatch], report.Counted)
	}
	return nil
}

// load reads the deployment's sessions, its decisions up to to (all of
// them when to is zero; earlier decisions prime the replay state), and
// the UI log's bar actions for the overwrite and missing-row checks.
// Everything runs in one read-only transaction.
func load(ctx context.Context, db *sql.DB, deploymentID string, to time.Time) ([]trader.StrategySession, []trader.DecisionRecord, map[time.Time]string, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()

	sessions, err := loadSessions(ctx, tx, deploymentID)
	if err != nil {
		return nil, nil, nil, err
	}
	decisions, err := loadDecisions(ctx, tx, deploymentID, to)
	if err != nil {
		return nil, nil, nil, err
	}
	barDecisions, err := loadBarDecisions(ctx, tx, deploymentID, to)
	if err != nil {
		return nil, nil, nil, err
	}
	return sessions, decisions, barDecisions, nil
}

func loadSessions(ctx context.Context, tx *sql.Tx, deploymentID string) ([]trader.StrategySession, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT id, deployment_id, started_at, reason, strategy_version_id, strategy_type,
  params_json, script, script_sha256, warmup_first_bar, warmup_last_bar,
  warmup_bars, warmup_json, warmup_hash, code_revision, config_json, config_hash
FROM strategy_sessions WHERE deployment_id = ? ORDER BY started_at, id`, deploymentID)
	if err != nil {
		return nil, fmt.Errorf("strategy_sessions: %w", err)
	}
	defer rows.Close()
	var out []trader.StrategySession
	for rows.Next() {
		var s trader.StrategySession
		var first, last sql.NullTime
		if err := rows.Scan(&s.ID, &s.DeploymentID, &s.StartedAt, &s.Reason,
			&s.StrategyVersionID, &s.StrategyType, &s.ParamsJSON, &s.Script,
			&s.ScriptSHA256, &first, &last, &s.WarmupBars, &s.WarmupJSON,
			&s.WarmupHash, &s.CodeRevision, &s.ConfigJSON, &s.ConfigHash); err != nil {
			return nil, err
		}
		if first.Valid {
			s.WarmupFirstBar = &first.Time
		}
		if last.Valid {
			s.WarmupLastBar = &last.Time
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func loadDecisions(ctx context.Context, tx *sql.Tx, deploymentID string, to time.Time) ([]trader.DecisionRecord, error) {
	q := `
SELECT deployment_id, session_id, bar_time, decided_at, action, intent_class,
  intent_reason, client_order_id, input_json, COALESCE(gate_json, ''),
  result_json, input_hash, config_hash, result_hash, recorded_at
FROM decision_log WHERE deployment_id = ?`
	args := []any{deploymentID}
	if !to.IsZero() {
		q += ` AND bar_time < ?`
		args = append(args, to.UTC())
	}
	rows, err := tx.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, fmt.Errorf("decision_log: %w", err)
	}
	defer rows.Close()
	var out []trader.DecisionRecord
	for rows.Next() {
		var d trader.DecisionRecord
		if err := rows.Scan(&d.DeploymentID, &d.SessionID, &d.BarTime, &d.DecidedAt,
			&d.Action, &d.IntentClass, &d.IntentReason, &d.ClientOrderID,
			&d.InputJSON, &d.GateJSON, &d.ResultJSON, &d.InputHash,
			&d.ConfigHash, &d.ResultHash, &d.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func loadBarDecisions(ctx context.Context, tx *sql.Tx, deploymentID string, to time.Time) (map[time.Time]string, error) {
	q := `SELECT bar_time, action FROM bar_decisions WHERE deployment_id = ?`
	args := []any{deploymentID}
	if !to.IsZero() {
		q += ` AND bar_time < ?`
		args = append(args, to.UTC())
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("bar_decisions: %w", err)
	}
	defer rows.Close()
	out := map[time.Time]string{}
	for rows.Next() {
		var barTime time.Time
		var action string
		if err := rows.Scan(&barTime, &action); err != nil {
			return nil, err
		}
		out[barTime.UTC()] = action
	}
	return out, rows.Err()
}

func printReport(out io.Writer, deploymentID string, from, to time.Time, report trader.ReplayReport) {
	period := "all recorded bars"
	if !from.IsZero() || !to.IsZero() {
		period = fmt.Sprintf("%s .. %s (UTC, bar open time)", dateOr(from, "-"), dateOr(to, "-"))
	}
	fmt.Fprintf(out, "deployment %s, %s\n", deploymentID, period)
	fmt.Fprintf(out, "sessions replayed: %d, decisions counted: %d, priming decisions replayed: %d\n",
		report.Sessions, report.Counted, report.Priming)
	for _, class := range trader.ReplayClasses {
		fmt.Fprintf(out, "  %-18s %d\n", class, report.Counts[class])
	}
	// Layer-2 gate breakdown. GateChecked counts only decisions whose
	// layer 1 reproduced; a gate mismatch is already merged into the
	// classes above, so this is a breakdown, not an additional count.
	fmt.Fprintf(out, "gate decisions checked: %d\n", report.GateChecked)
	for _, class := range trader.ReplayClasses {
		fmt.Fprintf(out, "  gate_%-13s %d\n", class, report.GateCounts[class])
	}
	// One machine-readable summary line for the daily replay job, so it
	// never has to guess counts out of the human-readable report.
	fmt.Fprintf(out, "replay_counts decisions=%d matched=%d mismatched=%d input_missing=%d gate_decisions=%d gate_matched=%d gate_mismatched=%d gate_input_missing=%d\n",
		report.Counted, report.Counts[trader.ReplayMatch],
		report.Counted-report.Counts[trader.ReplayMatch],
		report.Counts[trader.ReplayInputMissing],
		report.GateChecked, report.GateCounts[trader.ReplayMatch],
		report.GateChecked-report.GateCounts[trader.ReplayMatch],
		report.GateCounts[trader.ReplayInputMissing])
	for _, o := range report.Outcomes {
		if !o.Counted || o.Class == trader.ReplayMatch {
			continue
		}
		detail := o.Detail
		if o.GateChecked && !o.GateMatched && o.GateDetail != "" {
			detail = "gate " + string(o.GateClass) + ": " + o.GateDetail
			if o.Detail != "" && o.Class != o.GateClass {
				detail = o.Detail + "; " + detail
			}
		}
		fmt.Fprintf(out, "%s session %s %s: %s\n",
			o.Decision.BarTime.UTC().Format("2006-01-02 15:04:05"),
			shortID(o.Decision.SessionID), o.Class, detail)
	}
	// Evidence periods (R3d): which days count as evidence for the
	// live gate. Detection time is this replay run; classification
	// records are not read here, so a mismatch shows as unclassified
	// until the owner records its classification.
	now := time.Now().UTC()
	days := trader.EvidenceDaysFromReport(report, now, now)
	summary := trader.SummarizeEvidence(days)
	for _, d := range days {
		fmt.Fprintf(out, "evidence %s %s count_trades=%t freeze_stage=%t freeze_size=%t\n",
			d.Date.Format("2006-01-02"), d.Status, d.CountTrades,
			d.FreezeStageTransition, d.FreezeSizeIncrease)
	}
	fmt.Fprintf(out, "evidence_counts verified_days=%d unverified_days=%d mismatch_days=%d stage_transition_ready=%t size_increase_frozen=%t\n",
		summary.VerifiedDays, summary.UnverifiedDays, summary.MismatchDays,
		summary.StageTransitionReady, summary.SizeIncreaseFrozen)
	if report.OK() {
		fmt.Fprintln(out, "result: OK (every counted decision reproduced)")
	} else {
		fmt.Fprintln(out, "result: MISMATCH (see classes above; the record is evidence and is not repaired)")
	}
}

func dateOr(t time.Time, fallback string) string {
	if t.IsZero() {
		return fallback
	}
	return t.UTC().Format("2006-01-02")
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" {
		return "-"
	}
	return id
}
