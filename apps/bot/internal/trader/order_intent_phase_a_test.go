package trader

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/broker/paper"
	"github.com/moomoo-trading/core/strategy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Phase A fault injection: orders left pending/unknown/partial by a crash or
// a lost answer must block new entries (even after the kill switch is
// released), be re-looked-up periodically, and never be re-sent. Exits are
// never blocked.

// seedUnresolved records an order directly in the store, as a previous run
// that died mid-order would have left it.
func seedUnresolved(t *testing.T, h *harness, clientID, settle, status string) {
	t.Helper()
	order := Order{
		ClientOrderID: clientID, DeploymentID: "dep-00000001", Broker: paper.BrokerName,
		AccountID: "default", StrategyID: "strat-1", StrategyVersionID: "v1",
		Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: settle, Units: d("100"),
	}
	created, err := h.store.CreateOrder(context.Background(), order)
	require.NoError(t, err)
	require.True(t, created)
	switch status {
	case "pending":
	case "unknown":
		require.NoError(t, h.store.MarkOrderUnknown(context.Background(), clientID, "", "answer lost"))
	default:
		t.Fatalf("seedUnresolved: status %q", status)
	}
}

func TestPendingOrderFromPreviousRunBlocksEntriesAtStartUp(t *testing.T) {
	h, f, ops := flakyHarness(t, paper.BrokerName)
	seedUnresolved(t, h, "leftover-pending", "open", "pending")
	setScript(0, map[int]strategy.Signal{10: long(149), 12: long(149)})
	h.poll(10) // start-up scan: re-lookup finds no trace, halts, reports
	h.poll(11) // entry signal

	assert.Equal(t, 0, f.opens, "no entry while a pending order is unresolved")
	assert.Equal(t, []string{"open:pending"}, h.store.statuses(), "never re-sent, never auto-rejected")
	assert.Contains(t, h.kinds(), "error")
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.False(t, ok, "start-up scan halted the broker")

	// Releasing the kill switch does not resume entries: the unresolved
	// order itself blocks them.
	ops.set(KillSwitch{Scope: paper.BrokerName, Active: false})
	h.poll(13)
	assert.Equal(t, 0, f.opens)
	assert.Equal(t, []string{"open:pending"}, h.store.statuses())
}

func TestUnknownOrderBlocksEntriesAfterKillSwitchRelease(t *testing.T) {
	h, f, ops := flakyHarness(t, paper.BrokerName)
	setScript(0, map[int]strategy.Signal{10: long(149), 12: long(149)})
	h.poll(10)
	f.drop = true
	h.poll(11) // answer lost, no trace: unknown + halt
	require.Equal(t, []string{"open:unknown"}, h.store.statuses())

	ops.set(KillSwitch{Scope: paper.BrokerName, Active: false})
	f.drop = false
	h.poll(13) // next signal: still blocked by the unknown order itself
	assert.Equal(t, 1, f.opens, "the unknown order is not re-sent and no new entry is sent")
	assert.Equal(t, []string{"open:unknown"}, h.store.statuses())
}

func TestUnresolvedOrderDoesNotBlockExits(t *testing.T) {
	h, f, _ := flakyHarness(t, paper.BrokerName)
	setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.Exit}})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)

	// An unrelated unresolved order appears (e.g. left by a crash); the
	// exit must still go through.
	seedUnresolved(t, h, "leftover-unknown", "open", "unknown")
	h.poll(12)
	assert.Empty(t, h.openPositions(), "the position was closed despite the unresolved order")
	assert.Equal(t, []string{"open:filled", "open:unknown", "close:filled"}, h.store.statuses())
	_ = f
}

func TestUnknownCloseIsSettledByPeriodicRelookup(t *testing.T) {
	h, f, _ := flakyHarness(t, paper.BrokerName)
	setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.Exit}})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)
	posID := h.openPositions()[0].BrokerPositionID

	f.drop = true // the close executes at the broker but the answer is lost;
	// simulate that by executing it on the paper broker behind the drop.
	h.poll(12)
	require.Equal(t, []string{"open:filled", "close:unknown"}, h.store.statuses())
	require.Len(t, h.openPositions(), 1)

	// The broker did execute it: record that fact for the lookup.
	ack, err := h.paper.PlaceClose(context.Background(), broker.CloseOrder{
		Symbol: "USD_JPY", PositionID: posID, Side: broker.SideSell,
		Type: broker.OrderMarket, Size: d("100"),
	})
	require.NoError(t, err)
	closeClientID := h.store.orderSeq[1]
	f.mu.Lock()
	f.byClient[closeClientID] = ack.OrderID
	f.mu.Unlock()
	f.drop = false

	// Next reconciliation re-looks-up the unknown close and settles it.
	h.feed.mu.Lock()
	h.feed.now = h.feed.now.Add(6 * time.Minute)
	h.feed.mu.Unlock()
	require.NoError(t, h.mgr.PollOnce(context.Background()))

	assert.Equal(t, []string{"open:filled", "close:filled"}, h.store.statuses())
	assert.Empty(t, h.openPositions(), "settled from the fills found by re-lookup")
}

func TestUnknownOpenWithFillsButNoPositionStaysUnresolved(t *testing.T) {
	h, f, ops := flakyHarness(t, paper.BrokerName)
	seedUnresolved(t, h, "leftover-open", "open", "unknown")
	// The order did fill at the broker, but no position was recorded and
	// the planned stop is unknown: it must not be booked automatically.
	ack, err := h.paper.PlaceOpen(context.Background(), broker.OpenOrder{
		Symbol: "USD_JPY", Side: broker.SideBuy, Type: broker.OrderMarket, Size: d("100"),
	})
	require.NoError(t, err)
	f.mu.Lock()
	f.byClient["leftover-open"] = ack.OrderID
	f.mu.Unlock()

	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10) // start-up scan finds the fills
	h.poll(11)

	assert.Equal(t, []string{"open:unknown"}, h.store.statuses(), "not auto-booked")
	assert.Empty(t, h.openPositions())
	assert.Equal(t, 0, f.opens, "no new entry")
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.False(t, ok, "halted for a human")
}

func TestMarkOrderFilledTwiceRecordsOneTrade(t *testing.T) {
	store := newMemStore()
	order := Order{ClientOrderID: "o-1", DeploymentID: "dep-1", Broker: "paper", AccountID: "default",
		Symbol: "USD_JPY", Side: broker.SideBuy, SettleType: "open", Units: d("100")}
	_, err := store.CreateOrder(context.Background(), order)
	require.NoError(t, err)
	fill := Fill{BrokerOrderID: "b-1", BrokerPositionID: "p-1", Size: d("100"), Price: d("150.01"), At: t0}

	require.NoError(t, store.MarkOrderFilled(context.Background(), order, fill))
	require.NoError(t, store.MarkOrderFilled(context.Background(), order, fill))
	assert.Equal(t, 1, store.orders["o-1"].TradeRows, "the same fill recorded twice is one trade")
	assert.Equal(t, "filled", store.orders["o-1"].Status)

	// A partial fill completed later updates the same single trade row.
	order2 := order
	order2.ClientOrderID = "o-2"
	_, err = store.CreateOrder(context.Background(), order2)
	require.NoError(t, err)
	partial := fill
	partial.Size = d("40")
	require.NoError(t, store.MarkOrderPartial(context.Background(), order2, partial, "remainder unaccounted for"))
	assert.Equal(t, "partial", store.orders["o-2"].Status)
	require.NoError(t, store.MarkOrderFilled(context.Background(), order2, fill))
	assert.Equal(t, 1, store.orders["o-2"].TradeRows)
	assert.Equal(t, "100", store.orders["o-2"].FilledQuantity.String())
}

func TestMismatchRehaltsAfterKillSwitchRelease(t *testing.T) {
	h, sb, ops := stopHarness(t)
	h.poll(10)
	_, err := sb.Broker.PlaceOpen(context.Background(), marketOrder())
	require.NoError(t, err)

	h.later(6 * time.Minute)
	require.NoError(t, h.mgr.PollOnce(context.Background()))
	stopped, _ := halted(ops)
	require.True(t, stopped)

	// A human releases the switch while the unknown position is still
	// there: the next reconciliation must halt again.
	ops.set(KillSwitch{Scope: "gmo", Active: false})
	h.later(6 * time.Minute)
	require.NoError(t, h.mgr.PollOnce(context.Background()))
	stopped, why := halted(ops)
	assert.True(t, stopped, "mismatch continuing re-halts after release")
	assert.Contains(t, why, "建玉の不一致")
}

// partialBroker fills only part of every market order, like a real broker
// can. ackStatus and cancelErr shape the failure being injected.
type partialBroker struct {
	*paper.Broker
	mu        sync.Mutex
	ackStatus string // default EXECUTED
	fillSize  string // default 40 of 100
	cancelErr error
	opens     int
	closes    int
	seq       int
	execs     map[string][]broker.Execution
	byClient  map[string]string
	positions []broker.Position
}

func newPartialBroker(b *paper.Broker) *partialBroker {
	return &partialBroker{Broker: b, fillSize: "40",
		execs: map[string][]broker.Execution{}, byClient: map[string]string{}}
}

func (p *partialBroker) record(clientID, settle string, side broker.Side, positionID string) broker.OrderAck {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	orderID := fmt.Sprintf("partial-%d", p.seq)
	status := p.ackStatus
	if status == "" {
		status = "EXECUTED"
	}
	p.byClient[clientID] = orderID
	if status != "EXPIRED" && status != "CANCELED" {
		price := d("150.010")
		if settle == "CLOSE" {
			price = d("150.000")
		}
		p.execs[orderID] = []broker.Execution{{
			ExecutionID: orderID + "-e", OrderID: orderID, PositionID: positionID,
			Symbol: "USD_JPY", Side: side, SettleType: settle,
			Size: d(p.fillSize), Price: price, ExecutedAt: t0.Add(11 * time.Hour),
		}}
	}
	return broker.OrderAck{OrderID: orderID, ClientOrderID: clientID, Status: status}
}

func (p *partialBroker) PlaceOpen(_ context.Context, o broker.OpenOrder) (broker.OrderAck, error) {
	p.mu.Lock()
	p.opens++
	p.mu.Unlock()
	ack := p.record(o.ClientOrderID, "OPEN", o.Side, "pp-partial")
	if ack.Status != "EXPIRED" && ack.Status != "CANCELED" {
		p.mu.Lock()
		p.positions = []broker.Position{{PositionID: "pp-partial", Symbol: "USD_JPY",
			Side: o.Side, Size: d(p.fillSize), OpenPrice: d("150.010"), OpenedAt: t0}}
		p.mu.Unlock()
	}
	return ack, nil
}

func (p *partialBroker) PlaceClose(_ context.Context, o broker.CloseOrder) (broker.OrderAck, error) {
	p.mu.Lock()
	p.closes++
	p.mu.Unlock()
	return p.record(o.ClientOrderID, "CLOSE", o.Side, o.PositionID), nil
}

func (p *partialBroker) Executions(_ context.Context, orderID string) ([]broker.Execution, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]broker.Execution(nil), p.execs[orderID]...), nil
}

func (p *partialBroker) Cancel(_ context.Context, _ string) error { return p.cancelErr }

func (p *partialBroker) FindOrder(_ context.Context, _, clientOrderID string) ([]broker.Execution, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	orderID, ok := p.byClient[clientOrderID]
	if !ok {
		return nil, false, nil
	}
	return append([]broker.Execution(nil), p.execs[orderID]...), true, nil
}

func (p *partialBroker) OpenPositions(_ context.Context, _ string) ([]broker.Position, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]broker.Position(nil), p.positions...), nil
}

func (p *partialBroker) RecentExecutions(_ context.Context, _ string) ([]broker.Execution, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []broker.Execution
	for _, execs := range p.execs {
		out = append(out, execs...)
	}
	return out, nil
}

func partialHarness(t *testing.T) (*harness, *partialBroker, *memOps) {
	h := newHarness(t, Config{FillPollInterval: time.Millisecond, FillPollAttempts: 3})
	pb := newPartialBroker(h.paper)
	h.mgr.Brokers = map[string]broker.Broker{paper.BrokerName: pb}
	ops := withOps(h)
	return h, pb, ops
}

func TestPartialMarketFillWithRemainderCancelledBooksPartialPosition(t *testing.T) {
	h, pb, ops := partialHarness(t)
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	assert.Equal(t, []string{"open:filled"}, h.store.statuses(), "remainder withdrawn: the partial fill is final")
	pos := h.openPositions()
	require.Len(t, pos, 1)
	assert.Equal(t, "40", pos[0].Units.String(), "position is the filled size, not the ordered size")
	assert.Contains(t, h.kinds(), "opened")
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.True(t, ok, "no halt when the remainder is known to be gone")
	_ = pb
}

func TestPartialMarketFillWithRemainderWorkingHaltsAndBlocks(t *testing.T) {
	h, pb, ops := partialHarness(t)
	pb.cancelErr = errors.New("cancel not accepted")
	setScript(0, map[int]strategy.Signal{10: long(149), 12: long(149)})
	h.poll(10)
	h.poll(11)

	assert.Equal(t, []string{"open:partial"}, h.store.statuses(), "remainder unaccounted for: order stays partial")
	pos := h.openPositions()
	require.Len(t, pos, 1)
	assert.Equal(t, "40", pos[0].Units.String(), "the filled part is booked and protected")
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.False(t, ok, "halted")

	// Even with the switch released, the partial order blocks new entries
	// and reconciliation keeps tracking the remainder.
	ops.set(KillSwitch{Scope: paper.BrokerName, Active: false})
	h.poll(13)
	assert.Equal(t, 1, pb.opens, "no new entry while the remainder is unaccounted for")
	assert.Equal(t, []string{"open:partial"}, h.store.statuses())
}

func TestPartialCloseHaltsAndIsNotRetried(t *testing.T) {
	h, pb, ops := partialHarness(t)
	pb.fillSize = "100" // entry fills fully
	setScript(0, map[int]strategy.Signal{10: long(149), 11: {Action: strategy.Exit}})
	h.poll(10)
	h.poll(11)
	require.Len(t, h.openPositions(), 1)

	pb.fillSize = "40" // the close only partly fills
	pb.cancelErr = errors.New("cancel not accepted")
	h.poll(12)

	assert.Equal(t, []string{"open:filled", "close:partial"}, h.store.statuses())
	assert.Len(t, h.openPositions(), 1, "position stays on record until the remainder is accounted for")
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.False(t, ok, "halted")

	h.feed.mu.Lock()
	h.feed.now = h.feed.now.Add(2 * time.Minute)
	h.feed.mu.Unlock()
	require.NoError(t, h.mgr.PollOnce(context.Background()))
	assert.Equal(t, 1, pb.closes, "the partial close is not retried blindly")
}

func TestExpiredAckWithoutFillIsRejectedNotUnknown(t *testing.T) {
	h, pb, ops := partialHarness(t)
	pb.ackStatus = "EXPIRED"
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	assert.Equal(t, []string{"open:rejected"}, h.store.statuses(),
		"an order that ended EXPIRED with no fill is a definite outcome")
	assert.Empty(t, h.openPositions())
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.True(t, ok, "no halt for a definite outcome")
}

func TestUnrecognisedAckStatusIsUnknown(t *testing.T) {
	h, pb, ops := partialHarness(t)
	pb.ackStatus = "SOMETHING_ELSE"
	pb.fillSize = "0"
	setScript(0, map[int]strategy.Signal{10: long(149)})
	h.poll(10)
	h.poll(11)

	assert.Equal(t, []string{"open:unknown"}, h.store.statuses())
	assert.Empty(t, h.openPositions())
	ok, _ := SwitchGuard{Store: ops}.EntriesAllowed(context.Background(), paper.BrokerName)
	assert.False(t, ok, "halted: the order's state cannot be trusted")
}
