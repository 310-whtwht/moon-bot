package main

import (
	"context"
	"hash/fnv"
	"math"
	"time"
)

// Deterministic synthetic source for weekend dry-runs and tests.
// Rows produced from it are marked mock=true and the CLI refuses
// to write them without an explicit --data-dir, so synthetic data
// can never contaminate the forward log.

type mockSource struct{}

func mockNoise(seed string, scale float64) float64 {
	h := fnv.New64a()
	h.Write([]byte(seed))
	// Map hash to [-1, 1).
	v := float64(h.Sum64()%2000000)/1000000.0 - 1
	return v * scale
}

func (mockSource) DayMids(_ context.Context, date string) (dayMids, error) {
	d, err := parseDate(date)
	if err != nil {
		return nil, err
	}
	if !isWeekday(d) {
		return dayMids{}, nil
	}
	base := map[string]float64{
		"USD_JPY": 155.0, "EUR_JPY": 168.0, "GBP_JPY": 198.0,
		"AUD_JPY": 101.0, "EUR_USD": 1.084,
	}
	drift := mockNoise(date+"drift", 1.5)
	out := dayMids{}
	for _, sym := range symbols {
		unit := 1.0
		if sym == "EUR_USD" {
			unit = 0.006
		}
		b := base[sym] + drift*unit
		m900 := b + mockNoise(date+sym+"0900", 0.08*unit*10)
		// Gotobi days drift up into the fix and revert after,
		// so the mock has a learnable signal.
		push := 0.0
		if isGotobi(d) && sym == "USD_JPY" {
			push = 0.06
		}
		m955 := m900 + mockNoise(date+sym+"0955", 0.05*unit*10) + push*unit
		mids := map[string]float64{"09:00": m900, "09:55": m955}
		if sym == "USD_JPY" {
			mids["06:00"] = b + mockNoise(date+sym+"0600", 0.1)
			mids["07:00"] = b + mockNoise(date+sym+"0700", 0.1)
			mids["10:20"] = m955 - push - mockNoise(date+sym+"1020", 0.05)
		}
		out[sym] = mids
	}
	return out, nil
}

func (m mockSource) TickerMids(ctx context.Context) (map[string]endpointVal, error) {
	mids, err := m.DayMids(ctx, todayJST())
	if err != nil {
		return nil, err
	}
	out := map[string]endpointVal{}
	for _, sym := range symbols {
		if v, ok := mids.mid(sym, "09:55"); ok {
			out[sym] = endpointVal{Mid: v, Time: time.Now().In(jst), Source: "ticker_snapshot"}
		}
	}
	return out, nil
}

func (mockSource) External(_ context.Context) (*externalData, error) {
	ext := &externalData{
		Holidays:      map[string]string{},
		HolidaysKnown: true,
		FetchedAt:     time.Now().In(jst).Format(time.RFC3339),
		Errors:        map[string]string{},
	}
	start, _ := parseDate("2022-01-03")
	end, _ := parseDate(todayJST())
	day := 0
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if !isWeekday(d) {
			continue
		}
		day++
		ext.US10Y = append(ext.US10Y, obs{Date: dateStr(d), Value: 4.2 + 0.3*math.Sin(float64(day)/40)})
		ext.Oil = append(ext.Oil, obs{Date: dateStr(d), Value: 78 + 6*math.Sin(float64(day)/55)})
		if d.Weekday() == time.Tuesday {
			ext.COT = append(ext.COT, cotObs{
				ReportDate: dateStr(d),
				NetRatio:   0.12 * math.Sin(float64(day)/90),
			})
		}
	}
	return ext, nil
}

func mockDailyCache(from, before string) map[string]dailyCacheRow {
	out := map[string]dailyCacheRow{}
	src := mockSource{}
	start, err1 := parseDate(from)
	end, err2 := parseDate(before)
	if err1 != nil || err2 != nil {
		return out
	}
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		if !isWeekday(d) {
			continue
		}
		mids, _ := src.DayMids(context.Background(), dateStr(d))
		out[dateStr(d)] = dailyCacheRow{Date: dateStr(d), Status: "ok", Mids: mids}
	}
	return out
}
