package trader

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/paper"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMySQLStore_EndToEnd runs the trader on a migrated database when
// MOONBOT_TEST_DSN is set (use loc=UTC), with the paper broker and a fake feed.
func TestMySQLStore_EndToEnd(t *testing.T) {
	dsn := os.Getenv("MOONBOT_TEST_DSN")
	if dsn == "" {
		t.Skip("MOONBOT_TEST_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()

	const (
		strategyID = "e2e00000-0000-0000-0000-000000000001"
		versionID  = "e2e00000-0000-0000-0000-000000000002"
		deployID   = "e2e00000-0000-0000-0000-000000000003"
		account    = "e2e-test"
	)
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM trades WHERE account_id = '` + account + `'`,
			`DELETE FROM orders WHERE account_id = '` + account + `'`,
			`DELETE FROM positions WHERE account_id = '` + account + `'`,
			`DELETE FROM bar_decisions WHERE deployment_id = '` + deployID + `'`,
			`DELETE FROM deployments WHERE id = '` + deployID + `'`,
			`DELETE FROM strategy_packages WHERE id = '` + strategyID + `'`, // cascades to versions and params
		} {
			_, err := db.ExecContext(ctx, q)
			require.NoError(t, err)
		}
	}
	cleanup()
	defer cleanup()

	exec := func(q string, args ...any) {
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO strategy_packages (id, name, author) VALUES (?, 'e2e', 'test')`, strategyID)
	exec(`INSERT INTO strategy_versions (id, package_id, version, code, is_active) VALUES (?, ?, '1', 'test_scripted', TRUE)`, versionID, strategyID)
	exec(`INSERT INTO strategy_params (id, version_id, param_name, param_type, default_value) VALUES (UUID(), ?, 'variant', 'number', '0')`, versionID)
	// A dedicated account keeps clear of the seeded deployment's unique (broker, account, symbol).
	exec(`INSERT INTO deployments (id, name, strategy_id, broker, account_id, symbol, timeframe, units, enabled)
VALUES (?, 'e2e', ?, 'paper', ?, 'USD_JPY', '1h', 100, TRUE)`, deployID, strategyID, account)

	store := &MySQLStore{DB: db}
	deployments, err := store.Deployments(ctx)
	require.NoError(t, err)
	var found bool
	for _, dp := range deployments {
		found = found || (dp.ID == deployID && dp.Enabled && dp.Units.String() == "100")
	}
	require.True(t, found)

	v, err := store.ActiveVersion(ctx, strategyID)
	require.NoError(t, err)
	assert.Equal(t, Version{ID: versionID, Type: "test_scripted", Params: strategy.Params{"variant": 0}}, v)

	f := newFeed()
	pb := paper.New(f, paper.Options{AccountID: account, InitialBalance: d("30000"), FeeRate: d("0.00002"), Now: f.clock})
	mgr := &Manager{
		Store: store, Brokers: map[string]broker.Broker{paper.BrokerName: pb}, Now: f.clock,
		Config: Config{AccountLimits: risk.Limits{MaxDailyLossJPY: 100}},
		Logf:   t.Logf,
	}
	// Only run our deployment: other rows in a shared database are not ours to trade.
	mgr.Store = onlyDeployment{Store: store, id: deployID}

	setScript(0, map[int]strategy.Signal{10: long(149), 12: long(148)})
	f.at(10)
	require.NoError(t, mgr.PollOnce(ctx))
	f.at(11)
	require.NoError(t, mgr.PollOnce(ctx))

	pos, err := store.OpenPosition(ctx, deployID)
	require.NoError(t, err)
	require.NotNil(t, pos)
	assert.Equal(t, broker.SideBuy, pos.Side)
	assert.Equal(t, "150.01", pos.OpenPrice.String())
	assert.Equal(t, "149", pos.StopPrice.String())
	assert.Equal(t, versionID, pos.StrategyVersionID)
	assert.Equal(t, time.UTC, pos.OpenedAt.Location())

	// A limit entry waiting for its fill: listed as working, counted as a
	// position slot, and gone from both once it is cancelled.
	working := Order{ClientOrderID: "e2e-limit-1", DeploymentID: deployID, Broker: "paper", AccountID: account,
		StrategyID: strategyID, StrategyVersionID: versionID, Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: "open", Units: d("100")}
	created, err := store.CreateOrder(ctx, working)
	require.NoError(t, err)
	require.True(t, created)
	before, _, err := store.Exposure(ctx, "paper", account, t0, t0)
	require.NoError(t, err)
	require.NoError(t, store.MarkOrderWorking(ctx, working.ClientOrderID, "po-123", d("150.000"), d("149.000")))
	list, err := store.WorkingOrders(ctx, deployID)
	require.NoError(t, err)
	assert.Equal(t, []WorkingOrder{{ClientOrderID: "e2e-limit-1", BrokerOrderID: "po-123"}}, list)
	during, _, err := store.Exposure(ctx, "paper", account, t0, t0)
	require.NoError(t, err)
	assert.Equal(t, before.OpenPositions+1, during.OpenPositions)
	require.NoError(t, store.MarkOrderCancelled(ctx, working.ClientOrderID, "not filled"))
	list, err = store.WorkingOrders(ctx, deployID)
	require.NoError(t, err)
	assert.Empty(t, list)
	after, _, err := store.Exposure(ctx, "paper", account, t0, t0)
	require.NoError(t, err)
	assert.Equal(t, before.OpenPositions, after.OpenPositions)
	exec(`DELETE FROM orders WHERE client_order_id = ?`, working.ClientOrderID) // keep the checks below to the trader's own orders

	// The entry settings of a deployment round-trip.
	exec(`UPDATE deployments SET entry_order = 'limit', limit_wait_seconds = 45, limit_fallback = 'market', max_spread = 0.02 WHERE id = ?`, deployID)
	deployments, err = store.Deployments(ctx)
	require.NoError(t, err)
	for _, dp := range deployments {
		if dp.ID == deployID {
			assert.Equal(t, EntryLimit, dp.EntryOrder)
			assert.Equal(t, 45*time.Second, dp.LimitWait)
			assert.Equal(t, FallbackMarket, dp.LimitFallback)
			assert.Equal(t, "0.02", dp.MaxSpread.String())
		}
	}

	// A bar decision is one row per bar: recording it again replaces it.
	decision := BarDecision{DeploymentID: deployID, BarTime: t0, Close: d("150.001"), Action: "HOLD", Detail: "first", DecidedAt: t0.Add(time.Hour)}
	require.NoError(t, store.RecordBar(ctx, decision))
	decision.Action, decision.Holding, decision.Detail = "ENTER_LONG", broker.SideBuy, "second"
	require.NoError(t, store.RecordBar(ctx, decision))
	var kept int
	var action, holding, detail string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*), MAX(action), MAX(holding), MAX(detail) FROM bar_decisions WHERE deployment_id = ?`, deployID).
		Scan(&kept, &action, &holding, &detail))
	assert.Equal(t, 1, kept)
	assert.Equal(t, []string{"ENTER_LONG", "BUY", "second"}, []string{action, holding, detail})

	// The broker-side stop order ID round-trips (and can be cleared).
	require.NoError(t, store.SetPositionStopOrder(ctx, pos.ID, "987654321"))
	pos, err = store.OpenPosition(ctx, deployID)
	require.NoError(t, err)
	assert.Equal(t, "987654321", pos.StopOrderID)
	require.NoError(t, store.SetPositionStopOrder(ctx, pos.ID, ""))
	pos, err = store.OpenPosition(ctx, deployID)
	require.NoError(t, err)
	assert.Empty(t, pos.StopOrderID)

	// The same decision cannot be recorded twice.
	created, err = store.CreateOrder(ctx, Order{ClientOrderID: fmt.Sprintf("%s-%d-open", deploymentKey(deployID), t0.Add(10*time.Hour).Unix()), Broker: "paper",
		AccountID: account, Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: "open", Units: d("100")})
	require.NoError(t, err)
	assert.False(t, created)

	// Restart: a fresh paper broker gets its state back from the database.
	pb2 := paper.New(f, paper.Options{AccountID: account, InitialBalance: d("30000"), FeeRate: d("0.00002"), Now: f.clock})
	require.NoError(t, RestorePaper(ctx, store, pb2, d("30000")))
	a1, _ := pb.Assets(ctx)
	a2, _ := pb2.Assets(ctx)
	assert.Equal(t, a1.Equity.String(), a2.Equity.String())
	assert.Equal(t, a1.AvailableMargin.String(), a2.AvailableMargin.String())

	// Stop out, then the daily loss limit rejects the next entry.
	f.quote("148.900", "148.910")
	mgr.OnTick(ctx, f.tick())
	pos, err = store.OpenPosition(ctx, deployID)
	require.NoError(t, err)
	assert.Nil(t, pos)

	realized, err := store.RealizedPnL(ctx, "paper", account)
	require.NoError(t, err)
	assert.Equal(t, "-111.59782", realized.String())

	acct, global, err := store.Exposure(ctx, "paper", account, risk.TradingDayStart(f.clock()), risk.TradingWeekStart(f.clock()))
	require.NoError(t, err)
	assert.Equal(t, 0, acct.OpenPositions)
	assert.InDelta(t, -111.59782, acct.DailyPnLJPY, 1e-6)
	assert.InDelta(t, -111.59782, acct.WeeklyPnLJPY, 1e-6)
	assert.LessOrEqual(t, global.DailyPnLJPY, acct.DailyPnLJPY+1e-6, "global includes this account")

	f.quote("150.000", "150.010")
	f.at(13)
	require.NoError(t, mgr.PollOnce(ctx))

	// created_at has second precision, so compare without relying on row order.
	rows, err := db.QueryContext(ctx,
		`SELECT settle_type, status, COALESCE(error_message, '') FROM orders WHERE account_id = ?`, account)
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	var rejection string
	for rows.Next() {
		var settle, status, reason string
		require.NoError(t, rows.Scan(&settle, &status, &reason))
		got = append(got, settle+":"+status)
		if status == "rejected" {
			rejection = reason
		}
	}
	assert.ElementsMatch(t, []string{"open:filled", "close:filled", "open:rejected"}, got)
	assert.Contains(t, rejection, "daily_loss")

	var trades int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trades WHERE account_id = ?`, account).Scan(&trades))
	assert.Equal(t, 2, trades, "one trade per fill")

	// The closed position keeps what was expected next to what happened.
	var expOpen, initialStop, expClose, reason string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT expected_open_price, initial_stop_price, expected_close_price, exit_reason
FROM positions WHERE account_id = ? AND status = 'closed'`, account).Scan(&expOpen, &initialStop, &expClose, &reason))
	assert.Equal(t, "150.01000000", expOpen, "the ASK the entry was sent at")
	assert.Equal(t, "149.00000000", initialStop)
	assert.NotEmpty(t, expClose)
	assert.NotEmpty(t, reason)

	n, err := store.PaperTradeCount(ctx, versionID, "USD_JPY")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	n, err = store.PaperTradeCount(ctx, versionID, "EUR_JPY")
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

// onlyDeployment narrows Deployments to one row.
type onlyDeployment struct {
	Store
	id string
}

func (o onlyDeployment) Deployments(ctx context.Context) ([]Deployment, error) {
	all, err := o.Store.Deployments(ctx)
	if err != nil {
		return nil, err
	}
	var out []Deployment
	for _, d := range all {
		if d.ID == o.id {
			out = append(out, d)
		}
	}
	return out, nil
}

// TestMySQLStore_OrderIntentPhaseA covers the Phase A store behaviour on a
// migrated database (including migration 021): recording a fill twice keeps
// one trade row, a partial fill completed later updates that row, and
// unresolved orders are listed for the entry block. Skipped without
// MOONBOT_TEST_DSN, like the end-to-end test above.
func TestMySQLStore_OrderIntentPhaseA(t *testing.T) {
	dsn := os.Getenv("MOONBOT_TEST_DSN")
	if dsn == "" {
		t.Skip("MOONBOT_TEST_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	store := &MySQLStore{DB: db}

	const (
		deployID = "e2e00000-0000-0000-0000-0000000000a1"
		account  = "e2e-phase-a"
	)
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM trades WHERE account_id = '` + account + `'`,
			`DELETE FROM orders WHERE account_id = '` + account + `'`,
		} {
			_, err := db.ExecContext(ctx, q)
			require.NoError(t, err)
		}
	}
	cleanup()
	defer cleanup()

	mkOrder := func(clientID string) Order {
		return Order{ClientOrderID: clientID, DeploymentID: deployID, Broker: "paper", AccountID: account,
			Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: "open", Units: d("100")}
	}
	tradeCount := func(clientID string) int {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM trades t JOIN orders o ON o.id = t.order_id WHERE o.client_order_id = ?`,
			clientID).Scan(&n))
		return n
	}

	// The same fill recorded twice is one trade row.
	order := mkOrder("phase-a-filled")
	_, err = store.CreateOrder(ctx, order)
	require.NoError(t, err)
	fill := Fill{BrokerOrderID: "b-1", BrokerPositionID: "p-1", Size: d("100"), Price: d("150.01"), At: t0}
	require.NoError(t, store.MarkOrderFilled(ctx, order, fill))
	require.NoError(t, store.MarkOrderFilled(ctx, order, fill))
	assert.Equal(t, 1, tradeCount("phase-a-filled"))

	// A partial fill, then the total: still one row, updated to the total,
	// and the order leaves the unresolved list only once filled.
	partialOrder := mkOrder("phase-a-partial")
	_, err = store.CreateOrder(ctx, partialOrder)
	require.NoError(t, err)
	partial := fill
	partial.Size = d("40")
	require.NoError(t, store.MarkOrderPartial(ctx, partialOrder, partial, "remainder unaccounted for"))
	assert.Equal(t, 1, tradeCount("phase-a-partial"))

	unresolved, err := store.UnresolvedOrders(ctx, "paper", account)
	require.NoError(t, err)
	require.Len(t, unresolved, 1)
	assert.Equal(t, "phase-a-partial", unresolved[0].ClientOrderID)
	assert.Equal(t, "partial", unresolved[0].Status)
	assert.Equal(t, "40", unresolved[0].FilledQuantity.String())

	require.NoError(t, store.MarkOrderFilled(ctx, partialOrder, fill))
	assert.Equal(t, 1, tradeCount("phase-a-partial"))
	var qty string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT t.quantity FROM trades t JOIN orders o ON o.id = t.order_id WHERE o.client_order_id = 'phase-a-partial'`).Scan(&qty))
	assert.Equal(t, "100.00000000", qty)

	// Pending and unknown orders are unresolved; a working limit entry and
	// an API-created row (no deployment) are not.
	pending := mkOrder("phase-a-pending")
	_, err = store.CreateOrder(ctx, pending)
	require.NoError(t, err)
	unknown := mkOrder("phase-a-unknown")
	_, err = store.CreateOrder(ctx, unknown)
	require.NoError(t, err)
	require.NoError(t, store.MarkOrderUnknown(ctx, "phase-a-unknown", "b-unknown", "answer lost"))
	working := mkOrder("phase-a-working")
	_, err = store.CreateOrder(ctx, working)
	require.NoError(t, err)
	require.NoError(t, store.MarkOrderWorking(ctx, "phase-a-working", "b-working", d("150.000"), d("149.000")))
	_, err = db.ExecContext(ctx, `
INSERT INTO orders (id, client_order_id, broker, account_id, symbol, side, order_type, quantity, status)
VALUES (UUID(), 'phase-a-api', 'paper', ?, 'USD_JPY', 'buy', 'market', 100, 'pending')`, account)
	require.NoError(t, err)

	unresolved, err = store.UnresolvedOrders(ctx, "paper", account)
	require.NoError(t, err)
	var ids []string
	for _, u := range unresolved {
		ids = append(ids, u.ClientOrderID+":"+u.Status)
		if u.ClientOrderID == "phase-a-unknown" {
			assert.Equal(t, "b-unknown", u.BrokerOrderID, "the broker order ID is kept for re-lookup")
		}
	}
	assert.ElementsMatch(t, []string{"phase-a-pending:pending", "phase-a-unknown:submitted"}, ids)
}

// TestMySQLStore_ReplayRecording checks the append-only session and
// decision inserts (migration 022) against a migrated database when
// MOONBOT_TEST_DSN is set.
func TestMySQLStore_ReplayRecording(t *testing.T) {
	dsn := os.Getenv("MOONBOT_TEST_DSN")
	if dsn == "" {
		t.Skip("MOONBOT_TEST_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	store := &MySQLStore{DB: db}

	const deployID = "e2e00000-0000-0000-0000-0000000000r0"
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM decision_log WHERE deployment_id = '` + deployID + `'`,
			`DELETE FROM strategy_sessions WHERE deployment_id = '` + deployID + `'`,
		} {
			_, err := db.ExecContext(ctx, q)
			require.NoError(t, err)
		}
	}
	cleanup()
	defer cleanup()

	first, last := t0, t0.Add(9*time.Hour)
	sess := StrategySession{
		ID: "e2e00000-0000-0000-0000-0000000000s1", DeploymentID: deployID,
		StartedAt: t0.Add(10 * time.Hour), Reason: "start",
		StrategyVersionID: "v1", StrategyType: "test_scripted",
		ParamsJSON: `{}`, ScriptSHA256: fmt.Sprintf("%064d", 1),
		WarmupFirstBar: &first, WarmupLastBar: &last, WarmupBars: 10,
		WarmupJSON: `[]`, WarmupHash: fmt.Sprintf("%064d", 2),
		CodeRevision: "unknown", ConfigJSON: `{}`, ConfigHash: fmt.Sprintf("%064d", 3),
	}
	require.NoError(t, store.RecordSession(ctx, sess))

	dec := DecisionRecord{
		DeploymentID: deployID, SessionID: sess.ID,
		BarTime: t0.Add(10 * time.Hour), DecidedAt: t0.Add(11*time.Hour + 5*time.Second),
		Action: "HOLD", IntentClass: "hold",
		InputJSON: `{}`, ResultJSON: `{}`, // GateJSON empty: stored as NULL
		InputHash: fmt.Sprintf("%064d", 4), ConfigHash: sess.ConfigHash,
		ResultHash: fmt.Sprintf("%064d", 5), RecordedAt: t0.Add(11*time.Hour + 5*time.Second),
	}
	require.NoError(t, store.RecordDecision(ctx, dec))
	// A re-judged bar appends a second row instead of overwriting.
	require.NoError(t, store.RecordDecision(ctx, dec))

	var sessions, decisions int
	var gate sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM strategy_sessions WHERE deployment_id = ?`, deployID).Scan(&sessions))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*), MAX(gate_json) FROM decision_log WHERE deployment_id = ?`, deployID).
		Scan(&decisions, &gate))
	assert.Equal(t, 1, sessions)
	assert.Equal(t, 2, decisions)
	assert.False(t, gate.Valid, "HOLD gate_json is NULL")
}
