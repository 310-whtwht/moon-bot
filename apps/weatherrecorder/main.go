package main

// Weather recorder daemon for H-0023. Weekdays 09:40 JST snapshot,
// appended to weather_log.jsonl (append-only). If the daemon was down
// across the window, a day_status "missed" row is appended instead --
// snapshots are never backfilled, and appending a row for any date
// other than today (JST) is mechanically refused.
//
// Modes:
//   (default)        daemon
//   smoke            fetch once, print the row, append nothing
//
// Env: WEATHER_DATA_DIR (default ./weather-data)

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var jst = time.FixedZone("JST", 9*60*60)

const snapshotAt = "09:40:00"
const fixAt = "09:55:00"

func dataDir() string {
	if d := os.Getenv("WEATHER_DATA_DIR"); d != "" {
		return d
	}
	return "./weather-data"
}

func logPath() string { return filepath.Join(dataDir(), "weather_log.jsonl") }

func readRows(path string) ([]Snapshot, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []Snapshot
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var r Snapshot
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("corrupt log line: %w", err)
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// appendRow refuses rows for any date other than today (JST): forward
// data cannot be backfilled after the fact.
func appendRow(path string, row Snapshot, now time.Time) error {
	if row.Date != now.In(jst).Format("2006-01-02") {
		return fmt.Errorf("refusing to append row for %s (today is %s): no backfilling",
			row.Date, now.In(jst).Format("2006-01-02"))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	// Stamp stored_at just before append+fsync. The stamp-to-fsync
	// gap is milliseconds; the 60s guard band in as-of reads absorbs
	// it, so known_time = stored_at stays a safe claim.
	row.StoredAt = time.Now().In(jst).Format(time.RFC3339)
	enc, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(enc, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

func hasRow(rows []Snapshot, date string) bool {
	for _, r := range rows {
		if r.Date == date {
			return true
		}
	}
	return false
}

func clockOn(date, hhmmss string) time.Time {
	t, _ := time.ParseInLocation("2006-01-02 15:04:05", date+" "+hhmmss, jst)
	return t
}

func tick(ctx context.Context, f *fetcher, now time.Time) {
	now = now.In(jst)
	if wd := now.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return
	}
	date := now.Format("2006-01-02")
	rows, err := readRows(logPath())
	if err != nil {
		log.Printf("read log: %v", err)
		return
	}
	if hasRow(rows, date) {
		return
	}
	switch {
	case !now.Before(clockOn(date, snapshotAt)) && now.Before(clockOn(date, fixAt)):
		row := f.fetchSnapshot(ctx, date, now)
		if err := appendRow(logPath(), row, now); err != nil {
			log.Printf("append snapshot %s: %v", date, err)
			return
		}
		log.Printf("snapshot %s appended (missing=%v)", date, row.Missing)
	case !now.Before(clockOn(date, fixAt)):
		row := Snapshot{
			Type: "day_status", Date: date, CandidateID: "H-0023",
			DefinitionVersion: 1,
			FetchedAt:         now.Format(time.RFC3339),
			KnownTime:         now.Format(time.RFC3339),
			Status:            "missed",
			Reason:            "daemon was down across the 09:40-09:55 snapshot window; not backfilled",
			Sources:           []string{},
		}
		if err := appendRow(logPath(), row, now); err != nil {
			log.Printf("append day_status %s: %v", date, err)
			return
		}
		log.Printf("day_status missed %s appended", date)
	}
}

func main() {
	f := &fetcher{client: &http.Client{Timeout: 30 * time.Second}}
	if len(os.Args) > 1 && os.Args[1] == "smoke" {
		now := time.Now().In(jst)
		row := f.fetchSnapshot(context.Background(), now.Format("2006-01-02"), now)
		enc, _ := json.MarshalIndent(row, "", "  ")
		fmt.Println(string(enc))
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("weatherrecorder daemon: data=%s snapshot=%s JST weekdays (H-0023)", dataDir(), snapshotAt)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	tick(ctx, f, time.Now())
	for {
		select {
		case <-ctx.Done():
			log.Printf("shutting down")
			return
		case <-ticker.C:
			tick(ctx, f, time.Now())
		}
	}
}
