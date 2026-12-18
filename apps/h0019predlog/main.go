// Command h0019predlog records forward predictions for hypothesis
// H-0019 (仲値反転の大きさ予測, research/lab/hypotheses/
// H-0019-nakane-reversal-predict.yaml) and the realised reversal R
// afterwards. It is a measurement instrument only: it never trades,
// holds no credentials, and its predictions must not be used for
// order sizing until the card's Stage 2 evaluation says so.
//
// On every Japanese fixing day (weekday, not a national holiday or
// bank holiday) it appends, before 09:55 JST, one prediction row
// (feature snapshot with per-feature known_time, M0a/M0b/M1 means and
// 10/50/90 quantiles) and, after 10:20 JST, one actual row with
// R = (mid_09:55 - mid_10:20) * 100 sen. The log is append-only:
// corrections are superseding rows, never edits, and missed days are
// recorded as missed rather than backfilled.
//
// See README.md in this directory for the record format, feature
// definitions, data-source availability and operating rules.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	schemaVersion = 2 // v2 adds stored_at (measurement-semantics stage 2)
	modelVersion  = "h0019-ridge-v1"
	hypothesisID  = "H-0019"
	hypothesisRev = 1

	// DefaultTrainFrom is the first fixing day on/after the card's
	// historical start (2023-10-28, a Saturday).
	DefaultTrainFrom = "2023-10-30"

	// PredictPrepAt / SnapshotAt / ActualAt are JST clock times.
	// The prediction row must be written before 09:55 JST; the
	// 09:55 endpoint of the pre-fix features is therefore taken
	// from the public ticker at SnapshotAt (see README).
	PredictPrepAt = "09:52:00"
	SnapshotAt    = "09:54:30"
	ActualAt      = "10:25:00"
)

var jst = time.FixedZone("JST", 9*60*60)

type config struct {
	dataDir   string
	trainFrom string
	mock      bool
}

func (c config) logPath() string      { return filepath.Join(c.dataDir, "h0019_log.jsonl") }
func (c config) cachePath() string    { return filepath.Join(c.dataDir, "cache_daily.jsonl") }
func (c config) externalPath() string { return filepath.Join(c.dataDir, "cache_external.json") }

func loadConfig() config {
	cfg := config{dataDir: "/data", trainFrom: DefaultTrainFrom}
	if v := os.Getenv("H0019_DATA_DIR"); v != "" {
		cfg.dataDir = v
	}
	if v := os.Getenv("H0019_TRAIN_FROM"); v != "" {
		cfg.trainFrom = v
	}
	return cfg
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("h0019predlog: %v", err)
	}
}

func run(args []string) error {
	cfg := loadConfig()
	cmd := "daemon"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}
	switch cmd {
	case "daemon":
		return runDaemon(cfg)
	case "predict":
		return cmdPredict(cfg, args)
	case "actual":
		return cmdActual(cfg, args)
	case "backfill":
		return cmdBackfill(cfg, args)
	case "report":
		return cmdReport(cfg, args)
	case "stage1":
		return cmdStage1(cfg, args)
	default:
		return fmt.Errorf("unknown command %q (want daemon|predict|actual|backfill|report|stage1)", cmd)
	}
}

// --- shared helpers -------------------------------------------------

func parseDate(s string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02", s, jst)
}

func dateStr(t time.Time) string { return t.In(jst).Format("2006-01-02") }

func todayJST() string { return dateStr(time.Now()) }

func isWeekday(d time.Time) bool {
	wd := d.In(jst).Weekday()
	return wd >= time.Monday && wd <= time.Friday
}

// clockOn returns the JST time hh:mm:ss on the given date string.
func clockOn(date, hhmmss string) time.Time {
	d, _ := parseDate(date)
	var h, m, s int
	fmt.Sscanf(hhmmss, "%d:%d:%d", &h, &m, &s)
	return time.Date(d.Year(), d.Month(), d.Day(), h, m, s, 0, jst)
}

func fptr(v float64) *float64 { return &v }

// --- prediction -----------------------------------------------------

type predictOptions struct {
	date       string
	dryRun     bool // print / scratch only; never the forward log
	supersede  bool
	reason     string
	waitSnap   bool // daemon: sleep until SnapshotAt before ticker fetch
	dataDirSet bool
}

// buildPrediction assembles one prediction row. It never fails just
// because data is missing: missing features are null with a reason,
// and an untrainable model falls back to M0b/M0a, so the forward
// sample (the feature snapshot) is never lost.
func buildPrediction(ctx context.Context, cfg config, src Source, opts predictOptions) (map[string]any, error) {
	date := opts.date
	d, err := parseDate(date)
	if err != nil {
		return nil, err
	}

	ext := loadExternal(ctx, cfg, src)

	// Training rows: cached daily mids strictly before the target
	// date. In mock mode the cache is synthesised in memory.
	cache, err := loadDailyCache(cfg, src, date)
	if err != nil {
		return nil, err
	}
	rows := buildTrainRows(cache, ext, cfg.trainFrom, date)

	// Today's mids up to 09:00 come from bars; the 09:55 endpoint
	// comes from the ticker snapshot (live) or the 09:55 bar open
	// (dry-run / mock reconstruction of a past date).
	todayMids, todayErr := src.DayMids(ctx, date)
	endpoint, endpointErr := endpointMids(ctx, cfg, src, opts, todayMids)
	generatedAt := time.Now().In(jst)

	feats := computeFeatures(date, todayMids, endpoint, rows, ext)
	if todayErr != nil {
		markBarFeaturesMissing(feats, "day_bars_fetch_failed: "+truncate(todayErr.Error(), 160))
	}
	if endpointErr != nil {
		markEndpointFeaturesMissing(feats, "endpoint_fetch_failed: "+truncate(endpointErr.Error(), 160))
	}

	gotobi := isGotobi(d)
	models := fitModels(rows, feats, gotobi)

	fixingStatus, fixingReason := fixingDayStatus(date, ext)

	row := map[string]any{
		"type":                  "prediction",
		"schema_version":        schemaVersion,
		"hypothesis_id":         hypothesisID,
		"hypothesis_rev":        hypothesisRev,
		"date":                  date,
		"generated_at":          generatedAt.Format(time.RFC3339),
		"generated_before_0955": generatedAt.Before(clockOn(date, "09:55:00")),
		"fixing_day_status":     fixingStatus, // fixing | non_fixing | unknown
		"gotobi":                gotobi,
		"features":              feats,
		"feature_order":         featureNames,
		"models":                models,
		"model_version":         modelVersion,
		"mock":                  cfg.mock,
		"dry_run":               opts.dryRun,
	}
	if fixingReason != "" {
		row["fixing_day_reason"] = fixingReason
	}
	if opts.supersede {
		row["superseding"] = true
		row["supersede_reason"] = opts.reason
	}
	return row, nil
}

// endpointMids returns the 09:55-endpoint mid per symbol. Live runs
// for today use the public ticker (known_time < 09:55); past-date
// dry runs use the 09:55 bar open, which is what training rows use.
func endpointMids(ctx context.Context, cfg config, src Source, opts predictOptions, todayMids dayMids) (map[string]endpointVal, error) {
	if opts.date == todayJST() && !cfg.mock {
		if opts.waitSnap {
			if wait := time.Until(clockOn(opts.date, SnapshotAt)); wait > 0 {
				time.Sleep(wait)
			}
		}
		return src.TickerMids(ctx)
	}
	out := map[string]endpointVal{}
	for _, sym := range symbols {
		if m, ok := todayMids.mid(sym, "09:55"); ok {
			out[sym] = endpointVal{Mid: m, Time: clockOn(opts.date, "09:55:00"), Source: "bar_open_0955"}
		}
	}
	if len(out) == 0 {
		return out, fmt.Errorf("no 09:55 bar for %s", opts.date)
	}
	return out, nil
}

func cmdPredict(cfg config, args []string) error {
	fs := flag.NewFlagSet("predict", flag.ContinueOnError)
	date := fs.String("date", todayJST(), "target date YYYY-MM-DD (JST)")
	dataDir := fs.String("data-dir", "", "data directory (default $H0019_DATA_DIR or /data)")
	trainFrom := fs.String("train-from", "", "training start date (default "+DefaultTrainFrom+")")
	mock := fs.Bool("mock", false, "synthetic data; requires explicit --data-dir")
	dryRun := fs.Bool("dry-run", false, "do not append to the forward log; print the row (and write only if --data-dir is given)")
	supersede := fs.Bool("supersede", false, "append a superseding row for a date that already has a prediction")
	reason := fs.String("reason", "", "reason for --supersede")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.dataDir = *dataDir
	}
	if *trainFrom != "" {
		cfg.trainFrom = *trainFrom
	}
	cfg.mock = *mock
	if cfg.mock && *dataDir == "" {
		return fmt.Errorf("--mock requires an explicit --data-dir so synthetic rows never enter the forward log")
	}
	// Forward integrity: a prediction for a past date can never be
	// appended to the forward log (後付け補完禁止). Past dates are
	// dry-run only.
	if *date < todayJST() && !*dryRun && !cfg.mock {
		return fmt.Errorf("refusing to append a prediction for past date %s to the forward log; use --dry-run", *date)
	}
	if *date > todayJST() && !cfg.mock {
		return fmt.Errorf("refusing to predict future date %s", *date)
	}
	if *supersede && *reason == "" {
		return fmt.Errorf("--supersede requires --reason")
	}

	src := newSource(cfg)
	ctx := context.Background()
	row, err := buildPrediction(ctx, cfg, src, predictOptions{
		date: *date, dryRun: *dryRun, supersede: *supersede, reason: *reason,
		dataDirSet: *dataDir != "",
	})
	if err != nil {
		return err
	}
	enc, _ := json.MarshalIndent(row, "", "  ")
	fmt.Println(string(enc))
	if *dryRun && *dataDir == "" {
		return nil
	}
	if err := appendPrediction(cfg, row, *supersede); err != nil {
		return err
	}
	log.Printf("prediction appended for %s", *date)
	return nil
}

func appendPrediction(cfg config, row map[string]any, supersede bool) error {
	date, _ := row["date"].(string)
	existing, err := readLog(cfg.logPath())
	if err != nil {
		return err
	}
	for _, r := range existing {
		if r["type"] == "prediction" && r["date"] == date && !supersede {
			return fmt.Errorf("prediction for %s already recorded (append-only; use --supersede --reason to correct)", date)
		}
	}
	return appendJSONL(cfg.logPath(), row)
}

// --- actual ---------------------------------------------------------

func buildActual(ctx context.Context, cfg config, src Source, date string, supersede bool, reason string) (map[string]any, error) {
	mids, err := src.DayMids(ctx, date)
	row := map[string]any{
		"type":           "actual",
		"schema_version": schemaVersion,
		"hypothesis_id":  hypothesisID,
		"hypothesis_rev": hypothesisRev,
		"date":           date,
		"recorded_at":    time.Now().In(jst).Format(time.RFC3339),
		"mock":           cfg.mock,
		"source":         "gmo_public_klines_5min_bid_ask_open_mid",
	}
	if supersede {
		row["superseding"] = true
		row["supersede_reason"] = reason
	}
	m955, ok1 := mids.mid("USD_JPY", "09:55")
	m1020, ok2 := mids.mid("USD_JPY", "10:20")
	switch {
	case err != nil:
		row["status"] = "missing"
		row["r_sen"] = nil
		row["reason"] = "bars_fetch_failed: " + truncate(err.Error(), 160)
	case !ok1 || !ok2:
		// e.g. 25 Dec: a Japanese fixing day but the FX market is
		// closed, so R does not exist. Recorded as missing, never
		// filled in later from another source.
		row["status"] = "missing"
		row["r_sen"] = nil
		row["reason"] = fmt.Sprintf("bar_missing mid_0955_present=%v mid_1020_present=%v", ok1, ok2)
	default:
		row["status"] = "ok"
		row["mid_0955"] = m955
		row["mid_1020"] = m1020
		row["r_sen"] = (m955 - m1020) * 100
	}
	return row, nil
}

func cmdActual(cfg config, args []string) error {
	fs := flag.NewFlagSet("actual", flag.ContinueOnError)
	date := fs.String("date", todayJST(), "target date YYYY-MM-DD (JST)")
	dataDir := fs.String("data-dir", "", "data directory")
	mock := fs.Bool("mock", false, "synthetic data; requires explicit --data-dir")
	supersede := fs.Bool("supersede", false, "append a superseding actual row")
	reason := fs.String("reason", "", "reason for --supersede")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.dataDir = *dataDir
	}
	cfg.mock = *mock
	if cfg.mock && *dataDir == "" {
		return fmt.Errorf("--mock requires an explicit --data-dir")
	}
	if *supersede && *reason == "" {
		return fmt.Errorf("--supersede requires --reason")
	}
	src := newSource(cfg)
	row, err := buildActual(context.Background(), cfg, src, *date, *supersede, *reason)
	if err != nil {
		return err
	}
	enc, _ := json.MarshalIndent(row, "", "  ")
	fmt.Println(string(enc))
	existing, err := readLog(cfg.logPath())
	if err != nil {
		return err
	}
	for _, r := range existing {
		if r["type"] == "actual" && r["date"] == *date && !*supersede {
			return fmt.Errorf("actual for %s already recorded (use --supersede --reason to correct)", *date)
		}
	}
	return appendJSONL(cfg.logPath(), row)
}

// --- backfill -------------------------------------------------------

func cmdBackfill(cfg config, args []string) error {
	fs := flag.NewFlagSet("backfill", flag.ContinueOnError)
	from := fs.String("from", cfg.trainFrom, "first date YYYY-MM-DD")
	to := fs.String("to", "", "last date YYYY-MM-DD (default yesterday JST)")
	dataDir := fs.String("data-dir", "", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.dataDir = *dataDir
	}
	end := *to
	if end == "" {
		end = dateStr(time.Now().AddDate(0, 0, -1))
	}
	src := newSource(cfg)
	ext := loadExternal(context.Background(), cfg, src)
	n, err := backfillRange(context.Background(), cfg, src, ext, *from, end)
	log.Printf("backfill %s..%s: %d day(s) fetched", *from, end, n)
	return err
}

// backfillRange fills the daily-mid cache for weekdays in [from, to]
// that are not cached yet. Known holidays are cached as skipped
// without spending API calls. Safe to run concurrently with the
// scheduler: cache appends are serialised by cacheMu.
var cacheMu sync.Mutex

func backfillRange(ctx context.Context, cfg config, src Source, ext *externalData, from, to string) (int, error) {
	start, err := parseDate(from)
	if err != nil {
		return 0, err
	}
	end, err := parseDate(to)
	if err != nil {
		return 0, err
	}
	fetched := 0
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if !isWeekday(d) {
			continue
		}
		date := dateStr(d)
		cacheMu.Lock()
		cache, err := readDailyCache(cfg.cachePath())
		cacheMu.Unlock()
		if err != nil {
			return fetched, err
		}
		if _, ok := cache[date]; ok {
			continue
		}
		if status, _ := fixingDayStatus(date, ext); status == "non_fixing" {
			row := dailyCacheRow{Date: date, Status: "holiday_skip", FetchedAt: time.Now().In(jst).Format(time.RFC3339)}
			if err := appendDailyCache(cfg, row); err != nil {
				return fetched, err
			}
			continue
		}
		mids, ferr := src.DayMids(ctx, date)
		row := dailyCacheRow{Date: date, FetchedAt: time.Now().In(jst).Format(time.RFC3339)}
		switch {
		case ferr != nil:
			// Do not cache transient failures; a later run retries.
			log.Printf("backfill %s: %v (will retry next run)", date, ferr)
			continue
		case len(mids) == 0:
			row.Status = "empty" // market closed (e.g. 25 Dec)
		default:
			row.Status = "ok"
			row.Mids = mids
		}
		if err := appendDailyCache(cfg, row); err != nil {
			return fetched, err
		}
		fetched++
		if fetched%50 == 0 {
			log.Printf("backfill progress: %d days fetched, at %s", fetched, date)
		}
	}
	return fetched, nil
}

func appendDailyCache(cfg config, row dailyCacheRow) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	return appendJSONL(cfg.cachePath(), row)
}

// loadDailyCache returns cached daily mids and tops up the most
// recent week if missing (so a prediction never waits for a full
// historical backfill; the training n actually used is recorded).
func loadDailyCache(cfg config, src Source, targetDate string) (map[string]dailyCacheRow, error) {
	if cfg.mock {
		return mockDailyCache(cfg.trainFrom, targetDate), nil
	}
	// Top up [target-10d, target-1d] weekdays that are missing.
	target, err := parseDate(targetDate)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	ext := loadExternal(ctx, cfg, src)
	from := dateStr(target.AddDate(0, 0, -10))
	to := dateStr(target.AddDate(0, 0, -1))
	if _, err := backfillRange(ctx, cfg, src, ext, from, to); err != nil {
		log.Printf("cache top-up: %v (continuing with cached data)", err)
	}
	return readDailyCache(cfg.cachePath())
}

// --- report ---------------------------------------------------------

func cmdReport(cfg config, args []string) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.dataDir = *dataDir
	}
	rows, err := readLog(cfg.logPath())
	if err != nil {
		return err
	}
	// Primary prediction per date = earliest row (superseding rows
	// are audit trail, not a replacement; see README).
	preds := map[string]map[string]any{}
	actuals := map[string]map[string]any{}
	var statuses []map[string]any
	for _, r := range rows {
		date, _ := r["date"].(string)
		switch r["type"] {
		case "prediction":
			if _, ok := preds[date]; !ok {
				preds[date] = r
			}
		case "actual":
			if _, ok := actuals[date]; !ok {
				actuals[date] = r
			}
		case "day_status":
			statuses = append(statuses, r)
		}
	}
	dates := make([]string, 0, len(preds))
	for d := range preds {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	fmt.Println("date        gotobi  m0b_mean  m1_mean   r_sen    err_m1")
	matched, missing := 0, 0
	var seM0b, seM1 float64
	m1n := 0
	for _, d := range dates {
		p := preds[d]
		m0b := modelMean(p, "m0b")
		m1 := modelMean(p, "m1")
		rStr, errStr := "  -", "  -"
		if a, ok := actuals[d]; ok {
			if rv, ok := a["r_sen"].(float64); ok {
				matched++
				rStr = fmt.Sprintf("%7.2f", rv)
				if m0b != nil {
					seM0b += (rv - *m0b) * (rv - *m0b)
				}
				if m1 != nil {
					seM1 += (rv - *m1) * (rv - *m1)
					m1n++
					errStr = fmt.Sprintf("%7.2f", rv-*m1)
				}
			} else {
				missing++
				rStr = "missing"
			}
		}
		fmt.Printf("%s  %-6v  %s  %s  %s  %s\n", d, p["gotobi"], fmtMean(m0b), fmtMean(m1), rStr, errStr)
	}
	fmt.Printf("\npredictions=%d matched_actual=%d missing_actual=%d day_status_rows=%d\n",
		len(dates), matched, missing, len(statuses))
	if matched > 0 {
		fmt.Printf("descriptive only (not the card evaluation): MSE m0b=%.3f", seM0b/float64(matched))
		if m1n > 0 {
			fmt.Printf(" m1=%.3f (n=%d)", seM1/float64(m1n), m1n)
		}
		fmt.Println()
	}
	return nil
}

func modelMean(pred map[string]any, name string) *float64 {
	models, _ := pred["models"].(map[string]any)
	m, _ := models[name].(map[string]any)
	if m == nil {
		return nil
	}
	if v, ok := m["mean"].(float64); ok {
		return &v
	}
	return nil
}

func fmtMean(v *float64) string {
	if v == nil {
		return "      -"
	}
	return fmt.Sprintf("%7.3f", *v)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
