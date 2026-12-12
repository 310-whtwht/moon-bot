package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Daemon scheduler (all times JST, weekdays only):
//   09:52  prepare prediction; ticker snapshot at 09:54:30; the
//          prediction row is appended before 09:55.
//   10:25  append the actual R row (retried until recorded the
//          same day; a missing R is recorded as missing).
// Non-fixing weekdays (holiday / bank holiday) get a day_status
// row instead of a prediction, so an absent prediction is always
// explained. If the daemon was down across 09:55, a
// missed_prediction day_status row is appended -- the prediction
// is never backfilled after the fact.
//
// A background goroutine backfills the daily-mid cache from the
// training start; predictions use whatever cache exists at 09:52
// and record the training n actually used.

func runDaemon(cfg config) error {
	if err := os.MkdirAll(cfg.dataDir, 0o755); err != nil {
		return err
	}
	src := newSource(cfg)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		ext := loadExternal(ctx, cfg, src)
		yesterday := dateStr(time.Now().AddDate(0, 0, -1))
		n, err := backfillRange(ctx, cfg, src, ext, cfg.trainFrom, yesterday)
		log.Printf("startup backfill %s..%s: %d day(s) fetched, err=%v", cfg.trainFrom, yesterday, n, err)
	}()

	log.Printf("h0019predlog daemon: data=%s train_from=%s predict_prep=%s snapshot=%s actual=%s JST weekdays",
		cfg.dataDir, cfg.trainFrom, PredictPrepAt, SnapshotAt, ActualAt)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("shutting down")
			return nil
		case <-ticker.C:
			daemonTick(ctx, cfg, src, time.Now().In(jst))
		}
	}
}

func daemonTick(ctx context.Context, cfg config, src Source, now time.Time) {
	if !isWeekday(now) {
		return
	}
	date := dateStr(now)
	rows, err := readLog(cfg.logPath())
	if err != nil {
		log.Printf("read log: %v", err)
		return
	}
	hasPrediction := logHas(rows, "prediction", date)
	hasActual := logHas(rows, "actual", date)
	hasStatus := logHas(rows, "day_status", date)

	prepAt := clockOn(date, PredictPrepAt)
	fixAt := clockOn(date, "09:55:00")
	actualAt := clockOn(date, ActualAt)

	// Prediction window.
	if !hasPrediction && !hasStatus && !now.Before(prepAt) {
		if now.Before(fixAt) {
			daemonPredict(ctx, cfg, src, date)
			return
		}
		// Past 09:55 with no prediction: record the miss once.
		// (Only if we are plausibly the same morning's daemon;
		// a status row is harmless audit either way.)
		appendDayStatus(cfg, date, "missed_prediction", "no_prediction_recorded_before_0955")
		hasStatus = true
	}

	// Actual window: same-day catch-up is fine because R is a
	// deterministic function of published bars; recorded_at shows
	// when it was actually written.
	if !hasActual && !now.Before(actualAt) {
		// Only record an actual for days that were (or may have
		// been) fixing days: a prediction exists, or the fixing
		// status was unknown, or no status row says otherwise.
		if hasPrediction || !hasStatus {
			row, err := buildActual(ctx, cfg, src, date, false, "")
			if err != nil {
				log.Printf("actual %s: %v", date, err)
				return
			}
			if err := appendJSONL(cfg.logPath(), row); err != nil {
				log.Printf("append actual %s: %v", date, err)
				return
			}
			log.Printf("actual appended for %s status=%v r_sen=%v", date, row["status"], row["r_sen"])
		}
	}
}

func daemonPredict(ctx context.Context, cfg config, src Source, date string) {
	ext := loadExternal(ctx, cfg, src)
	if status, reason := fixingDayStatus(date, ext); status == "non_fixing" {
		appendDayStatus(cfg, date, "non_fixing_day", reason)
		return
	}
	row, err := buildPrediction(ctx, cfg, src, predictOptions{date: date, waitSnap: true})
	if err != nil {
		log.Printf("predict %s: %v", date, err)
		return
	}
	if err := appendPrediction(cfg, row, false); err != nil {
		log.Printf("append prediction %s: %v", date, err)
		return
	}
	log.Printf("prediction appended for %s generated_at=%v before_0955=%v primary=%v",
		date, row["generated_at"], row["generated_before_0955"],
		row["models"].(map[string]any)["primary"])
}

func appendDayStatus(cfg config, date, status, reason string) {
	row := map[string]any{
		"type":           "day_status",
		"schema_version": schemaVersion,
		"hypothesis_id":  hypothesisID,
		"hypothesis_rev": hypothesisRev,
		"date":           date,
		"status":         status,
		"reason":         reason,
		"recorded_at":    time.Now().In(jst).Format(time.RFC3339),
		"mock":           cfg.mock,
	}
	if err := appendJSONL(cfg.logPath(), row); err != nil {
		log.Printf("append day_status %s: %v", date, err)
		return
	}
	log.Printf("day_status %s %s (%s)", date, status, reason)
}
