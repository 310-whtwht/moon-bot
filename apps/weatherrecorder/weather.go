package main

// Tokyo weather snapshot for hypothesis H-0023 (weather x nakane flow).
//
// Data source: Japan Meteorological Agency website JSON (no official
// Web API; the same JSON the JMA site loads). Use is under the Public
// Data License v1.0 with attribution: 出典：気象庁ホームページ
// (https://www.jma.go.jp/). The JSON shape is not guaranteed and may
// change without notice; fetch/parse failures are recorded as missing
// values with reasons, never silently dropped, and the recorder stops
// producing features rather than guessing.
//
// One snapshot per weekday at 09:40 JST, so every value is known
// before the 09:55 fixing (known_time < 09:55). Fetching is 4 small
// GETs per day, far below any rate concern.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	forecastURL     = "https://www.jma.go.jp/bosai/forecast/data/forecast/130000.json"
	warningURL      = "https://www.jma.go.jp/bosai/warning/data/warning/130000.json"
	amedasLatestURL = "https://www.jma.go.jp/bosai/amedas/data/latest_time.txt"
	amedasMapBase   = "https://www.jma.go.jp/bosai/amedas/data/map/"

	tokyoAreaCode = "130010" // 東京地方
	amedasTokyo   = "44132"  // 東京（千代田区北の丸公園）
	userAgent     = "moon-bot-weather-recorder/1.0 (personal research; H-0023)"
)

// Snapshot is one append-only JSONL row. Pointer fields stay null in
// JSON when the value could not be obtained; Missing explains why.
type Snapshot struct {
	Type              string `json:"type"` // "snapshot" | "day_status"
	Date              string `json:"date"` // JST YYYY-MM-DD, join key with H-0019 log
	CandidateID       string `json:"candidate_id"`
	DefinitionVersion int    `json:"definition_version"`
	FetchedAt         string `json:"fetched_at"` // RFC3339 JST
	KnownTime         string `json:"known_time"` // = FetchedAt; all inputs published before fetch
	// Measurement-semantics stage 2 (2026-12-18 design). StoredAt is
	// stamped by appendRow just before append+fsync; rows recorded
	// before the change have no stored_at. PublishedAt is the latest
	// JMA report datetime among the sources in this snapshot.
	StoredAt    string `json:"stored_at,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	Status      string `json:"status,omitempty"` // day_status only: "missed"
	Reason      string `json:"reason,omitempty"`

	// Primary features (H-0023 card, definition v1). Do not add or
	// redefine without a card revision + new trial.
	Pop0612Pct    *float64 `json:"pop_06_12_pct"`  // 東京地方 06-12時 降水確率 (%)
	Precip1hMM    *float64 `json:"precip_1h_mm"`   // アメダス東京 直近1時間降水量 (mm)
	WarningActive *bool    `json:"warning_active"` // 東京地方 警報・注意報の発表有無

	// Auxiliary observations, recorded for context only. Using them
	// in evaluation is a new trial (card trial_counting).
	WeatherCode    string   `json:"weather_code,omitempty"`
	Precip3hMM     *float64 `json:"precip_3h_mm"`
	TempC          *float64 `json:"temp_c"`
	WindMS         *float64 `json:"wind_ms"`
	PressureHPa    *float64 `json:"pressure_hpa"`
	WarningCodes   []string `json:"warning_codes,omitempty"`
	AmedasTime     string   `json:"amedas_time,omitempty"`
	ForecastReport string   `json:"forecast_report_datetime,omitempty"`
	WarningReport  string   `json:"warning_report_datetime,omitempty"`

	Missing map[string]string `json:"missing,omitempty"`
	Sources []string          `json:"sources"`
}

type fetcher struct {
	client *http.Client
	base   string // override for tests; empty = production URLs
}

func (f *fetcher) get(ctx context.Context, url string) ([]byte, error) {
	if f.base != "" {
		// Tests serve fixtures by the last two path segments
		// (forecast/130000.json vs warning/130000.json differ).
		parts := strings.Split(url, "/")
		url = f.base + "/" + strings.Join(parts[len(parts)-2:], "/")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// --- forecast JSON ---

type forecastPart struct {
	ReportDatetime string `json:"reportDatetime"`
	TimeSeries     []struct {
		TimeDefines []string `json:"timeDefines"`
		Areas       []struct {
			Area struct {
				Code string `json:"code"`
			} `json:"area"`
			WeatherCodes []string `json:"weatherCodes"`
			Pops         []string `json:"pops"`
		} `json:"areas"`
	} `json:"timeSeries"`
}

// parseForecast extracts today's 06-12 precipitation probability and
// weather code for 東京地方 from the first forecast part.
func parseForecast(body []byte, date string) (pop *float64, code string, report string, err error) {
	var parts []forecastPart
	if err := json.Unmarshal(body, &parts); err != nil {
		return nil, "", "", err
	}
	if len(parts) == 0 {
		return nil, "", "", fmt.Errorf("forecast: empty")
	}
	report = parts[0].ReportDatetime
	for _, ts := range parts[0].TimeSeries {
		for _, a := range ts.Areas {
			if a.Area.Code != tokyoAreaCode {
				continue
			}
			if len(a.Pops) > 0 {
				for i, td := range ts.TimeDefines {
					if strings.HasPrefix(td, date+"T06:00") && i < len(a.Pops) && a.Pops[i] != "" {
						v, perr := strconv.ParseFloat(a.Pops[i], 64)
						if perr == nil {
							pop = &v
						}
					}
				}
			}
			if len(a.WeatherCodes) > 0 {
				for i, td := range ts.TimeDefines {
					if strings.HasPrefix(td, date+"T") && i < len(a.WeatherCodes) {
						code = a.WeatherCodes[i]
						break
					}
				}
			}
		}
	}
	if pop == nil {
		return nil, code, report, fmt.Errorf("forecast: no 06-12 pop for %s", date)
	}
	return pop, code, report, nil
}

// --- warning JSON ---

type warningDoc struct {
	ReportDatetime string `json:"reportDatetime"`
	AreaTypes      []struct {
		Areas []struct {
			Code     string `json:"code"`
			Warnings []struct {
				Code   string `json:"code"`
				Status string `json:"status"`
			} `json:"warnings"`
		} `json:"areas"`
	} `json:"areaTypes"`
}

func parseWarning(body []byte) (active *bool, codes []string, report string, err error) {
	var doc warningDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, "", err
	}
	report = doc.ReportDatetime
	for _, at := range doc.AreaTypes {
		for _, a := range at.Areas {
			if a.Code != tokyoAreaCode {
				continue
			}
			b := false
			for _, w := range a.Warnings {
				if w.Code != "" && w.Status != "解除" {
					b = true
					codes = append(codes, w.Code)
				}
			}
			return &b, codes, report, nil
		}
	}
	return nil, nil, report, fmt.Errorf("warning: area %s not found", tokyoAreaCode)
}

// --- amedas ---

// amedas values are [value, qualityFlag] pairs.
type amedasPoint struct {
	Temp            *[2]float64 `json:"temp"`
	Precipitation1h *[2]float64 `json:"precipitation1h"`
	Precipitation3h *[2]float64 `json:"precipitation3h"`
	Wind            *[2]float64 `json:"wind"`
	Pressure        *[2]float64 `json:"pressure"`
}

func val(p *[2]float64) *float64 {
	if p == nil {
		return nil
	}
	v := p[0]
	return &v
}

func parseAmedas(body []byte) (pt amedasPoint, err error) {
	var m map[string]amedasPoint
	if err := json.Unmarshal(body, &m); err != nil {
		return pt, err
	}
	p, ok := m[amedasTokyo]
	if !ok {
		return pt, fmt.Errorf("amedas: point %s not found", amedasTokyo)
	}
	return p, nil
}

// fetchSnapshot builds one snapshot row for date (JST). Individual
// source failures become missing values; the row is always produced.
func (f *fetcher) fetchSnapshot(ctx context.Context, date string, now time.Time) Snapshot {
	s := Snapshot{
		Type:              "snapshot",
		Date:              date,
		CandidateID:       "H-0023",
		DefinitionVersion: 1,
		FetchedAt:         now.Format(time.RFC3339),
		KnownTime:         now.Format(time.RFC3339),
		Missing:           map[string]string{},
		Sources: []string{
			"出典：気象庁ホームページ " + forecastURL,
			"出典：気象庁ホームページ " + warningURL,
			"出典：気象庁ホームページ " + amedasLatestURL,
		},
	}
	if body, err := f.get(ctx, forecastURL); err != nil {
		s.Missing["pop_06_12_pct"] = err.Error()
	} else if pop, code, report, err := parseForecast(body, date); err != nil {
		s.Missing["pop_06_12_pct"] = err.Error()
		s.WeatherCode = code
		s.ForecastReport = report
	} else {
		s.Pop0612Pct = pop
		s.WeatherCode = code
		s.ForecastReport = report
	}
	if body, err := f.get(ctx, warningURL); err != nil {
		s.Missing["warning_active"] = err.Error()
	} else if active, codes, report, err := parseWarning(body); err != nil {
		s.Missing["warning_active"] = err.Error()
		s.WarningReport = report
	} else {
		s.WarningActive = active
		s.WarningCodes = codes
		s.WarningReport = report
	}
	latest, err := f.get(ctx, amedasLatestURL)
	if err != nil {
		s.Missing["precip_1h_mm"] = err.Error()
	} else {
		ts := strings.TrimSpace(string(latest)) // e.g. 2026-12-13T16:40:00+09:00
		s.AmedasTime = ts
		stamp := strings.NewReplacer("-", "", ":", "", "T", "").Replace(ts[:19])
		body, err := f.get(ctx, amedasMapBase+stamp+".json")
		if err != nil {
			s.Missing["precip_1h_mm"] = err.Error()
		} else if pt, err := parseAmedas(body); err != nil {
			s.Missing["precip_1h_mm"] = err.Error()
		} else {
			s.Precip1hMM = val(pt.Precipitation1h)
			s.Precip3hMM = val(pt.Precipitation3h)
			s.TempC = val(pt.Temp)
			s.WindMS = val(pt.Wind)
			s.PressureHPa = val(pt.Pressure)
			if s.Precip1hMM == nil {
				s.Missing["precip_1h_mm"] = "amedas: precipitation1h absent"
			}
		}
	}
	s.PublishedAt = latestReportTime(s.ForecastReport, s.WarningReport)
	if len(s.Missing) == 0 {
		s.Missing = nil
	}
	return s
}

// latestReportTime returns the later of two RFC3339 report
// datetimes, or the parseable one, or "" if neither parses.
func latestReportTime(a, b string) string {
	ta, ea := time.Parse(time.RFC3339, a)
	tb, eb := time.Parse(time.RFC3339, b)
	switch {
	case ea == nil && eb == nil:
		if tb.After(ta) {
			return b
		}
		return a
	case ea == nil:
		return a
	case eb == nil:
		return b
	default:
		return ""
	}
}
