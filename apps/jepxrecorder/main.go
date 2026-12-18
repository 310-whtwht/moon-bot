package main

// JEPX recorder daemon for H-0024. Every day at 18:30 JST it fetches
// the JEPX spot-market CSV once (retries at 19:30 and 20:30 on
// failure, max 3 GETs/day) and appends one row for tomorrow's
// delivery date to jepx_log.jsonl (append-only). Tomorrow's prices
// are published the day before, so known_time (conservatively the
// fetch time) is always before the 09:55 nakane fixing.
// Rows for past dates are mechanically refused: no backfilling.
//
// Source: 日本卸電力取引所 (JEPX) https://www.jepx.jp/
// Terms checked 2026-12-13: attribution required; automated access
// is neither permitted nor prohibited in writing. One small GET
// per day only.
//
// Modes:
//   (default)  daemon
//   smoke      fetch tomorrow once, print the row, append nothing
//
// Env: JEPX_DATA_DIR (default ./jepx-data)

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var jst = time.FixedZone("JST", 9*60*60)

const (
	sourceName = "日本卸電力取引所（JEPX）スポット市場公表データ https://www.jepx.jp/"
	defVersion = "v1"
	userAgent  = "moon-bot-jepx-recorder/1.0 (personal research; 1 req/day)"
)

// CSV column indices (verified 2026-12-13 against spot_2026.csv):
// 0 年月日, 1 時刻コード, 5 システムプライス, 8 エリアプライス東京.
const (
	colDate   = 0
	colSlot   = 1
	colSystem = 5
	colTokyo  = 8
)

type Row struct {
	Date      string `json:"date"` // delivery date = nakane fixing day key
	DayStatus string `json:"day_status"`
	FetchedAt string `json:"fetched_at"`
	KnownTime string `json:"known_time"`
	// Measurement-semantics stage 2 (2026-12-18 design). StoredAt is
	// stamped by appendRow just before append+fsync; rows recorded
	// before the change have no stored_at. PublishedAt is the CSV
	// response Last-Modified time when the server sends one (the CSV
	// itself carries no publication timestamp).
	StoredAt          string            `json:"stored_at,omitempty"`
	PublishedAt       string            `json:"published_at,omitempty"`
	Source            string            `json:"source"`
	DefinitionVersion string            `json:"definition_version"`
	TokyoMeanYenKwh   *float64          `json:"tokyo_mean_yen_kwh"`
	TokyoChangePct    *float64          `json:"tokyo_change_pct"`
	SystemMeanYenKwh  *float64          `json:"system_mean_yen_kwh_aux"`
	TokyoMaxYenKwh    *float64          `json:"tokyo_max_yen_kwh_aux"`
	Missing           map[string]string `json:"missing,omitempty"`
}

func dataDir() string {
	if d := os.Getenv("JEPX_DATA_DIR"); d != "" {
		return d
	}
	return "./jepx-data"
}

func logPath() string { return filepath.Join(dataDir(), "jepx_log.jsonl") }

// fiscalYear returns the JEPX fiscal year (Apr-Mar) containing date.
func fiscalYear(t time.Time) int {
	if t.Month() >= time.April {
		return t.Year()
	}
	return t.Year() - 1
}

func csvURL(delivery time.Time) string {
	return fmt.Sprintf("https://www.jepx.jp/market/excel/spot_%d.csv", fiscalYear(delivery))
}

type dayPrices struct {
	tokyo  []float64
	system []float64
}

// parseCSV extracts the 48 half-hour prices for delivery and the
// previous day from the fiscal-year CSV (Shift_JIS; only ASCII
// numeric/date fields are read, by fixed column index).
func parseCSV(body []byte, delivery time.Time) (cur, prev *dayPrices, err error) {
	want := delivery.Format("2006/01/02")
	wantPrev := delivery.AddDate(0, 0, -1).Format("2006/01/02")
	cur, prev = &dayPrices{}, &dayPrices{}
	for _, line := range strings.Split(string(body), "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), ",")
		if len(f) <= colTokyo {
			continue
		}
		var dst *dayPrices
		switch f[colDate] {
		case want:
			dst = cur
		case wantPrev:
			dst = prev
		default:
			continue
		}
		slot, e := strconv.Atoi(f[colSlot])
		if e != nil || slot < 1 || slot > 48 {
			continue
		}
		tokyo, e1 := strconv.ParseFloat(f[colTokyo], 64)
		system, e2 := strconv.ParseFloat(f[colSystem], 64)
		if e1 != nil || e2 != nil {
			return nil, nil, fmt.Errorf("unparsable price on %s slot %d", f[colDate], slot)
		}
		dst.tokyo = append(dst.tokyo, tokyo)
		dst.system = append(dst.system, system)
	}
	if len(cur.tokyo) != 48 {
		return nil, nil, fmt.Errorf("delivery %s: got %d slots, want 48 (not published yet?)", want, len(cur.tokyo))
	}
	if len(prev.tokyo) != 48 {
		prev = nil // e.g. Apr 1: previous day lives in the prior fiscal-year file
	}
	return cur, prev, nil
}

func mean(xs []float64) float64 {
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func buildRow(delivery, now time.Time, cur, prev *dayPrices) Row {
	tm := mean(cur.tokyo)
	sm := mean(cur.system)
	mx := cur.tokyo[0]
	for _, x := range cur.tokyo {
		if x > mx {
			mx = x
		}
	}
	r := Row{
		Date:              delivery.Format("2006-01-02"),
		DayStatus:         "ok",
		FetchedAt:         now.Format(time.RFC3339),
		KnownTime:         now.Format(time.RFC3339),
		Source:            sourceName,
		DefinitionVersion: defVersion,
		TokyoMeanYenKwh:   &tm,
		SystemMeanYenKwh:  &sm,
		TokyoMaxYenKwh:    &mx,
	}
	if prev != nil {
		pm := mean(prev.tokyo)
		if pm != 0 {
			ch := (tm - pm) / pm * 100
			r.TokyoChangePct = &ch
		}
	}
	if r.TokyoChangePct == nil {
		r.Missing = map[string]string{"tokyo_change_pct": "previous delivery day not in same fiscal-year CSV"}
	}
	return r
}

func missedRow(delivery, now time.Time, reason string) Row {
	return Row{
		Date:              delivery.Format("2006-01-02"),
		DayStatus:         "missed",
		FetchedAt:         now.Format(time.RFC3339),
		KnownTime:         now.Format(time.RFC3339),
		Source:            sourceName,
		DefinitionVersion: defVersion,
		Missing:           map[string]string{"all": reason},
	}
}

func fetchRow(ctx context.Context, delivery, now time.Time) (Row, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, csvURL(delivery), nil)
	if err != nil {
		return Row{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return Row{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Row{}, fmt.Errorf("JEPX CSV HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return Row{}, err
	}
	cur, prev, err := parseCSV(body, delivery)
	if err != nil {
		return Row{}, err
	}
	row := buildRow(delivery, now, cur, prev)
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			row.PublishedAt = t.In(jst).Format(time.RFC3339)
		}
	}
	return row, nil
}

func readRows(path string) ([]Row, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []Row
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var r Row
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("corrupt log line: %w", err)
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// appendRow refuses past dates and dates beyond tomorrow: forward
// data cannot be backfilled after the fact.
func appendRow(path string, row Row, now time.Time) error {
	today := now.In(jst).Format("2006-01-02")
	tomorrow := now.In(jst).AddDate(0, 0, 1).Format("2006-01-02")
	if row.Date != today && row.Date != tomorrow {
		return fmt.Errorf("refusing to append row for %s (today is %s): no backfilling", row.Date, today)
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

func hasRow(rows []Row, date string) bool {
	for _, r := range rows {
		if r.Date == date {
			return true
		}
	}
	return false
}

// attemptSlots are the JST times at which a fetch is tried (max 3/day).
var attemptSlots = []string{"18:30", "19:30", "20:30"}

var lastAttempt string // "2006-01-02 18:30" of the last fetch attempt

func tick(ctx context.Context, now time.Time) {
	now = now.In(jst)
	delivery := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, jst).AddDate(0, 0, 1)
	rows, err := readRows(logPath())
	if err != nil {
		log.Printf("read log: %v", err)
		return
	}
	if hasRow(rows, delivery.Format("2006-01-02")) {
		return
	}
	hm := now.Format("15:04")
	slot := ""
	for _, s := range attemptSlots {
		if hm >= s {
			slot = s
		}
	}
	if slot == "" {
		return // before 18:30; tomorrow's prices may not be published yet
	}
	key := now.Format("2006-01-02") + " " + slot
	if key == lastAttempt {
		return
	}
	lastAttempt = key
	row, err := fetchRow(ctx, delivery, now)
	if err != nil {
		log.Printf("fetch %s (slot %s): %v", delivery.Format("2006-01-02"), slot, err)
		if slot == attemptSlots[len(attemptSlots)-1] {
			mr := missedRow(delivery, now, "fetch failed at all attempt slots: "+err.Error())
			if e := appendRow(logPath(), mr, now); e != nil {
				log.Printf("append missed: %v", e)
			}
		}
		return
	}
	if err := appendRow(logPath(), row, now); err != nil {
		log.Printf("append: %v", err)
		return
	}
	log.Printf("recorded %s tokyo_mean=%.2f change_pct=%v", row.Date, *row.TokyoMeanYenKwh, row.TokyoChangePct)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	now := time.Now().In(jst)
	if len(os.Args) > 1 && os.Args[1] == "smoke" {
		delivery := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, jst).AddDate(0, 0, 1)
		row, err := fetchRow(ctx, delivery, now)
		if err != nil {
			log.Fatalf("smoke: %v", err)
		}
		enc, _ := json.MarshalIndent(row, "", "  ")
		fmt.Println(string(enc))
		return
	}
	log.Printf("jepxrecorder start; daily fetch slots %v JST, log=%s", attemptSlots, logPath())
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	tick(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			log.Printf("jepxrecorder stop")
			return
		case n := <-t.C:
			tick(ctx, n)
		}
	}
}
