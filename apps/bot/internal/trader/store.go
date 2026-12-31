// Package trader runs strategies against a broker: on every closed bar it asks
// the strategy for a signal, checks risk, places orders and records what
// happened. The broker can be the paper broker or a real one; the logic is the
// same.
package trader

import (
	"context"
	"time"

	"github.com/moomoo-trading/core/broker"
	"github.com/moomoo-trading/core/market"
	"github.com/moomoo-trading/core/risk"
	"github.com/moomoo-trading/core/strategy"
	"github.com/shopspring/decimal"
)

// Deployment binds a strategy to an account and instrument. It always runs
// the strategy's active version (see Runner for the switching rule).
type Deployment struct {
	ID         string
	Name       string
	StrategyID string
	Broker     string
	AccountID  string
	Symbol     string
	Timeframe  market.Timeframe
	Units      decimal.Decimal
	Enabled    bool
	// Purpose is PurposeStrategy (default) or PurposeExecutionProbe.
	// A probe deployment measures execution only; its trades are not
	// strategy performance. See probe.go.
	Purpose string

	// EntryOrder is how entries are sent: EntryMarket (default) or EntryLimit.
	EntryOrder string
	// LimitWait is how long a limit entry may wait for a fill before it is cancelled.
	LimitWait time.Duration
	// LimitFallback is what follows an unfilled limit entry: FallbackSkip or FallbackMarket.
	LimitFallback string
	// MaxSpread skips entries while ASK - BID is wider than this; zero means no limit.
	MaxSpread decimal.Decimal
}

const (
	PurposeStrategy       = "strategy"
	PurposeExecutionProbe = "execution_probe"
)

const (
	EntryMarket = "market"
	EntryLimit  = "limit"

	FallbackSkip   = "skip"
	FallbackMarket = "market"
)

// WorkingOrder is a limit entry that was sent and may still be at the broker.
type WorkingOrder struct {
	ClientOrderID string
	BrokerOrderID string
}

// Version is a strategy version: a registered type plus resolved parameters.
type Version struct {
	ID     string
	Type   string
	Params strategy.Params
	// Script is the source of a `script` strategy (empty for built-in types).
	Script string
}

// Position is an open position owned by a deployment.
type Position struct {
	ID               string
	DeploymentID     string
	Broker           string
	AccountID        string
	BrokerPositionID string
	Symbol           string
	Side             broker.Side
	Units            decimal.Decimal
	OpenPrice        decimal.Decimal
	StopPrice        decimal.Decimal
	// ExpectedOpenPrice is the quote the entry was sent at (ASK for a buy,
	// BID for a sell); the fill minus it is the entry slippage. Zero when unknown.
	ExpectedOpenPrice decimal.Decimal
	// StopOrderID is the protective stop order held at the broker, if any.
	StopOrderID       string
	Fees              decimal.Decimal // fees paid so far (entry)
	StrategyID        string
	StrategyVersionID string
	OpenedAt          time.Time
}

// Order is an order the bot is about to send. ClientOrderID is unique, which
// makes order placement idempotent.
type Order struct {
	ClientOrderID     string
	DeploymentID      string
	Broker            string
	AccountID         string
	StrategyID        string
	StrategyVersionID string
	Symbol            string
	Side              broker.Side
	SettleType        string // "open" or "close"
	Units             decimal.Decimal
	BrokerPositionID  string // for closes
}

// UnresolvedOrder is an order whose outcome is not settled: it was recorded
// but never confirmed filled, rejected or cancelled (pending), its result is
// unknown (submitted with an error message), or only part of it filled
// (partial). While one exists on an account, new entries on that account are
// refused; exits are never blocked by it. Working limit entries are not
// unresolved: they are tracked separately (WorkingOrders).
type UnresolvedOrder struct {
	Order
	// Status is the stored status: pending, submitted (unknown) or partial.
	Status string
	// BrokerOrderID is the broker's order ID when it became known.
	BrokerOrderID string
	// FilledQuantity is how much is known to have filled (partial orders).
	FilledQuantity decimal.Decimal
	// Reason is the stored error message, when any.
	Reason string
}

// Closing is how a position was closed.
type Closing struct {
	Price       decimal.Decimal
	RealizedPnL decimal.Decimal // net of all fees
	Fee         decimal.Decimal // fee of the closing fill
	At          time.Time
	// Expected is the quote the close was sent at (BID to close a long, ASK to
	// close a short). Zero when the bot did not send the close itself.
	Expected decimal.Decimal
	// Reason is why it was closed: signal, stop, broker (closed at the broker:
	// its stop, a margin call or by hand) or the kill switch's reason.
	Reason string
}

// Fill is the result of an executed order.
type Fill struct {
	BrokerOrderID    string
	BrokerPositionID string
	Size             decimal.Decimal
	Price            decimal.Decimal
	Fee              decimal.Decimal
	At               time.Time
}

// Store is the persistence the trader needs. Implemented on MySQL and, for
// tests, in memory.
type Store interface {
	// Deployments returns every deployment, enabled or not.
	Deployments(ctx context.Context) ([]Deployment, error)
	ActiveVersion(ctx context.Context, strategyID string) (Version, error)
	Version(ctx context.Context, versionID string) (Version, error)

	OpenPosition(ctx context.Context, deploymentID string) (*Position, error)
	OpenPositions(ctx context.Context, brokerName, accountID string) ([]Position, error)

	// CreateOrder records a pending order. created is false when an order with
	// the same ClientOrderID already exists (the action was already taken).
	CreateOrder(ctx context.Context, o Order) (created bool, err error)
	// MarkOrderFilled records the order's total fill. It is idempotent:
	// calling it again with the same fill must not record a second trade,
	// and calling it with a larger total (the remainder of a partial fill
	// arrived) updates the one trade row to the new total.
	MarkOrderFilled(ctx context.Context, o Order, f Fill) error
	// MarkOrderPartial records that part of the order filled and the rest is
	// still unaccounted for. The partial fill is recorded as the order's
	// (single) trade, so a later MarkOrderFilled with the total replaces it.
	MarkOrderPartial(ctx context.Context, o Order, f Fill, reason string) error
	MarkOrderRejected(ctx context.Context, clientOrderID, reason string) error
	// MarkOrderWorking records that a limit order was accepted and is waiting
	// for a fill, with its price and the stop planned for the position.
	MarkOrderWorking(ctx context.Context, clientOrderID, brokerOrderID string, limit, stop decimal.Decimal) error
	// MarkOrderCancelled records that a working order was withdrawn unfilled.
	MarkOrderCancelled(ctx context.Context, clientOrderID, reason string) error
	// WorkingOrders returns a deployment's limit entries that were left
	// working (the bot stopped before they were filled or cancelled).
	WorkingOrders(ctx context.Context, deploymentID string) ([]WorkingOrder, error)
	// MarkOrderUnknown records that the order was sent but its outcome could
	// not be determined; it needs a human (or reconciliation) to resolve.
	// brokerOrderID is recorded when known ("" keeps any stored one), so the
	// order can be looked up by ID instead of only by client order ID.
	MarkOrderUnknown(ctx context.Context, clientOrderID, brokerOrderID, reason string) error
	// UnresolvedOrders returns the account's orders whose outcome is not
	// settled (pending, unknown or partial), oldest first. Only orders the
	// bot itself recorded (with a deployment) count: rows created through
	// the API were never sent to a broker and must not block entries.
	UnresolvedOrders(ctx context.Context, brokerName, accountID string) ([]UnresolvedOrder, error)

	InsertPosition(ctx context.Context, p Position) error
	// SetPositionStopOrder records (or clears, with "") the broker-side stop order.
	SetPositionStopOrder(ctx context.Context, positionID, stopOrderID string) error
	// ClosePosition closes a position.
	ClosePosition(ctx context.Context, positionID string, c Closing) error
	// PaperTradeCount is how many paper positions of a strategy version on a
	// symbol have been closed (the evidence a version needs before going live).
	PaperTradeCount(ctx context.Context, strategyVersionID, symbol string) (int, error)

	// Exposure returns open positions and realised P&L for the account and for all accounts.
	Exposure(ctx context.Context, brokerName, accountID string, dayStart, weekStart time.Time) (account, global risk.Exposure, err error)
	// RealizedPnL is the total net realised P&L of an account (to restore the paper balance).
	RealizedPnL(ctx context.Context, brokerName, accountID string) (decimal.Decimal, error)
}

// BarDecision is what the strategy decided on one closed bar.
type BarDecision struct {
	DeploymentID string
	BarTime      time.Time
	Close        decimal.Decimal
	Action       string      // strategy.Action
	Holding      broker.Side // side held when the bar was judged, or ""
	Detail       string      // indicator values the strategy saw
	// Result is what became of the signal: "opened: ...", "skipped: ...",
	// "rejected: ...". Empty when there was no signal.
	Result    string
	DecidedAt time.Time
	// Latency breakdown (Phase A / A2): when this poll started, when the
	// closed bars were fetched, and when the order this decision caused was
	// sent, acknowledged and filled. Nil when that step did not happen (no
	// signal, or the order was never sent). FilledAt is the broker-reported
	// execution time. Together with BarTime (+ timeframe) and DecidedAt these
	// split the bar-close-to-fill delay into its segments; recording only,
	// they never influence trading.
	PollStartedAt *time.Time
	BarsFetchedAt *time.Time
	OrderSentAt   *time.Time
	AckAt         *time.Time
	FilledAt      *time.Time
}

// BarRecorder is optionally implemented by a Store to keep bar decisions for
// the UI. Trading never depends on it: a failure is only logged.
type BarRecorder interface {
	RecordBar(ctx context.Context, d BarDecision) error
}

// Guard can block new entries (kill switch). Exits and stops are never blocked.
type Guard interface {
	EntriesAllowed(ctx context.Context, brokerName string) (allowed bool, reason string)
}

// AllowAll is the default guard.
type AllowAll struct{}

func (AllowAll) EntriesAllowed(context.Context, string) (bool, string) { return true, "" }

// Event is something worth telling a human about.
type Event struct {
	Kind       string // opened, closed, rejected, skipped, error
	Deployment Deployment
	Message    string
	At         time.Time
}

// Notifier receives events (Slack etc.). It must not block.
type Notifier interface {
	Notify(e Event)
}

// NoNotify discards events.
type NoNotify struct{}

func (NoNotify) Notify(Event) {}
