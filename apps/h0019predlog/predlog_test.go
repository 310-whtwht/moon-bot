package main

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGotobiCalendar(t *testing.T) {
	cases := []struct {
		date   string
		gotobi bool
		big    bool
	}{
		{"2026-12-14", false, false}, // Monday, plain day
		{"2026-12-15", true, false},  // 15th
		{"2026-12-25", true, true},   // 25th (Friday)
		{"2026-12-31", true, true},   // month-end (Thursday)
		{"2026-10-30", true, true},   // Oct 31 2026 is Saturday -> Fri 30th month-end
		{"2026-10-29", false, false},
		{"2026-12-04", true, false}, // Dec 5 2026 is Saturday -> Fri 4th
		{"2026-12-07", false, false},
	}
	for _, c := range cases {
		d, _ := parseDate(c.date)
		if got := isGotobi(d); got != c.gotobi {
			t.Errorf("isGotobi(%s)=%v want %v", c.date, got, c.gotobi)
		}
		if got := isBigDay(d); got != c.big {
			t.Errorf("isBigDay(%s)=%v want %v", c.date, got, c.big)
		}
	}
	q, _ := parseDate("2026-12-31")
	if !isQuarterEndMonthEnd(q) {
		t.Errorf("2026-12-31 should be quarter-end month-end")
	}
	q2, _ := parseDate("2026-11-30")
	if isQuarterEndMonthEnd(q2) {
		t.Errorf("2026-11-30 should not be quarter-end month-end")
	}
}

func TestUSEventJSTDate(t *testing.T) {
	// FOMC 2026-12-09T19:00Z is 2026-12-10 04:00 JST if present;
	// check the mechanism with a known row: 2023-11-01T18:00Z fomc
	// -> JST 2023-11-02.
	if !usEventJSTdates["2023-11-02"] {
		t.Errorf("FOMC 2023-11-01T18:00Z should mark JST date 2023-11-02")
	}
	// NFP 2023-10-06T12:30Z -> JST same day 21:30.
	if !usEventJSTdates["2023-10-06"] {
		t.Errorf("NFP 2023-10-06 should mark JST date 2023-10-06")
	}
}

func TestNYCloseBar(t *testing.T) {
	winter, _ := parseDate("2026-12-14")
	if got := nyCloseBarHHMM(winter); got != "07:00" {
		t.Errorf("winter NY close bar=%s want 07:00", got)
	}
	summer, _ := parseDate("2026-07-01")
	if got := nyCloseBarHHMM(summer); got != "06:00" {
		t.Errorf("summer NY close bar=%s want 06:00", got)
	}
}

func TestFixingDayStatus(t *testing.T) {
	ext := &externalData{HolidaysKnown: true, Holidays: map[string]string{"2026-11-23": "holiday"}}
	cases := map[string]string{
		"2026-12-14": "fixing",     // Monday
		"2026-12-13": "non_fixing", // Sunday
		"2026-11-23": "non_fixing", // national holiday (Monday)
		"2026-12-31": "non_fixing", // bank holiday (Thursday)
		"2027-01-01": "non_fixing", // Friday, in holiday list in reality; here bank rule does not cover Jan 1
	}
	// Jan 1 is a national holiday in the real list; add it.
	ext.Holidays["2027-01-01"] = "holiday"
	for date, want := range cases {
		if got, _ := fixingDayStatus(date, ext); got != want {
			t.Errorf("fixingDayStatus(%s)=%s want %s", date, got, want)
		}
	}
	unknown := &externalData{HolidaysKnown: false, Holidays: map[string]string{}}
	if got, _ := fixingDayStatus("2026-12-14", unknown); got != "unknown" {
		t.Errorf("without holiday list status=%s want unknown", got)
	}
}

func TestFredLagKnownTime(t *testing.T) {
	ext := &externalData{US10Y: []obs{
		{Date: "2026-12-07", Value: 4.10},
		{Date: "2026-12-08", Value: 4.16},
		{Date: "2026-12-09", Value: 4.30},
		{Date: "2026-12-10", Value: 4.25},
	}}
	// On 2026-12-14, usable obs are those dated <= 2026-12-09
	// (obs+5d <= date): latest 12-09, prev 12-08, change +0.14.
	f := fredChangeFeature(ext, "us10y", "2026-12-14")
	if f.Value == nil || math.Abs(*f.Value-0.14) > 1e-9 {
		t.Fatalf("us10y change=%v want 0.14", f.Value)
	}
	if f.ObsDate != "2026-12-09" {
		t.Errorf("obs_date=%s want 2026-12-09", f.ObsDate)
	}
	known, _ := time.Parse(time.RFC3339, f.KnownTime)
	if !known.Before(clockOn("2026-12-14", "09:55:00")) {
		t.Errorf("known_time %s not before 09:55", f.KnownTime)
	}
}

func TestCOTLagAndPercentile(t *testing.T) {
	ext := &externalData{}
	start, _ := parseDate("2025-01-07") // Tuesday
	for i := 0; i < 60; i++ {
		d := start.AddDate(0, 0, 7*i)
		ext.COT = append(ext.COT, cotObs{ReportDate: dateStr(d), NetRatio: float64(i) / 100})
	}
	// Latest report 2026-02-24 (i=59). Known at +7d = 2026-03-03.
	// On 2026-03-02 it must not be used yet: latest usable i=58,
	// which is the max of its window -> percentile 100.
	f := cotFeature(ext, "2026-03-02")
	if f.Value == nil || *f.Value != 100 {
		t.Fatalf("cot pctile=%v want 100", f.Value)
	}
	if f.ObsDate != "2026-02-17" {
		t.Errorf("obs_date=%s want 2026-02-17 (lagged)", f.ObsDate)
	}
}

func TestRidgeRecoversLinear(t *testing.T) {
	var X [][]float64
	var y []float64
	for i := 0; i < 200; i++ {
		x1 := float64(i%17) - 8
		x2 := float64(i%7) - 3
		X = append(X, []float64{x1, x2})
		y = append(y, 2+0.5*x1-1.5*x2)
	}
	beta, xMean, xStd, yMean := fitRidge(X, y, 1)
	pred := predictRidge(beta, xMean, xStd, yMean, []float64{4, 1})
	want := 2 + 2 - 1.5
	if math.Abs(pred-want) > 0.2 {
		t.Errorf("ridge pred=%.3f want ~%.3f", pred, want)
	}
	lambda, _ := selectLambda(X, y)
	found := false
	for _, l := range lambdaGrid {
		if lambda == l {
			found = true
		}
	}
	if !found {
		t.Errorf("lambda %v not in grid", lambda)
	}
}

func TestQuantile(t *testing.T) {
	xs := []float64{0, 10, 20, 30, 40}
	if got := quantile(xs, 0.5); got != 20 {
		t.Errorf("median=%v want 20", got)
	}
	if got := quantile(xs, 0.1); math.Abs(got-4) > 1e-9 {
		t.Errorf("q10=%v want 4", got)
	}
}

func TestMockEndToEnd(t *testing.T) {
	dir := t.TempDir()
	cfg := config{dataDir: dir, trainFrom: DefaultTrainFrom, mock: true}
	src := mockSource{}
	ctx := context.Background()

	row, err := buildPrediction(ctx, cfg, src, predictOptions{date: "2026-12-11", dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := appendPrediction(cfg, row, false); err != nil {
		t.Fatal(err)
	}
	// Duplicate append must be refused (append-only).
	if err := appendPrediction(cfg, row, false); err == nil {
		t.Errorf("duplicate prediction append should fail")
	}
	models := row["models"].(map[string]any)
	if models["primary"] != "m1" {
		t.Errorf("primary=%v want m1 (mock history is long)", models["primary"])
	}
	train := models["train"].(map[string]any)
	if n := train["n"].(int); n < 500 {
		t.Errorf("train n=%d want >=500", n)
	}
	feats := row["features"].(map[string]featureVal)
	for _, name := range featureNames {
		f, ok := feats[name]
		if !ok {
			t.Errorf("feature %s missing from snapshot", name)
			continue
		}
		if f.Value == nil {
			t.Errorf("feature %s unexpectedly null: %s", name, f.Reason)
		}
		known, err := time.Parse(time.RFC3339, f.KnownTime)
		if err != nil {
			t.Errorf("feature %s known_time parse: %v", name, err)
		}
		// Training-style endpoint is the 09:55 bar open; live rows
		// use the 09:54:30 ticker. Allow == 09:55 here only.
		if known.After(clockOn("2026-12-11", "09:55:00")) {
			t.Errorf("feature %s known_time %s after 09:55", name, f.KnownTime)
		}
	}

	actual, err := buildActual(ctx, cfg, src, "2026-12-11", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if actual["status"] != "ok" || actual["r_sen"] == nil {
		t.Errorf("actual=%v want ok with r_sen", actual)
	}
	if err := appendJSONL(cfg.logPath(), actual); err != nil {
		t.Fatal(err)
	}
	rows, err := readLog(cfg.logPath())
	if err != nil || len(rows) != 2 {
		t.Fatalf("log rows=%d err=%v want 2", len(rows), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "h0019_log.jsonl")); err != nil {
		t.Fatal(err)
	}
}

func TestFallbackWhenNoTraining(t *testing.T) {
	dir := t.TempDir()
	cfg := config{dataDir: dir, trainFrom: "2026-12-10", mock: true}
	row, err := buildPrediction(context.Background(), cfg, mockSource{},
		predictOptions{date: "2026-12-11", dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	models := row["models"].(map[string]any)
	if models["m1"] != nil {
		t.Errorf("m1 should be null with tiny training set")
	}
	if models["primary"] != "m0b" {
		t.Errorf("primary=%v want m0b fallback", models["primary"])
	}
	// Snapshot must still be recorded.
	feats := row["features"].(map[string]featureVal)
	if feats["gotobi_dummy"].Value == nil {
		t.Errorf("snapshot missing even in fallback")
	}
}

// Forward-log rows carry stored_at stamped at append time
// (measurement-semantics stage 2); the cache struct form does not.
func TestAppendJSONLStampsStoredAt(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "h0019_log.jsonl")
	row := map[string]any{"type": "day_status", "date": "2026-12-18"}
	if err := appendJSONL(logPath, row); err != nil {
		t.Fatal(err)
	}
	rows, err := readLog(logPath)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	stored, _ := rows[0]["stored_at"].(string)
	if _, err := time.Parse(time.RFC3339, stored); err != nil {
		t.Fatalf("stored_at=%q err=%v", stored, err)
	}
	cachePath := filepath.Join(dir, "daily_cache.jsonl")
	if err := appendJSONL(cachePath, dailyCacheRow{Date: "2026-12-18", Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	cache, err := readLog(cachePath)
	if err != nil || len(cache) != 1 {
		t.Fatalf("cache=%v err=%v", cache, err)
	}
	if _, ok := cache[0]["stored_at"]; ok {
		t.Errorf("cache row should not carry stored_at: %v", cache[0])
	}
}
