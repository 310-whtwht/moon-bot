package main

import (
	"math"
	"testing"
	"time"
)

func TestSpearmanWithTies(t *testing.T) {
	// Perfect monotone with a tie in x.
	if got := spearman([]float64{1, 2, 2, 4}, []float64{10, 20, 30, 40}); got < 0.94 || got > 1.0 {
		t.Errorf("spearman tied monotone = %v, want ~0.949", got)
	}
	if got := spearman([]float64{1, 2, 3}, []float64{3, 2, 1}); got != -1 {
		t.Errorf("spearman reversed = %v, want -1", got)
	}
	if got := spearman([]float64{1, 1, 1}, []float64{1, 2, 3}); got != 0 {
		t.Errorf("spearman constant = %v, want 0", got)
	}
}

func syntheticRows(n int) []trainRow {
	rows := make([]trainRow, 0, n)
	d, _ := parseDate("2024-01-01") // Monday
	i := 0
	for len(rows) < n {
		if isWeekday(d) {
			date := dateStr(d)
			gotobi := isGotobi(d)
			signal := math.Sin(float64(i) * 0.7)
			r := 2*signal + math.Sin(float64(i)*2.3)
			if gotobi {
				r += 3
			}
			feats := map[string]featureVal{}
			for j, name := range featureNames {
				v := math.Sin(float64(i)*(0.3+0.1*float64(j))) + float64(j)
				if name == "gotobi_dummy" {
					v = 0
					if gotobi {
						v = 1
					}
				}
				feats[name] = fv(v, clockOn(date, "09:00:00"), "synthetic")
			}
			// pre_fix feature carries signal in this synthetic world.
			feats["pre_fix_usdjpy_move_sen"] = fv(signal*10, clockOn(date, "09:55:00"), "synthetic")
			rows = append(rows, trainRow{Date: date, R: r, Gotobi: gotobi, Features: feats})
			i++
		}
		d = d.AddDate(0, 0, 1)
	}
	return rows
}

func TestRunStage1BlocksAndEmbargo(t *testing.T) {
	rows := syntheticRows(420)
	opts := stage1Options{from: rows[0].Date, to: rows[len(rows)-1].Date,
		initialTrain: 250, embargo: 5, blockMonths: 3, specHash: "test", trials: 142}
	res, err := runStage1(rows, opts)
	if err != nil {
		t.Fatal(err)
	}
	blocks := res.Stage1["blocks"].([]stage1Block)
	preds := res.Stage1["predictions"].([]stage1Prediction)
	if len(preds) != len(rows)-255 {
		t.Errorf("oos n = %d, want %d", len(preds), len(rows)-255)
	}
	if blocks[0].TrainN != 250 {
		t.Errorf("first block train_n = %d, want 250", blocks[0].TrainN)
	}
	// Embargo: train ends 5 rows before test starts.
	if blocks[0].TrainTo != rows[249].Date || blocks[0].TestFrom != rows[255].Date {
		t.Errorf("embargo span wrong: train_to %s test_from %s", blocks[0].TrainTo, blocks[0].TestFrom)
	}
	if blocks[0].EmbargoFrom != rows[250].Date || blocks[0].EmbargoTo != rows[254].Date {
		t.Errorf("embargo rows wrong: %s..%s", blocks[0].EmbargoFrom, blocks[0].EmbargoTo)
	}
	// Expanding: later blocks train on strictly more rows, and the
	// gap between train end and test start stays 5 rows.
	for k := 1; k < len(blocks); k++ {
		if blocks[k].TrainN <= blocks[k-1].TrainN {
			t.Errorf("block %d train_n %d not expanding", k, blocks[k].TrainN)
		}
	}
	// No test row is ever in its own training set (dates strictly
	// increasing, train_to < embargo_from < test_from).
	for _, b := range blocks {
		if !(b.TrainTo < b.EmbargoFrom && b.EmbargoTo < b.TestFrom) {
			t.Errorf("block %d ordering violated: %s %s %s %s", b.Block, b.TrainTo, b.EmbargoFrom, b.EmbargoTo, b.TestFrom)
		}
	}
	if len(res.Gates) != 5 {
		t.Errorf("gates = %d, want 5", len(res.Gates))
	}
}

func TestAuditKnownTimesRejectsLeakage(t *testing.T) {
	rows := syntheticRows(10)
	if err := auditKnownTimes(rows); err != nil {
		t.Fatalf("clean rows rejected: %v", err)
	}
	bad := syntheticRows(10)
	f := bad[3].Features["us10y_change_pp"]
	f.KnownTime = clockOn(bad[3].Date, "10:00:00").Format(time.RFC3339)
	bad[3].Features["us10y_change_pp"] = f
	if err := auditKnownTimes(bad); err == nil {
		t.Error("known_time after 09:55 was not rejected")
	}
}

func TestCheckCacheComplete(t *testing.T) {
	cache := map[string]dailyCacheRow{
		"2026-12-07": {Date: "2026-12-07", Status: "ok"},
		"2026-12-08": {Date: "2026-12-08", Status: "holiday_skip"},
	}
	if err := checkCacheComplete(cache, "2026-12-07", "2026-12-08"); err != nil {
		t.Errorf("complete cache rejected: %v", err)
	}
	if err := checkCacheComplete(cache, "2026-12-07", "2026-12-09"); err == nil {
		t.Error("incomplete cache accepted")
	}
}

func TestStage1GatesLines(t *testing.T) {
	base := map[string]any{
		"ic_spearman": 0.08, "mse_improvement_vs_m0b_pct": 0.5,
		"ic_first_half": 0.01, "ic_second_half": 0.01,
		"ic_gotobi_subset": 0.0, "calibration_slope": 0.3,
	}
	if _, passed := stage1Gates(base); !passed {
		t.Error("exactly-on-the-line metrics should pass")
	}
	for key, bad := range map[string]float64{
		"ic_spearman": 0.079, "mse_improvement_vs_m0b_pct": 0.49,
		"ic_first_half": 0.0, "ic_second_half": -0.01,
		"ic_gotobi_subset": -0.001, "calibration_slope": 1.71,
	} {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		m[key] = bad
		if _, passed := stage1Gates(m); passed {
			t.Errorf("%s=%v should fail screening", key, bad)
		}
	}
}
