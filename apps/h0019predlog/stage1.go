package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"time"
)

// Stage 1 (historical walk-forward screening) for H-0019, exactly as
// pre-registered on the card
// (research/lab/hypotheses/H-0019-nakane-reversal-predict.{yaml,md},
// revision 1). This command is an offline evaluation over the cached
// daily mids + external series; it never touches the forward log,
// Paper, or live trading, and it does not fetch bars (the cache must
// already be complete, otherwise it refuses to run so a partial
// backfill can never silently become "the" Stage 1 result).
//
// Interpretation choices fixed BEFORE looking at any Stage 1 metric
// (the card fixes the lines and the design; these only pin down
// mechanics the card leaves implicit, following the merged predlog
// implementation):
//
//   - Population rows are buildTrainRows rows: Japanese fixing days
//     with an observed R, from 2023-10-30 (first fixing day on/after
//     the card's 2023-10-28) to the frozen --to date, inclusive.
//   - "Initial training 1 year (about 250 fixing days)" = the first
//     250 population rows. Then a 5-row (5 fixing days) embargo, then
//     test blocks of 3 calendar months anchored at the first test
//     row's date. Expanding: each block trains on all rows before
//     (block start - 5 embargo rows); embargo rows join later
//     training once they are in the past. The final partial block is
//     included as-is.
//   - Per block, M0a/M0b/M1 are fit exactly as the forward recorder
//     fits them (fitModels' rules): Ridge only, standardisation and
//     column-coverage selection inside the training period only,
//     lambda in {1,10,100,1000} by expanding walk-forward MSE inside
//     training, missing values imputed with the training column
//     mean, quantiles = mean + training residual quantiles.
//   - Feature known_time audit: every observed feature must have
//     known_time <= that date's 09:55 JST. The price-move endpoint
//     features equal 09:55 in historical reconstruction (09:55 bar
//     open; the live recorder uses a 09:54:30 ticker snapshot for
//     the same endpoint -- see README "9:55 終端の扱い"). Anything
//     strictly after 09:55 aborts the evaluation as invalid
//     (future leakage), per the card's rejection rules.
//   - Halves are the first floor(n/2) OOS rows and the rest.
//   - IC t value = r*sqrt((n-2)/(1-r^2)) on the Spearman r.
//
// Changing any default below after seeing results is a specification
// change: per the card it requires a revision bump and a new trial.

const (
	stage1InitialTrainRows = 250 // card: 初期学習1年（約250公示日）
	stage1EmbargoRows      = 5   // card: 学習終端とテスト開始の間に5営業日
	stage1BlockMonths      = 3   // card: テストは3か月ブロック
)

type stage1Options struct {
	from         string
	to           string // frozen historical end, inclusive
	initialTrain int
	embargo      int
	blockMonths  int
	specHash     string
	trials       int
}

type stage1Prediction struct {
	Date      string  `json:"date"`
	Gotobi    bool    `json:"gotobi"`
	RSen      float64 `json:"r_sen"`
	M0aMean   float64 `json:"m0a_mean"`
	M0bMean   float64 `json:"m0b_mean"`
	M1Mean    float64 `json:"m1_mean"`
	M1Q10     float64 `json:"m1_q10"`
	M1Q50     float64 `json:"m1_q50"`
	M1Q90     float64 `json:"m1_q90"`
	Block     int     `json:"block"`
	Lambda    float64 `json:"lambda"`
	TrainN    int     `json:"train_n"`
	TrainFrom string  `json:"train_from"`
	TrainTo   string  `json:"train_to"`
}

type stage1Block struct {
	Block            int               `json:"block"`
	TestFrom         string            `json:"test_from"`
	TestTo           string            `json:"test_to"`
	TestN            int               `json:"test_n"`
	TrainFrom        string            `json:"train_from"`
	TrainTo          string            `json:"train_to"`
	TrainN           int               `json:"train_n"`
	EmbargoFrom      string            `json:"embargo_from"`
	EmbargoTo        string            `json:"embargo_to"`
	Lambda           float64           `json:"lambda"`
	LambdaSelection  string            `json:"lambda_selection"`
	FeatureNames     []string          `json:"feature_names"`
	ExcludedFeatures map[string]string `json:"excluded_features,omitempty"`
	IC               float64           `json:"ic_spearman"`
	MSEM1            float64           `json:"mse_m1"`
	MSEM0b           float64           `json:"mse_m0b"`
}

type stage1Gate struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

type stage1Result struct {
	ID       string         `json:"id"`
	Revision int            `json:"revision"`
	Time     string         `json:"time"`
	Hash     string         `json:"hash"`
	Trials   int            `json:"trials"`
	Passed   bool           `json:"passed"` // Stage 1 screening only; NOT the final judgement
	Gates    []stage1Gate   `json:"gates"`
	Metrics  map[string]any `json:"metrics"`
	Notes    []string       `json:"notes"`
	Stage1   map[string]any `json:"stage1"`
}

func cmdStage1(cfg config, args []string) error {
	fs := flag.NewFlagSet("stage1", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "data directory holding cache_daily.jsonl + cache_external.json")
	from := fs.String("from", cfg.trainFrom, "first population date (card historical start)")
	to := fs.String("to", "", "frozen historical end date, inclusive (required; recorded in the verdict)")
	out := fs.String("out", "", "write verdict JSON here (default stdout)")
	specHash := fs.String("spec-hash", "", "hash of the card files, recorded in the verdict/ledger")
	trials := fs.Int("trials", 0, "total trial count including this evaluation, recorded in the verdict/ledger")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.dataDir = *dataDir
	}
	if *to == "" {
		return fmt.Errorf("--to is required: the historical end must be frozen explicitly (card: 歴史データの終端は実行時に凍結して記録する)")
	}
	opts := stage1Options{
		from: *from, to: *to,
		initialTrain: stage1InitialTrainRows,
		embargo:      stage1EmbargoRows,
		blockMonths:  stage1BlockMonths,
		specHash:     *specHash,
		trials:       *trials,
	}

	cache, err := readDailyCache(cfg.cachePath())
	if err != nil {
		return err
	}
	// Completeness guard: every weekday in [from, to] must be cached
	// (ok / empty / holiday_skip). A partial backfill must never be
	// evaluated as if it were the full history.
	if err := checkCacheComplete(cache, opts.from, opts.to); err != nil {
		return err
	}
	ext := readExternalCache(cfg.externalPath())
	if ext == nil {
		return fmt.Errorf("external cache %s not found; run the recorder/backfill first", cfg.externalPath())
	}
	if !ext.HolidaysKnown {
		return fmt.Errorf("holiday list unknown in external cache; fixing-day population cannot be determined")
	}
	if len(ext.US10Y) == 0 || len(ext.Oil) == 0 || len(ext.COT) == 0 {
		return fmt.Errorf("external series incomplete (us10y=%d oil=%d cot=%d)", len(ext.US10Y), len(ext.Oil), len(ext.COT))
	}

	toDate, err := parseDate(opts.to)
	if err != nil {
		return err
	}
	before := dateStr(toDate.AddDate(0, 0, 1))
	rows := buildTrainRows(cache, ext, opts.from, before)
	if err := auditKnownTimes(rows); err != nil {
		return err
	}

	res, err := runStage1(rows, opts)
	if err != nil {
		return err
	}
	// Data provenance recorded alongside the metrics.
	statusCounts := map[string]int{}
	for date, row := range cache {
		if date >= opts.from && date <= opts.to {
			statusCounts[row.Status]++
		}
	}
	res.Stage1["cache_status_counts"] = statusCounts
	res.Stage1["external_fetched_at"] = ext.FetchedAt
	res.Stage1["external_obs_counts"] = map[string]int{
		"us10y": len(ext.US10Y), "oil": len(ext.Oil), "cot": len(ext.COT),
	}
	res.Stage1["data_dir"] = cfg.dataDir

	body, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if *out == "" {
		fmt.Print(string(body))
		return nil
	}
	if err := os.WriteFile(*out, body, 0o644); err != nil {
		return err
	}
	log.Printf("stage1 verdict written to %s (passed=%v)", *out, res.Passed)
	return nil
}

func checkCacheComplete(cache map[string]dailyCacheRow, from, to string) error {
	start, err := parseDate(from)
	if err != nil {
		return err
	}
	end, err := parseDate(to)
	if err != nil {
		return err
	}
	var missing []string
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if !isWeekday(d) {
			continue
		}
		if _, ok := cache[dateStr(d)]; !ok {
			missing = append(missing, dateStr(d))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("daily cache incomplete for %s..%s: %d weekday(s) missing (first %s, last %s); refusing to evaluate a partial backfill",
			from, to, len(missing), missing[0], missing[len(missing)-1])
	}
	return nil
}

// auditKnownTimes enforces the card's known_time rule on the
// reconstructed rows. Endpoint price features may equal 09:55 (bar
// open proxy; live uses 09:54:30 ticker); anything later is leakage
// and invalidates the evaluation.
func auditKnownTimes(rows []trainRow) error {
	for _, r := range rows {
		deadline := clockOn(r.Date, "09:55:00")
		for _, name := range featureNames {
			f := r.Features[name]
			if f.Value == nil {
				continue
			}
			known, err := time.Parse(time.RFC3339, f.KnownTime)
			if err != nil {
				return fmt.Errorf("row %s feature %s: unparseable known_time %q", r.Date, name, f.KnownTime)
			}
			if known.After(deadline) {
				return fmt.Errorf("known_time violation: row %s feature %s known at %s, after 09:55 JST; evaluation invalid per card", r.Date, name, f.KnownTime)
			}
		}
	}
	return nil
}

func runStage1(rows []trainRow, opts stage1Options) (*stage1Result, error) {
	firstTest := opts.initialTrain + opts.embargo
	if len(rows) <= firstTest {
		return nil, fmt.Errorf("population rows %d <= initial train %d + embargo %d; cannot evaluate", len(rows), opts.initialTrain, opts.embargo)
	}
	anchor, err := parseDate(rows[firstTest].Date)
	if err != nil {
		return nil, err
	}

	// Partition test rows into calendar blocks anchored at first test.
	type span struct{ start, end int } // [start, end) row indices
	var spans []span
	for start := firstTest; start < len(rows); {
		k := len(spans)
		blockEndDate := dateStr(anchor.AddDate(0, opts.blockMonths*(k+1), 0))
		end := start
		for end < len(rows) && rows[end].Date < blockEndDate {
			end++
		}
		if end == start { // cannot happen (anchor progression), guard anyway
			end = start + 1
		}
		spans = append(spans, span{start, end})
		start = end
	}

	var preds []stage1Prediction
	var blocks []stage1Block
	for bi, sp := range spans {
		train := rows[:sp.start-opts.embargo]
		test := rows[sp.start:sp.end]
		blockPreds, block, err := fitBlock(train, test, bi)
		if err != nil {
			return nil, fmt.Errorf("block %d (%s..%s): %w", bi, test[0].Date, test[len(test)-1].Date, err)
		}
		block.EmbargoFrom = rows[sp.start-opts.embargo].Date
		block.EmbargoTo = rows[sp.start-1].Date
		preds = append(preds, blockPreds...)
		blocks = append(blocks, block)
	}

	m := stage1Metrics(preds)
	gates, passed := stage1Gates(m)

	coverage := map[string]any{}
	for _, name := range featureNames {
		n := 0
		for _, r := range rows {
			if r.Features[name].Value != nil {
				n++
			}
		}
		coverage[name] = map[string]any{"observed": n, "of": len(rows), "rate": float64(n) / float64(len(rows))}
	}

	res := &stage1Result{
		ID:       hypothesisID,
		Revision: hypothesisRev,
		Time:     time.Now().UTC().Format(time.RFC3339),
		Hash:     opts.specHash,
		Trials:   opts.trials,
		Passed:   passed,
		Gates:    gates,
		Metrics:  m,
		Notes: []string{
			"Stage 1 screening only (historical, exploratory; found_on_same_data=true). Passing is a licence to continue forward validation, not a final pass; failing any one gate rejects H-0019 per the card.",
			"pf in ledger.csv is NA for this prediction experiment; trades = OOS days, t = IC t value (card trial_counting).",
			"Historical price-move endpoint = 09:55 bar open (live forward endpoint = 09:54:30 ticker snapshot); see apps/h0019predlog/README.md.",
			"FRED/COT known_time uses the recorder's conservative lags (FRED obs+5d, COT report+7d); FRED vintage revisions are not reconstructed.",
		},
		Stage1: map[string]any{
			"from":               opts.from,
			"to_frozen":          opts.to,
			"population_rows":    len(rows),
			"population_from":    rows[0].Date,
			"population_to":      rows[len(rows)-1].Date,
			"initial_train_rows": opts.initialTrain,
			"embargo_rows":       opts.embargo,
			"block_months":       opts.blockMonths,
			"oos_from":           preds[0].Date,
			"oos_to":             preds[len(preds)-1].Date,
			"feature_coverage":   coverage,
			"blocks":             blocks,
			"predictions":        preds,
		},
	}
	return res, nil
}

// fitBlock fits M0a/M0b/M1 on train (recorder rules) and predicts test.
func fitBlock(train, test []trainRow, blockIdx int) ([]stage1Prediction, stage1Block, error) {
	ys := make([]float64, len(train))
	for i, r := range train {
		ys[i] = r.R
	}
	meanAll := mean(ys)
	var gotobiYs, otherYs []float64
	for _, r := range train {
		if r.Gotobi {
			gotobiYs = append(gotobiYs, r.R)
		} else {
			otherYs = append(otherYs, r.R)
		}
	}
	meanGotobi, meanOther := meanAll, meanAll
	if len(gotobiYs) > 0 {
		meanGotobi = mean(gotobiYs)
	}
	if len(otherYs) > 0 {
		meanOther = mean(otherYs)
	}

	cols, excluded := selectColumns(train)
	if len(cols) == 0 {
		return nil, stage1Block{}, fmt.Errorf("no usable feature columns in training period")
	}
	X := designMatrix(train, cols)
	lambda, lambdaNote := selectLambda(X, ys)
	beta, xMean, xStd, yMean := fitRidge(X, ys, lambda)
	colMeans := columnMeans(train, cols)
	resid := make([]float64, len(train))
	for i := range train {
		resid[i] = ys[i] - predictRidge(beta, xMean, xStd, yMean, X[i])
	}

	preds := make([]stage1Prediction, 0, len(test))
	for _, r := range test {
		x := todayVector(r.Features, cols, colMeans)
		m1 := predictRidge(beta, xMean, xStd, yMean, x)
		dist := distFromResiduals(m1, resid)
		m0b := meanOther
		if r.Gotobi {
			m0b = meanGotobi
		}
		preds = append(preds, stage1Prediction{
			Date: r.Date, Gotobi: r.Gotobi, RSen: r.R,
			M0aMean: meanAll, M0bMean: m0b,
			M1Mean: dist.Mean, M1Q10: dist.Q10, M1Q50: dist.Q50, M1Q90: dist.Q90,
			Block: blockIdx, Lambda: lambda,
			TrainN: len(train), TrainFrom: train[0].Date, TrainTo: train[len(train)-1].Date,
		})
	}
	block := stage1Block{
		Block:    blockIdx,
		TestFrom: test[0].Date, TestTo: test[len(test)-1].Date, TestN: len(test),
		TrainFrom: train[0].Date, TrainTo: train[len(train)-1].Date, TrainN: len(train),
		Lambda: lambda, LambdaSelection: lambdaNote,
		FeatureNames: cols,
		IC: spearman(predField(preds, func(p stage1Prediction) float64 { return p.M1Mean }),
			predField(preds, func(p stage1Prediction) float64 { return p.RSen })),
		MSEM1:  mse(preds, func(p stage1Prediction) float64 { return p.M1Mean }),
		MSEM0b: mse(preds, func(p stage1Prediction) float64 { return p.M0bMean }),
	}
	if len(excluded) > 0 {
		block.ExcludedFeatures = excluded
	}
	return preds, block, nil
}

func predField(preds []stage1Prediction, f func(stage1Prediction) float64) []float64 {
	out := make([]float64, len(preds))
	for i, p := range preds {
		out[i] = f(p)
	}
	return out
}

func mse(preds []stage1Prediction, f func(stage1Prediction) float64) float64 {
	if len(preds) == 0 {
		return math.NaN()
	}
	se := 0.0
	for _, p := range preds {
		e := p.RSen - f(p)
		se += e * e
	}
	return se / float64(len(preds))
}

func stage1Metrics(preds []stage1Prediction) map[string]any {
	n := len(preds)
	half := n / 2
	var gotobiPreds []stage1Prediction
	for _, p := range preds {
		if p.Gotobi {
			gotobiPreds = append(gotobiPreds, p)
		}
	}
	icOf := func(ps []stage1Prediction) float64 {
		return spearman(predField(ps, func(p stage1Prediction) float64 { return p.M1Mean }),
			predField(ps, func(p stage1Prediction) float64 { return p.RSen }))
	}
	ic := icOf(preds)
	mseM1 := mse(preds, func(p stage1Prediction) float64 { return p.M1Mean })
	mseM0b := mse(preds, func(p stage1Prediction) float64 { return p.M0bMean })
	mseM0a := mse(preds, func(p stage1Prediction) float64 { return p.M0aMean })
	slope, intercept := calibration(preds)
	covered := 0
	for _, p := range preds {
		if p.RSen >= p.M1Q10 && p.RSen <= p.M1Q90 {
			covered++
		}
	}
	rAll := predField(preds, func(p stage1Prediction) float64 { return p.RSen })
	rGotobi := predField(gotobiPreds, func(p stage1Prediction) float64 { return p.RSen })
	var rNon []float64
	for _, p := range preds {
		if !p.Gotobi {
			rNon = append(rNon, p.RSen)
		}
	}
	predMeans := predField(preds, func(p stage1Prediction) float64 { return p.M1Mean })
	return map[string]any{
		"oos_n":                      n,
		"oos_gotobi_n":               len(gotobiPreds),
		"oos_non_gotobi_n":           n - len(gotobiPreds),
		"ic_spearman":                ic,
		"ic_t":                       icTValue(ic, n),
		"ic_pearson":                 pearson(predMeans, rAll),
		"ic_first_half":              icOf(preds[:half]),
		"ic_second_half":             icOf(preds[half:]),
		"first_half_n":               half,
		"second_half_n":              n - half,
		"first_half_to":              preds[half-1].Date,
		"second_half_from":           preds[half].Date,
		"ic_gotobi_subset":           icOf(gotobiPreds),
		"mse_m1":                     mseM1,
		"mse_m0b":                    mseM0b,
		"mse_m0a":                    mseM0a,
		"mse_improvement_vs_m0b_pct": (mseM0b - mseM1) / mseM0b * 100,
		"mse_improvement_vs_m0a_pct": (mseM0a - mseM1) / mseM0a * 100,
		"calibration_slope":          slope,
		"calibration_intercept":      intercept,
		"coverage_80pct_interval":    float64(covered) / float64(n),
		"r_mean_sen":                 mean(rAll),
		"r_mean_gotobi_sen":          mean(rGotobi),
		"r_mean_non_gotobi_sen":      mean(rNon),
		"r_std_sen":                  stdDev(rAll),
		"m1_pred_mean_sen":           mean(predMeans),
		"m1_pred_std_sen":            stdDev(predMeans),
	}
}

// stage1Gates applies the card's Stage 1 screening lines verbatim.
// All five are required; one failure rejects.
func stage1Gates(m map[string]any) ([]stage1Gate, bool) {
	ic := m["ic_spearman"].(float64)
	impr := m["mse_improvement_vs_m0b_pct"].(float64)
	icFirst := m["ic_first_half"].(float64)
	icSecond := m["ic_second_half"].(float64)
	icGotobi := m["ic_gotobi_subset"].(float64)
	slope := m["calibration_slope"].(float64)
	gates := []stage1Gate{
		{"IC", ic >= 0.08, fmt.Sprintf("Spearman IC %.4f（0.08 以上）", ic)},
		{"MSE改善率（M0b比）", impr >= 0.5, fmt.Sprintf("%.3f%%（0.5%% 以上）", impr)},
		{"前半・後半IC", icFirst > 0 && icSecond > 0, fmt.Sprintf("前半 %.4f / 後半 %.4f（どちらも 0 超）", icFirst, icSecond)},
		{"ゴトー日部分集合IC", icGotobi >= 0, fmt.Sprintf("%.4f（0 以上）", icGotobi)},
		{"較正傾き", slope >= 0.3 && slope <= 1.7, fmt.Sprintf("b %.4f（[0.3, 1.7]）", slope)},
	}
	passed := true
	for _, g := range gates {
		if !g.Passed {
			passed = false
		}
	}
	return gates, passed
}

func icTValue(r float64, n int) float64 {
	if n < 3 || math.Abs(r) >= 1 {
		return 0
	}
	return r * math.Sqrt(float64(n-2)/(1-r*r))
}

func calibration(preds []stage1Prediction) (slope, intercept float64) {
	xs := predField(preds, func(p stage1Prediction) float64 { return p.M1Mean })
	ys := predField(preds, func(p stage1Prediction) float64 { return p.RSen })
	mx, my := mean(xs), mean(ys)
	var cov, varx float64
	for i := range xs {
		cov += (xs[i] - mx) * (ys[i] - my)
		varx += (xs[i] - mx) * (xs[i] - mx)
	}
	if varx == 0 {
		return 0, my
	}
	slope = cov / varx
	return slope, my - slope*mx
}

func stdDev(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	m := mean(xs)
	v := 0.0
	for _, x := range xs {
		v += (x - m) * (x - m)
	}
	return math.Sqrt(v / float64(len(xs)))
}

func pearson(xs, ys []float64) float64 {
	if len(xs) != len(ys) || len(xs) < 2 {
		return 0
	}
	mx, my := mean(xs), mean(ys)
	var cov, vx, vy float64
	for i := range xs {
		cov += (xs[i] - mx) * (ys[i] - my)
		vx += (xs[i] - mx) * (xs[i] - mx)
		vy += (ys[i] - my) * (ys[i] - my)
	}
	if vx == 0 || vy == 0 {
		return 0
	}
	return cov / math.Sqrt(vx*vy)
}

func ranks(xs []float64) []float64 {
	idx := make([]int, len(xs))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return xs[idx[a]] < xs[idx[b]] })
	out := make([]float64, len(xs))
	for pos := 0; pos < len(idx); {
		end := pos
		for end+1 < len(idx) && xs[idx[end+1]] == xs[idx[pos]] {
			end++
		}
		avg := float64(pos+end)/2 + 1 // 1-based average rank for ties
		for k := pos; k <= end; k++ {
			out[idx[k]] = avg
		}
		pos = end + 1
	}
	return out
}

func spearman(xs, ys []float64) float64 {
	if len(xs) != len(ys) || len(xs) < 2 {
		return 0
	}
	return pearson(ranks(xs), ranks(ys))
}
