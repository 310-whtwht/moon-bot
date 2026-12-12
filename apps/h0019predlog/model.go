package main

import (
	"fmt"
	"math"
	"sort"
)

// Model layer, exactly as pre-registered on the H-0019 card:
//   M0a: unconditional training mean
//   M0b: gotobi / non-gotobi training means (primary comparator)
//   M1:  Ridge only; features standardised inside the training
//        period only; lambda in {1,10,100,1000} chosen by expanding
//        walk-forward MSE inside the training period; predictive
//        quantiles = predicted mean + training residual quantiles
//        (10/50/90). No feature selection.
//
// Missing-value policy (identical in training and prediction):
// a feature column enters M1 only if at least 80% of training rows
// observe it and it has non-zero variance; excluded columns are
// recorded in the prediction row. Individual missing values (in
// training rows or in today's snapshot) are imputed with the
// training column mean, i.e. 0 after standardisation, with no
// missingness flag. If M1 cannot be fit (too few rows), the row
// still records the snapshot and M0a/M0b, with m1 null and the
// fallback named -- the forward sample is never lost.

const (
	minTrainRowsM1    = 100
	minColumnCoverage = 0.80
)

var lambdaGrid = []float64{1, 10, 100, 1000}

type distPred struct {
	Mean float64 `json:"mean"`
	Q10  float64 `json:"q10"`
	Q50  float64 `json:"q50"`
	Q90  float64 `json:"q90"`
}

func fitModels(rows []trainRow, today map[string]featureVal, gotobiToday bool) map[string]any {
	out := map[string]any{}
	train := map[string]any{"n": len(rows)}
	if len(rows) > 0 {
		train["from"] = rows[0].Date
		train["to"] = rows[len(rows)-1].Date
	}
	out["train"] = train

	if len(rows) == 0 {
		out["m0a"] = nil
		out["m0b"] = nil
		out["m1"] = nil
		out["m1_status"] = "not_fit_no_training_rows"
		out["primary"] = "none"
		out["fallback_reason"] = "no_training_rows_snapshot_only"
		return out
	}

	ys := make([]float64, len(rows))
	for i, r := range rows {
		ys[i] = r.R
	}
	meanAll := mean(ys)

	// M0a
	residA := make([]float64, len(ys))
	for i, y := range ys {
		residA[i] = y - meanAll
	}
	out["m0a"] = distFromResiduals(meanAll, residA)

	// M0b
	var gotobiYs, otherYs []float64
	for _, r := range rows {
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
	residB := make([]float64, len(rows))
	for i, r := range rows {
		if r.Gotobi {
			residB[i] = r.R - meanGotobi
		} else {
			residB[i] = r.R - meanOther
		}
	}
	m0bMean := meanOther
	if gotobiToday {
		m0bMean = meanGotobi
	}
	out["m0b"] = distFromResiduals(m0bMean, residB)
	train["n_gotobi"] = len(gotobiYs)
	train["n_non_gotobi"] = len(otherYs)

	// M1
	if len(rows) < minTrainRowsM1 {
		out["m1"] = nil
		out["m1_status"] = fmt.Sprintf("not_fit_train_n_%d_lt_%d", len(rows), minTrainRowsM1)
		out["primary"] = "m0b"
		out["fallback_reason"] = "insufficient_training_rows"
		return out
	}

	cols, excluded := selectColumns(rows)
	train["feature_names"] = cols
	if len(excluded) > 0 {
		train["excluded_features"] = excluded
	}
	if len(cols) == 0 {
		out["m1"] = nil
		out["m1_status"] = "not_fit_no_usable_feature_columns"
		out["primary"] = "m0b"
		out["fallback_reason"] = "no_usable_feature_columns"
		return out
	}

	X := designMatrix(rows, cols)
	lambda, lambdaNote := selectLambda(X, ys)
	beta, xMean, xStd, yMean := fitRidge(X, ys, lambda)
	todayX := todayVector(today, cols, xMean)
	predMean := predictRidge(beta, xMean, xStd, yMean, todayX)

	resid := make([]float64, len(rows))
	for i := range rows {
		resid[i] = ys[i] - predictRidge(beta, xMean, xStd, yMean, X[i])
	}
	out["m1"] = distFromResiduals(predMean, resid)
	out["m1_status"] = "fit"
	out["lambda"] = lambda
	out["lambda_selection"] = lambdaNote
	out["primary"] = "m1"
	return out
}

func distFromResiduals(meanPred float64, resid []float64) distPred {
	return distPred{
		Mean: meanPred,
		Q10:  meanPred + quantile(resid, 0.10),
		Q50:  meanPred + quantile(resid, 0.50),
		Q90:  meanPred + quantile(resid, 0.90),
	}
}

// selectColumns applies the coverage/variance rule. This is not
// feature selection by predictive power (prohibited by the card);
// it only drops columns that are effectively unobserved.
func selectColumns(rows []trainRow) (cols []string, excluded map[string]string) {
	excluded = map[string]string{}
	for _, name := range featureNames {
		n, sum := 0, 0.0
		for _, r := range rows {
			if v := r.Features[name].Value; v != nil {
				n++
				sum += *v
			}
		}
		coverage := float64(n) / float64(len(rows))
		if coverage < minColumnCoverage {
			excluded[name] = fmt.Sprintf("coverage_%.2f_lt_%.2f", coverage, minColumnCoverage)
			continue
		}
		m := sum / float64(n)
		variance := 0.0
		for _, r := range rows {
			if v := r.Features[name].Value; v != nil {
				variance += (*v - m) * (*v - m)
			}
		}
		if variance == 0 {
			excluded[name] = "zero_variance"
			continue
		}
		cols = append(cols, name)
	}
	return cols, excluded
}

// designMatrix returns raw (unstandardised) values with missing
// entries imputed by the column mean of observed training values.
func designMatrix(rows []trainRow, cols []string) [][]float64 {
	means := columnMeans(rows, cols)
	X := make([][]float64, len(rows))
	for i, r := range rows {
		X[i] = make([]float64, len(cols))
		for j, name := range cols {
			if v := r.Features[name].Value; v != nil {
				X[i][j] = *v
			} else {
				X[i][j] = means[j]
			}
		}
	}
	return X
}

func columnMeans(rows []trainRow, cols []string) []float64 {
	means := make([]float64, len(cols))
	for j, name := range cols {
		sum, n := 0.0, 0
		for _, r := range rows {
			if v := r.Features[name].Value; v != nil {
				sum += *v
				n++
			}
		}
		if n > 0 {
			means[j] = sum / float64(n)
		}
	}
	return means
}

func todayVector(today map[string]featureVal, cols []string, colMeans []float64) []float64 {
	x := make([]float64, len(cols))
	for j, name := range cols {
		if v := today[name].Value; v != nil {
			x[j] = *v
		} else {
			x[j] = colMeans[j] // imputed; snapshot still records null + reason
		}
	}
	return x
}

// fitRidge standardises columns using training statistics only and
// solves (Z'Z + lambda I) beta = Z'(y - yMean). The intercept
// (yMean) is unpenalised.
func fitRidge(X [][]float64, y []float64, lambda float64) (beta, xMean, xStd []float64, yMean float64) {
	n := len(X)
	p := len(X[0])
	xMean = make([]float64, p)
	xStd = make([]float64, p)
	for j := 0; j < p; j++ {
		sum := 0.0
		for i := 0; i < n; i++ {
			sum += X[i][j]
		}
		xMean[j] = sum / float64(n)
		variance := 0.0
		for i := 0; i < n; i++ {
			d := X[i][j] - xMean[j]
			variance += d * d
		}
		xStd[j] = math.Sqrt(variance / float64(n))
		if xStd[j] == 0 {
			xStd[j] = 1
		}
	}
	yMean = mean(y)

	// Normal equations on standardised Z.
	A := make([][]float64, p)
	b := make([]float64, p)
	for j := 0; j < p; j++ {
		A[j] = make([]float64, p)
	}
	for i := 0; i < n; i++ {
		z := make([]float64, p)
		for j := 0; j < p; j++ {
			z[j] = (X[i][j] - xMean[j]) / xStd[j]
		}
		yc := y[i] - yMean
		for j := 0; j < p; j++ {
			b[j] += z[j] * yc
			for k := 0; k < p; k++ {
				A[j][k] += z[j] * z[k]
			}
		}
	}
	for j := 0; j < p; j++ {
		A[j][j] += lambda
	}
	beta = solveLinear(A, b)
	return beta, xMean, xStd, yMean
}

func predictRidge(beta, xMean, xStd []float64, yMean float64, x []float64) float64 {
	pred := yMean
	for j := range beta {
		pred += beta[j] * (x[j] - xMean[j]) / xStd[j]
	}
	return pred
}

// selectLambda: expanding walk-forward inside the training period.
// Folds end training at 50/62.5/75/87.5% of rows (initial window at
// least 200 rows when available), test on the next block, with a
// 5-row embargo between train end and test start (mirroring the
// card's Stage 1 embargo). Standardisation is refit per fold.
func selectLambda(X [][]float64, y []float64) (float64, string) {
	n := len(y)
	fracs := []float64{0.5, 0.625, 0.75, 0.875}
	type fold struct{ trainEnd, testStart, testEnd int }
	var folds []fold
	for i, f := range fracs {
		trainEnd := int(float64(n) * f)
		if trainEnd < 60 {
			continue
		}
		testStart := trainEnd + 5 // embargo
		testEnd := n
		if i+1 < len(fracs) {
			testEnd = int(float64(n) * fracs[i+1])
		}
		if testStart >= testEnd {
			continue
		}
		folds = append(folds, fold{trainEnd, testStart, testEnd})
	}
	if len(folds) == 0 {
		return 100, "default_lambda_100_no_walkforward_folds"
	}
	bestLambda, bestMSE := lambdaGrid[0], math.Inf(1)
	for _, lambda := range lambdaGrid {
		se, cnt := 0.0, 0
		for _, fo := range folds {
			beta, xMean, xStd, yMean := fitRidge(X[:fo.trainEnd], y[:fo.trainEnd], lambda)
			for i := fo.testStart; i < fo.testEnd; i++ {
				err := y[i] - predictRidge(beta, xMean, xStd, yMean, X[i])
				se += err * err
				cnt++
			}
		}
		mse := se / float64(cnt)
		if mse < bestMSE {
			bestMSE, bestLambda = mse, lambda
		}
	}
	return bestLambda, fmt.Sprintf("expanding_walkforward_%d_folds_embargo5_mse_%.4f", len(folds), bestMSE)
}

// solveLinear solves A x = b by Gaussian elimination with partial
// pivoting. A and b are modified.
func solveLinear(A [][]float64, b []float64) []float64 {
	p := len(b)
	for col := 0; col < p; col++ {
		pivot := col
		for r := col + 1; r < p; r++ {
			if math.Abs(A[r][col]) > math.Abs(A[pivot][col]) {
				pivot = r
			}
		}
		A[col], A[pivot] = A[pivot], A[col]
		b[col], b[pivot] = b[pivot], b[col]
		if math.Abs(A[col][col]) < 1e-12 {
			continue
		}
		for r := col + 1; r < p; r++ {
			factor := A[r][col] / A[col][col]
			for c := col; c < p; c++ {
				A[r][c] -= factor * A[col][c]
			}
			b[r] -= factor * b[col]
		}
	}
	x := make([]float64, p)
	for i := p - 1; i >= 0; i-- {
		if math.Abs(A[i][i]) < 1e-12 {
			x[i] = 0
			continue
		}
		sum := b[i]
		for c := i + 1; c < p; c++ {
			sum -= A[i][c] * x[c]
		}
		x[i] = sum / A[i][i]
	}
	return x
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	sum := 0.0
	for _, x := range xs {
		sum += x
	}
	return sum / float64(len(xs))
}

// quantile: linear interpolation (type 7, the common default).
func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	sorted := append([]float64(nil), xs...)
	sort.Float64s(sorted)
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}
