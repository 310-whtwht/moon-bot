package main

import (
	_ "embed"
	"encoding/csv"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Phase 1 feature families of the H-0019 card, in fixed order.
// 13 variables; the order is recorded in every prediction row.
var featureNames = []string{
	"gotobi_dummy",                  // calendar
	"big_day_dummy_25_or_month_end", // calendar
	"quarter_end_month_end_dummy",   // calendar
	"us_event_day_dummy",            // calendar
	"pre_fix_usdjpy_move_sen",       // 09:00 -> 09:55 endpoint
	"cross_yen_move_pct_avg",        // EUR/GBP/AUD JPY 09:00 -> endpoint, mean %
	"eurusd_move_pct",               // EUR/USD 09:00 -> endpoint, %
	"us10y_change_pp",               // latest known US 10y, change vs previous obs
	"cot_yen_pctile_3y",             // published-only, past-3y percentile 0..100
	"oil_level_usd",                 // WTI spot, latest known
	"oil_change_usd",                // change vs previous obs
	"vol20_abs_r_sen",               // mean |R| of previous 20 observed fixing days
	"overnight_usdjpy_move_sen",     // NY close (06:00/07:00 JST) -> 09:00
}

var symbols = []string{"USD_JPY", "EUR_JPY", "GBP_JPY", "AUD_JPY", "EUR_USD"}

// dayMids maps symbol -> "HH:MM" (JST bar open) -> bid/ask open mid.
type dayMids map[string]map[string]float64

func (m dayMids) mid(symbol, hhmm string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[symbol][hhmm]
	return v, ok
}

type endpointVal struct {
	Mid    float64
	Time   time.Time
	Source string // ticker_snapshot | bar_open_0955
}

// featureVal is one snapshot entry. Value is nil when missing, with
// Reason set; missing values are never backfilled later.
type featureVal struct {
	Value     *float64 `json:"value"`
	KnownTime string   `json:"known_time"`
	Source    string   `json:"source"`
	Reason    string   `json:"reason,omitempty"`
	ObsDate   string   `json:"obs_date,omitempty"` // for lagged series (FRED/COT)
}

func fv(v float64, known time.Time, source string) featureVal {
	return featureVal{Value: fptr(v), KnownTime: known.In(jst).Format(time.RFC3339), Source: source}
}

func fvMissing(known time.Time, source, reason string) featureVal {
	return featureVal{KnownTime: known.In(jst).Format(time.RFC3339), Source: source, Reason: reason}
}

// --- calendar -------------------------------------------------------

// rollBackWeekend moves Sat/Sun back to Friday, matching
// research/gotobi/every_day.py exactly (weekends only; Japanese
// holidays are NOT rolled back, so a gotobi date that falls on a
// holiday is simply not a fixing day and the previous business day
// is not re-labelled).
func rollBackWeekend(d time.Time) time.Time {
	for d.Weekday() >= time.Saturday {
		d = d.AddDate(0, 0, -1)
	}
	return d
}

func calendarTargets(year int, month time.Month, days []int) map[string]bool {
	out := map[string]bool{}
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, jst).Day()
	for _, day := range days {
		d := day
		if d == -1 {
			d = last
		}
		out[dateStr(rollBackWeekend(time.Date(year, month, d, 0, 0, 0, 0, jst)))] = true
	}
	return out
}

func isGotobi(d time.Time) bool {
	// A rolled-back date can land in the previous month (e.g. the
	// 5th is a Sunday in a month starting Saturday is impossible,
	// but month-end rollback stays in-month; the 5th rollback can
	// reach the 3rd at earliest). Checking the date's own month and
	// the next month covers every case.
	for _, off := range []int{0, 1} {
		y, m, _ := d.AddDate(0, off, 0).Date()
		if calendarTargets(y, m, []int{5, 10, 15, 20, 25, -1})[dateStr(d)] {
			return true
		}
	}
	return false
}

func isBigDay(d time.Time) bool { // 25th or month-end, rolled back
	for _, off := range []int{0, 1} {
		y, m, _ := d.AddDate(0, off, 0).Date()
		if calendarTargets(y, m, []int{25, -1})[dateStr(d)] {
			return true
		}
	}
	return false
}

func isQuarterEndMonthEnd(d time.Time) bool {
	if int(d.Month())%3 != 0 {
		return false
	}
	y, m, _ := d.Date()
	return calendarTargets(y, m, []int{-1})[dateStr(d)]
}

// US event days: research/events/us_jp_events.csv, copied into this
// package for go:embed (the container has no repo checkout). Keep
// the copy in sync when the research file is extended; dates past
// the file's coverage yield a missing feature, never a guessed 0.
// The dummy marks the JST calendar date of the event timestamp
// (NFP/CPI 21:30/22:30 JST same day; FOMC 03:00/04:00 JST next
// day, i.e. the Tokyo morning after the announcement). BOJ rows in
// the file are not US events and are ignored.
//
//go:embed events.csv
var eventsCSV string

var usEventJSTdates, usEventMin, usEventMax = loadUSEvents()

func loadUSEvents() (map[string]bool, string, string) {
	out := map[string]bool{}
	min, max := "", ""
	r := csv.NewReader(strings.NewReader(eventsCSV))
	recs, err := r.ReadAll()
	if err != nil {
		return out, "", ""
	}
	for _, rec := range recs[1:] {
		if len(rec) < 2 {
			continue
		}
		ev := strings.TrimSpace(rec[1])
		if ev != "us_nfp" && ev != "us_cpi" && ev != "fomc" {
			continue
		}
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(rec[0]))
		if err != nil {
			continue
		}
		d := dateStr(t)
		out[d] = true
		if min == "" || d < min {
			min = d
		}
		if d > max {
			max = d
		}
	}
	return out, min, max
}

// --- fixing-day determination ---------------------------------------

// fixingDayStatus reports "fixing", "non_fixing" (weekend, national
// holiday from the Cabinet Office list, or a bank holiday
// 31 Dec / 2 Jan / 3 Jan) or "unknown" when the holiday list could
// not be fetched and no cache exists. Unknown days are still
// predicted and recorded as unknown; the row is never deleted
// retroactively once the list becomes available.
func fixingDayStatus(date string, ext *externalData) (string, string) {
	d, err := parseDate(date)
	if err != nil {
		return "unknown", "bad_date"
	}
	if !isWeekday(d) {
		return "non_fixing", "weekend"
	}
	if (d.Month() == time.December && d.Day() == 31) ||
		(d.Month() == time.January && (d.Day() == 2 || d.Day() == 3)) {
		return "non_fixing", "bank_holiday"
	}
	if ext == nil || !ext.HolidaysKnown {
		return "unknown", "holiday_list_unavailable"
	}
	if name, ok := ext.Holidays[date]; ok {
		return "non_fixing", "national_holiday:" + name
	}
	return "fixing", ""
}

// --- US DST / NY close ----------------------------------------------

// nyCloseBarHHMM returns the JST bar-open clock time of the
// previous New York close (17:00 ET) on the target date:
// 06:00 JST under EDT, 07:00 JST under EST. On Mondays this is the
// weekly open bar, which is the same clock time.
func nyCloseBarHHMM(d time.Time) string {
	if usDST(d) {
		return "06:00"
	}
	return "07:00"
}

// usDST reports whether US daylight saving is in effect for the
// New York close preceding the JST morning of d. DST runs from the
// second Sunday of March to the first Sunday of November (US local
// dates); the close in question is the US evening before d (JST),
// so evaluating on d-1 in JST terms is the right side of both
// transitions for a Tokyo-morning feature.
func usDST(d time.Time) bool {
	us := d.AddDate(0, 0, -1)
	y := us.Year()
	start := nthWeekday(y, time.March, time.Sunday, 2)
	end := nthWeekday(y, time.November, time.Sunday, 1)
	day := time.Date(us.Year(), us.Month(), us.Day(), 0, 0, 0, 0, jst)
	return !day.Before(start) && day.Before(end)
}

func nthWeekday(year int, month time.Month, wd time.Weekday, n int) time.Time {
	d := time.Date(year, month, 1, 0, 0, 0, 0, jst)
	for d.Weekday() != wd {
		d = d.AddDate(0, 0, 1)
	}
	return d.AddDate(0, 0, 7*(n-1))
}

// --- feature construction -------------------------------------------

type trainRow struct {
	Date     string
	R        float64
	Gotobi   bool
	Features map[string]featureVal
}

// buildTrainRows constructs point-in-time rows for fixing days in
// [from, before) that have an observed R. External series are
// filtered by their conservative known_time rules as of each date,
// so using today's download for history does not leak the future
// (FRED vintage revisions aside; see README).
func buildTrainRows(cache map[string]dailyCacheRow, ext *externalData, from, before string) []trainRow {
	dates := make([]string, 0, len(cache))
	for d := range cache {
		if d >= from && d < before {
			dates = append(dates, d)
		}
	}
	sort.Strings(dates)
	var rows []trainRow
	var priorR []float64 // observed R of previous fixing days, in order
	for _, date := range dates {
		if status, _ := fixingDayStatus(date, ext); status == "non_fixing" {
			continue
		}
		mids := cache[date].Mids
		m955, ok1 := mids.mid("USD_JPY", "09:55")
		m1020, ok2 := mids.mid("USD_JPY", "10:20")
		if !ok1 || !ok2 {
			continue // R unobserved (e.g. 25 Dec); not a training row
		}
		endpoint := map[string]endpointVal{}
		for _, sym := range symbols {
			if m, ok := mids.mid(sym, "09:55"); ok {
				endpoint[sym] = endpointVal{Mid: m, Time: clockOn(date, "09:55:00"), Source: "bar_open_0955"}
			}
		}
		feats := computeFeaturesWithPrior(date, mids, endpoint, priorR, ext)
		d, _ := parseDate(date)
		r := (m955 - m1020) * 100
		rows = append(rows, trainRow{Date: date, R: r, Gotobi: isGotobi(d), Features: feats})
		priorR = append(priorR, r)
	}
	return rows
}

func computeFeatures(date string, mids dayMids, endpoint map[string]endpointVal, history []trainRow, ext *externalData) map[string]featureVal {
	priorR := make([]float64, len(history))
	for i, r := range history {
		priorR[i] = r.R
	}
	return computeFeaturesWithPrior(date, mids, endpoint, priorR, ext)
}

func computeFeaturesWithPrior(date string, mids dayMids, endpoint map[string]endpointVal, priorR []float64, ext *externalData) map[string]featureVal {
	d, _ := parseDate(date)
	out := map[string]featureVal{}
	calKnown := clockOn(date, "00:00:00") // schedule known well in advance

	bool01 := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	out["gotobi_dummy"] = fv(bool01(isGotobi(d)), calKnown, "calendar_weekend_rollback")
	out["big_day_dummy_25_or_month_end"] = fv(bool01(isBigDay(d)), calKnown, "calendar_weekend_rollback")
	out["quarter_end_month_end_dummy"] = fv(bool01(isQuarterEndMonthEnd(d)), calKnown, "calendar_weekend_rollback")
	if date < usEventMin || date > usEventMax {
		out["us_event_day_dummy"] = fvMissing(calKnown, "events_csv_embedded",
			fmt.Sprintf("events_csv_coverage_%s_to_%s", usEventMin, usEventMax))
	} else {
		out["us_event_day_dummy"] = fv(bool01(usEventJSTdates[date]), calKnown, "events_csv_embedded_jst_date")
	}

	// Price-move features. Start = 09:00 bar open mid; endpoint =
	// ticker snapshot just before 09:55 (live) or 09:55 bar open
	// (training / dry-run). See README for why the live endpoint is
	// the ticker: the 09:55 bar open is not known before 09:55.
	moveSen := func(sym string) (float64, endpointVal, bool) {
		start, ok1 := mids.mid(sym, "09:00")
		ep, ok2 := endpoint[sym]
		if !ok1 || !ok2 {
			return 0, ep, false
		}
		return (ep.Mid - start) * 100, ep, true
	}
	movePct := func(sym string) (float64, endpointVal, bool) {
		start, ok1 := mids.mid(sym, "09:00")
		ep, ok2 := endpoint[sym]
		if !ok1 || !ok2 || start == 0 {
			return 0, ep, false
		}
		return (ep.Mid/start - 1) * 100, ep, true
	}

	if v, ep, ok := moveSen("USD_JPY"); ok {
		out["pre_fix_usdjpy_move_sen"] = fv(v, ep.Time, "gmo_0900_bar_to_"+ep.Source)
	} else {
		out["pre_fix_usdjpy_move_sen"] = fvMissing(clockOn(date, "09:55:00"), "gmo_bars", "usd_jpy_0900_or_endpoint_missing")
	}

	crossSyms := []string{"EUR_JPY", "GBP_JPY", "AUD_JPY"}
	sum, n := 0.0, 0
	var crossEp endpointVal
	for _, sym := range crossSyms {
		if v, ep, ok := movePct(sym); ok {
			sum += v
			n++
			crossEp = ep
		}
	}
	if n == len(crossSyms) {
		out["cross_yen_move_pct_avg"] = fv(sum/float64(n), crossEp.Time, "gmo_0900_bar_to_"+crossEp.Source)
	} else {
		out["cross_yen_move_pct_avg"] = fvMissing(clockOn(date, "09:55:00"), "gmo_bars",
			fmt.Sprintf("cross_bars_present_%d_of_3", n))
	}

	if v, ep, ok := movePct("EUR_USD"); ok {
		out["eurusd_move_pct"] = fv(v, ep.Time, "gmo_0900_bar_to_"+ep.Source)
	} else {
		out["eurusd_move_pct"] = fvMissing(clockOn(date, "09:55:00"), "gmo_bars", "eur_usd_0900_or_endpoint_missing")
	}

	// Lagged external series (conservative known_time; see sources.go).
	out["us10y_change_pp"] = fredChangeFeature(ext, "us10y", date)
	oilLevel, oilChange := fredLevelChangeFeatures(ext, "oil", date)
	out["oil_level_usd"] = oilLevel
	out["oil_change_usd"] = oilChange
	out["cot_yen_pctile_3y"] = cotFeature(ext, date)

	// Volatility: mean |R| over the previous 20 observed fixing
	// days. Known once the most recent prior R is observed
	// (its 10:20 bar); recorded known_time is that morning's
	// 10:20 approximated as target-date 00:00 when the exact prior
	// date is not tracked here -- still strictly before 09:55.
	if len(priorR) >= 20 {
		s := 0.0
		for _, r := range priorR[len(priorR)-20:] {
			if r < 0 {
				r = -r
			}
			s += r
		}
		out["vol20_abs_r_sen"] = fv(s/20, calKnown, "prior_20_observed_r")
	} else {
		out["vol20_abs_r_sen"] = fvMissing(calKnown, "prior_20_observed_r",
			fmt.Sprintf("prior_r_count_%d_lt_20", len(priorR)))
	}

	// Overnight: NY close bar -> 09:00 bar, sen.
	startHHMM := nyCloseBarHHMM(d)
	start, ok1 := mids.mid("USD_JPY", startHHMM)
	m900, ok2 := mids.mid("USD_JPY", "09:00")
	if ok1 && ok2 {
		out["overnight_usdjpy_move_sen"] = fv((m900-start)*100, clockOn(date, "09:00:00"),
			"gmo_bar_"+strings.Replace(startHHMM, ":", "", 1)+"_to_0900")
	} else {
		out["overnight_usdjpy_move_sen"] = fvMissing(clockOn(date, "09:00:00"), "gmo_bars",
			"overnight_start_or_0900_bar_missing")
	}
	return out
}

func markBarFeaturesMissing(feats map[string]featureVal, reason string) {
	for _, name := range []string{"pre_fix_usdjpy_move_sen", "cross_yen_move_pct_avg", "eurusd_move_pct", "overnight_usdjpy_move_sen"} {
		f := feats[name]
		f.Value = nil
		f.Reason = reason
		feats[name] = f
	}
}

func markEndpointFeaturesMissing(feats map[string]featureVal, reason string) {
	for _, name := range []string{"pre_fix_usdjpy_move_sen", "cross_yen_move_pct_avg", "eurusd_move_pct"} {
		f := feats[name]
		if f.Value == nil {
			f.Reason = reason
			feats[name] = f
		}
	}
}

// --- lagged series as-of --------------------------------------------

// fredLagDays is the conservative publication lag applied to FRED
// daily series (DGS10, DCOILWTICO) in both training reconstruction
// and live prediction, so the two are identical by construction:
// an observation dated D is treated as known at D+5 00:00 JST.
// The true release is usually earlier (next US business day for
// DGS10, a few days for EIA oil via FRED), but holiday-shifted
// releases make a shorter fixed lag unsafe around US holidays;
// +5 calendar days is safe in all cases checked. The feature is
// therefore the change between the two latest *provably known*
// observations, which lags the freshest print by design.
const fredLagDays = 5

// cotLagDays: COT positions are as of Tuesday and published Friday
// afternoon US time (Saturday JST), occasionally delayed to Monday
// US time around holidays. Treating a report dated D (Tuesday) as
// known at D+7 00:00 JST (the following Tuesday) is safe even for
// delayed releases. Existing research (research/cot) uses +6 days
// (Monday); +7 is the conservative choice for a forward log whose
// known_time claims will be audited.
const cotLagDays = 7

func fredAsOf(ext *externalData, series, date string) (latest, prev *obs, errReason string) {
	if ext == nil {
		return nil, nil, "external_unavailable"
	}
	if e, ok := ext.Errors[series]; ok && len(ext.series(series)) == 0 {
		return nil, nil, "fetch_failed: " + truncate(e, 120)
	}
	var usable []obs
	for _, o := range ext.series(series) {
		od, err := parseDate(o.Date)
		if err != nil {
			continue
		}
		if dateStr(od.AddDate(0, 0, fredLagDays)) <= date {
			usable = append(usable, o)
		}
	}
	if len(usable) < 2 {
		return nil, nil, fmt.Sprintf("usable_obs_%d_lt_2", len(usable))
	}
	sort.Slice(usable, func(i, j int) bool { return usable[i].Date < usable[j].Date })
	return &usable[len(usable)-1], &usable[len(usable)-2], ""
}

func fredKnownTime(o *obs) time.Time {
	od, _ := parseDate(o.Date)
	return od.AddDate(0, 0, fredLagDays)
}

func fredChangeFeature(ext *externalData, series, date string) featureVal {
	latest, prev, reason := fredAsOf(ext, series, date)
	if reason != "" {
		return fvMissing(clockOn(date, "00:00:00"), "fred_"+series, reason)
	}
	f := fv(latest.Value-prev.Value, fredKnownTime(latest), "fred_"+series+"_lag5d")
	f.ObsDate = latest.Date
	return f
}

func fredLevelChangeFeatures(ext *externalData, series, date string) (featureVal, featureVal) {
	latest, prev, reason := fredAsOf(ext, series, date)
	if reason != "" {
		m := fvMissing(clockOn(date, "00:00:00"), "fred_"+series, reason)
		return m, m
	}
	level := fv(latest.Value, fredKnownTime(latest), "fred_"+series+"_lag5d")
	level.ObsDate = latest.Date
	change := fv(latest.Value-prev.Value, fredKnownTime(latest), "fred_"+series+"_lag5d")
	change.ObsDate = latest.Date
	return level, change
}

func cotFeature(ext *externalData, date string) featureVal {
	if ext == nil || len(ext.COT) == 0 {
		reason := "cot_unavailable"
		if ext != nil {
			if e, ok := ext.Errors["cot"]; ok {
				reason = "fetch_failed: " + truncate(e, 120)
			}
		}
		return fvMissing(clockOn(date, "00:00:00"), "cftc_cot_yen", reason)
	}
	var usable []cotObs
	for _, c := range ext.COT {
		rd, err := parseDate(c.ReportDate)
		if err != nil {
			continue
		}
		if dateStr(rd.AddDate(0, 0, cotLagDays)) <= date {
			usable = append(usable, c)
		}
	}
	if len(usable) < 52 {
		return fvMissing(clockOn(date, "00:00:00"), "cftc_cot_yen",
			fmt.Sprintf("usable_reports_%d_lt_52", len(usable)))
	}
	sort.Slice(usable, func(i, j int) bool { return usable[i].ReportDate < usable[j].ReportDate })
	window := usable
	if len(window) > 156 { // past 3 years of weekly reports
		window = window[len(window)-156:]
	}
	latest := window[len(window)-1]
	below := 0
	for _, c := range window[:len(window)-1] {
		if c.NetRatio < latest.NetRatio {
			below++
		}
	}
	pct := 100 * float64(below) / float64(len(window)-1)
	rd, _ := parseDate(latest.ReportDate)
	f := fv(pct, rd.AddDate(0, 0, cotLagDays), "cftc_cot_yen_lag7d")
	f.ObsDate = latest.ReportDate
	return f
}

// parseFloatLoose parses FRED/CFTC numeric strings.
func parseFloatLoose(s string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(s), 64)
}
