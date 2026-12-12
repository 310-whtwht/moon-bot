package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/gmofx"
	"github.com/moomoo-trading/core/market"
)

// Data sources. Availability verified 2026-12-13 (see README):
//   - GMO Coin FX public REST (no auth): 5-min BID/ASK klines for
//     USD_JPY, EUR_JPY, GBP_JPY, AUD_JPY and EUR_USD, back to at
//     least 2023-10-30; public ticker for the 09:54:30 snapshot.
//   - FRED fredgraph.csv (no key): DGS10 (US 10y), DCOILWTICO
//     (WTI spot). Applied with a conservative +5d known_time lag.
//   - CFTC public reporting API (no key): yen futures COT
//     (market code 097741), same series as research/cot. Applied
//     with a conservative +7d known_time lag.
//   - Cabinet Office holiday CSV (Shift_JIS; dates are ASCII).
// No paid data, no credentials anywhere.

type obs struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

type cotObs struct {
	ReportDate string  `json:"report_date"`
	NetRatio   float64 `json:"net_ratio"` // (noncomm long-short)/open interest
}

type externalData struct {
	US10Y         []obs             `json:"us10y"`
	Oil           []obs             `json:"oil"`
	COT           []cotObs          `json:"cot"`
	Holidays      map[string]string `json:"holidays"` // date -> name (may be mojibake-free ASCII fallback)
	HolidaysKnown bool              `json:"holidays_known"`
	FetchedAt     string            `json:"fetched_at"`
	Errors        map[string]string `json:"errors,omitempty"`
	FromCache     bool              `json:"from_cache,omitempty"`
}

func (e *externalData) series(name string) []obs {
	switch name {
	case "us10y":
		return e.US10Y
	case "oil":
		return e.Oil
	}
	return nil
}

type Source interface {
	// DayMids returns bid/ask-open mids at the bar times this
	// program needs for one JST date. Empty (non-nil) map means
	// the market was closed that day.
	DayMids(ctx context.Context, date string) (dayMids, error)
	TickerMids(ctx context.Context) (map[string]endpointVal, error)
	External(ctx context.Context) (*externalData, error)
}

func newSource(cfg config) Source {
	if cfg.mock {
		return mockSource{}
	}
	return &realSource{gmo: gmofx.New(gmofx.Options{}), http: &http.Client{Timeout: 30 * time.Second}}
}

// needed bar-open clock times (JST) per symbol.
func neededTimes(symbol string) []string {
	if symbol == "USD_JPY" {
		return []string{"06:00", "07:00", "09:00", "09:55", "10:20"}
	}
	return []string{"09:00", "09:55"}
}

type realSource struct {
	gmo  *gmofx.Client
	http *http.Client
}

func (s *realSource) DayMids(ctx context.Context, date string) (dayMids, error) {
	d, err := parseDate(date)
	if err != nil {
		return nil, err
	}
	// GMO trading date T runs 06:00 JST on T to 06:00 JST on T+1.
	from := time.Date(d.Year(), d.Month(), d.Day(), 6, 0, 0, 0, jst)
	to := from.AddDate(0, 0, 1)
	out := dayMids{}
	for _, sym := range symbols {
		want := map[string]bool{}
		for _, t := range neededTimes(sym) {
			want[t] = true
		}
		bid := map[string]float64{}
		ask := map[string]float64{}
		for _, pt := range []market.PriceType{market.PriceBid, market.PriceAsk} {
			bars, err := s.gmo.Bars(ctx, broker.BarsRequest{
				Symbol: sym, Timeframe: market.TF5Min, PriceType: pt, From: from, To: to,
			})
			if err != nil {
				if err == broker.ErrNoData {
					continue // closed day: empty chunk
				}
				return nil, fmt.Errorf("gmo bars %s %s %s: %w", sym, pt, date, err)
			}
			for _, b := range bars {
				hhmm := b.OpenTime.In(jst).Format("15:04")
				if !want[hhmm] || dateStr(b.OpenTime) != date {
					continue
				}
				v, _ := b.Open.Float64()
				if pt == market.PriceBid {
					bid[hhmm] = v
				} else {
					ask[hhmm] = v
				}
			}
		}
		mids := map[string]float64{}
		for hhmm, bv := range bid {
			if av, ok := ask[hhmm]; ok {
				mids[hhmm] = (bv + av) / 2
			}
		}
		if len(mids) > 0 {
			out[sym] = mids
		}
	}
	return out, nil
}

func (s *realSource) TickerMids(ctx context.Context) (map[string]endpointVal, error) {
	ticks, err := s.gmo.Ticks(ctx)
	if err != nil {
		return nil, fmt.Errorf("gmo ticker: %w", err)
	}
	want := map[string]bool{}
	for _, sym := range symbols {
		want[sym] = true
	}
	out := map[string]endpointVal{}
	for _, t := range ticks {
		if !want[t.Key.Symbol] {
			continue
		}
		bid, _ := t.Bid.Float64()
		ask, _ := t.Ask.Float64()
		out[t.Key.Symbol] = endpointVal{
			Mid: (bid + ask) / 2, Time: t.Time, Source: "ticker_snapshot",
		}
	}
	if len(out) == 0 {
		return out, fmt.Errorf("gmo ticker returned none of %v", symbols)
	}
	return out, nil
}

func (s *realSource) External(ctx context.Context) (*externalData, error) {
	ext := &externalData{
		Holidays:  map[string]string{},
		FetchedAt: time.Now().In(jst).Format(time.RFC3339),
		Errors:    map[string]string{},
	}
	if series, err := s.fetchFRED(ctx, "DGS10"); err != nil {
		ext.Errors["us10y"] = err.Error()
	} else {
		ext.US10Y = series
	}
	if series, err := s.fetchFRED(ctx, "DCOILWTICO"); err != nil {
		ext.Errors["oil"] = err.Error()
	} else {
		ext.Oil = series
	}
	if cot, err := s.fetchCOT(ctx); err != nil {
		ext.Errors["cot"] = err.Error()
	} else {
		ext.COT = cot
	}
	if holidays, err := s.fetchHolidays(ctx); err != nil {
		ext.Errors["holidays"] = err.Error()
	} else {
		ext.Holidays = holidays
		ext.HolidaysKnown = true
	}
	return ext, nil
}

func (s *realSource) get(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "moon-bot-h0019predlog/1.0 (research prediction log)")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: http %d", rawURL, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

func (s *realSource) fetchFRED(ctx context.Context, id string) ([]obs, error) {
	// cosd far enough back for change/level at the 2023-10 start.
	u := "https://fred.stlouisfed.org/graph/fredgraph.csv?id=" + id + "&cosd=2022-01-01"
	body, err := s.get(ctx, u)
	if err != nil {
		return nil, err
	}
	r := csv.NewReader(strings.NewReader(string(body)))
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("fred %s csv: %w", id, err)
	}
	var out []obs
	for _, rec := range recs[1:] {
		if len(rec) < 2 {
			continue
		}
		v, err := parseFloatLoose(rec[1])
		if err != nil {
			continue // "." for missing observations
		}
		out = append(out, obs{Date: strings.TrimSpace(rec[0]), Value: v})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("fred %s: no observations", id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

func (s *realSource) fetchCOT(ctx context.Context) ([]cotObs, error) {
	q := url.Values{}
	q.Set("$where", "cftc_contract_market_code='097741'")
	q.Set("$order", "report_date_as_yyyy_mm_dd")
	q.Set("$limit", "50000")
	q.Set("$select", "report_date_as_yyyy_mm_dd,noncomm_positions_long_all,noncomm_positions_short_all,open_interest_all")
	u := "https://publicreporting.cftc.gov/resource/6dca-aqww.json?" + q.Encode()
	body, err := s.get(ctx, u)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ReportDate string `json:"report_date_as_yyyy_mm_dd"`
		Long       string `json:"noncomm_positions_long_all"`
		Short      string `json:"noncomm_positions_short_all"`
		OpenInt    string `json:"open_interest_all"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("cftc cot json: %w", err)
	}
	var out []cotObs
	for _, r := range rows {
		long, err1 := parseFloatLoose(r.Long)
		short, err2 := parseFloatLoose(r.Short)
		oi, err3 := parseFloatLoose(r.OpenInt)
		if err1 != nil || err2 != nil || err3 != nil || oi == 0 || len(r.ReportDate) < 10 {
			continue
		}
		out = append(out, cotObs{ReportDate: r.ReportDate[:10], NetRatio: (long - short) / oi})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("cftc cot: no rows")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ReportDate < out[j].ReportDate })
	return out, nil
}

func (s *realSource) fetchHolidays(ctx context.Context) (map[string]string, error) {
	body, err := s.get(ctx, "https://www8.cao.go.jp/chosei/shukujitsu/syukujitsu.csv")
	if err != nil {
		return nil, err
	}
	// Shift_JIS file; the date column is ASCII. Holiday names are
	// kept as raw bytes converted lossily -- they are only used as
	// a human-readable reason string.
	out := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ",", 2)
		if len(parts) < 1 {
			continue
		}
		t, err := time.Parse("2006/1/2", strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		name := "holiday"
		if len(parts) == 2 {
			// Keep only printable ASCII; Japanese names in
			// Shift_JIS would be mojibake in JSON.
			var b strings.Builder
			for _, c := range parts[1] {
				if c >= 0x20 && c < 0x7f {
					b.WriteRune(c)
				}
			}
			if s := strings.TrimSpace(b.String()); s != "" {
				name = s
			}
		}
		out[t.Format("2006-01-02")] = name
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("cabinet office holidays: no rows parsed")
	}
	return out, nil
}

// loadExternal fetches external data, caches the last good copy,
// and falls back to the cache per-series on failure. The as-of lag
// rules in features.go make cached (newer) data safe for training
// reconstruction.
func loadExternal(ctx context.Context, cfg config, src Source) *externalData {
	ext, err := src.External(ctx)
	if err != nil {
		log.Printf("external fetch: %v", err)
		ext = &externalData{Holidays: map[string]string{}, Errors: map[string]string{"external": err.Error()}}
	}
	if cfg.mock {
		return ext
	}
	cached := readExternalCache(cfg.externalPath())
	if cached != nil {
		merged := false
		if len(ext.US10Y) == 0 && len(cached.US10Y) > 0 {
			ext.US10Y = cached.US10Y
			merged = true
		}
		if len(ext.Oil) == 0 && len(cached.Oil) > 0 {
			ext.Oil = cached.Oil
			merged = true
		}
		if len(ext.COT) == 0 && len(cached.COT) > 0 {
			ext.COT = cached.COT
			merged = true
		}
		if !ext.HolidaysKnown && cached.HolidaysKnown {
			ext.Holidays = cached.Holidays
			ext.HolidaysKnown = true
			merged = true
		}
		ext.FromCache = merged
	}
	if len(ext.US10Y) > 0 || len(ext.COT) > 0 || ext.HolidaysKnown {
		if err := writeExternalCache(cfg.externalPath(), ext); err != nil {
			log.Printf("external cache write: %v", err)
		}
	}
	return ext
}

func readExternalCache(path string) *externalData {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ext externalData
	if err := json.Unmarshal(body, &ext); err != nil {
		return nil
	}
	if ext.Holidays == nil {
		ext.Holidays = map[string]string{}
	}
	if ext.Errors == nil {
		ext.Errors = map[string]string{}
	}
	return &ext
}

func writeExternalCache(path string, ext *externalData) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	body, err := json.Marshal(ext)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
