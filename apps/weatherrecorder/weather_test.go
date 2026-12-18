package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const forecastFixture = `[{"publishingOffice":"気象庁","reportDatetime":"2026-12-14T05:00:00+09:00","timeSeries":[
 {"timeDefines":["2026-12-14T05:00:00+09:00","2026-12-15T00:00:00+09:00"],"areas":[{"area":{"name":"東京地方","code":"130010"},"weatherCodes":["313","101"]}]},
 {"timeDefines":["2026-12-14T00:00:00+09:00","2026-12-14T06:00:00+09:00","2026-12-14T12:00:00+09:00","2026-12-14T18:00:00+09:00"],"areas":[{"area":{"name":"東京地方","code":"130010"},"pops":["80","70","30","20"]}]}
]}]`

const warningFixture = `{"reportDatetime":"2026-12-14T06:00:00+09:00","areaTypes":[{"areas":[
 {"code":"130010","warnings":[{"code":"14","status":"継続"}]},
 {"code":"130020","warnings":[{"status":"発表警報・注意報はなし"}]}
]}]}`

const amedasFixture = `{"44132":{"temp":[8.1,0],"precipitation1h":[1.5,0],"precipitation3h":[3.0,0],"wind":[2.3,0],"pressure":[1023.9,0]}}`

func TestParseForecast(t *testing.T) {
	pop, code, report, err := parseForecast([]byte(forecastFixture), "2026-12-14")
	if err != nil {
		t.Fatal(err)
	}
	if pop == nil || *pop != 70 {
		t.Fatalf("pop=%v want 70", pop)
	}
	if code != "313" || report != "2026-12-14T05:00:00+09:00" {
		t.Fatalf("code=%q report=%q", code, report)
	}
	if _, _, _, err := parseForecast([]byte(forecastFixture), "2026-12-20"); err == nil {
		t.Fatal("expected error for date without pop slot")
	}
}

func TestParseWarning(t *testing.T) {
	active, codes, _, err := parseWarning([]byte(warningFixture))
	if err != nil {
		t.Fatal(err)
	}
	if active == nil || !*active || len(codes) != 1 || codes[0] != "14" {
		t.Fatalf("active=%v codes=%v", active, codes)
	}
}

func TestFetchSnapshotWithFixtures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "forecast/130000.json"):
			w.Write([]byte(forecastFixture))
		case strings.HasSuffix(r.URL.Path, "warning/130000.json"):
			w.Write([]byte(warningFixture))
		case strings.HasSuffix(r.URL.Path, "latest_time.txt"):
			w.Write([]byte("2026-12-14T09:30:00+09:00\n"))
		default:
			w.Write([]byte(amedasFixture))
		}
	}))
	defer srv.Close()
	f := &fetcher{client: srv.Client(), base: srv.URL}
	now := time.Date(2026, 12, 14, 9, 40, 0, 0, jst)
	row := f.fetchSnapshot(context.Background(), "2026-12-14", now)
	if row.Pop0612Pct == nil || *row.Pop0612Pct != 70 {
		t.Fatalf("pop=%v missing=%v", row.Pop0612Pct, row.Missing)
	}
	if row.Precip1hMM == nil || *row.Precip1hMM != 1.5 {
		t.Fatalf("precip=%v missing=%v", row.Precip1hMM, row.Missing)
	}
	if row.WarningActive == nil || !*row.WarningActive {
		t.Fatalf("warning=%v missing=%v", row.WarningActive, row.Missing)
	}
	if len(row.Missing) != 0 {
		t.Fatalf("missing=%v", row.Missing)
	}
	if row.KnownTime != "2026-12-14T09:40:00+09:00" {
		t.Fatalf("known_time=%q", row.KnownTime)
	}
	// published_at is the latest source report datetime
	// (warning 06:00 > forecast 05:00 in the fixtures).
	if row.PublishedAt != "2026-12-14T06:00:00+09:00" {
		t.Fatalf("published_at=%q", row.PublishedAt)
	}
	if row.StoredAt != "" {
		t.Fatalf("stored_at should be stamped at append, got %q", row.StoredAt)
	}
}

func TestAppendRowRefusesBackfill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "weather_log.jsonl")
	now := time.Date(2026, 12, 14, 9, 40, 0, 0, jst)
	if err := appendRow(path, Snapshot{Type: "snapshot", Date: "2026-12-11"}, now); err == nil {
		t.Fatal("expected backfill refusal for past date")
	}
	if err := appendRow(path, Snapshot{Type: "snapshot", Date: "2026-12-15"}, now); err == nil {
		t.Fatal("expected refusal for future date")
	}
	if err := appendRow(path, Snapshot{Type: "snapshot", Date: "2026-12-14"}, now); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `"date":"2026-12-14"`) {
		t.Fatalf("log=%s", b)
	}
	rows, err := readRows(path)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	if _, err := time.Parse(time.RFC3339, rows[0].StoredAt); err != nil {
		t.Fatalf("stored_at=%q err=%v", rows[0].StoredAt, err)
	}
}
