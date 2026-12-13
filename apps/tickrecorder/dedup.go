package main

import (
	"time"

	"github.com/moomoo-trading/core/market"
	"github.com/shopspring/decimal"
)

// dedupFilter sits in front of the writer and drops ticks whose quote
// is unchanged since the last recorded row for that symbol. The GMO
// public stream pushes roughly 10 updates/sec/symbol even when the
// quote is frozen (weekend CLOSE), so most rows carry no information.
//
// A tick is recorded when any of these holds:
//   - it is the first tick for the symbol since start, date rotation,
//     or reset (no recorded quote to compare against)
//   - bid, ask, or status changed versus the last recorded row
//     (numeric comparison; a server_ms-only change is not a change)
//   - heartbeat > 0 and at least heartbeat has elapsed since the last
//     recorded row for the symbol (keeps "quiet market" distinguishable
//     from "recorder/connection dead": a gap of 2x heartbeat with no
//     rows at all means missing data)
//   - the gap since the last received tick for the symbol exceeds
//     reconnectGap, i.e. the stream was interrupted and reconnected;
//     the first row after reconnect is always recorded so the missing
//     interval is never papered over as quiet
//
// Heartbeat rows use the exact same CSV format as change rows; no
// columns are added. Change events are never dropped, so downstream
// feature computation over the change-event series is unaffected.
type dedupFilter struct {
	heartbeat    time.Duration
	reconnectGap time.Duration
	last         map[string]recordedQuote
}

type recordedQuote struct {
	bid        decimal.Decimal
	ask        decimal.Decimal
	status     market.MarketStatus
	recordedAt time.Time // recv time of the last recorded row
	receivedAt time.Time // recv time of the last received tick
}

// defaultReconnectGap: normal push cadence is ~0.1s/symbol even when
// frozen, so a 10s silence means the stream stalled or reconnected.
const defaultReconnectGap = 10 * time.Second

func newDedupFilter(heartbeat time.Duration) *dedupFilter {
	return &dedupFilter{
		heartbeat:    heartbeat,
		reconnectGap: defaultReconnectGap,
		last:         map[string]recordedQuote{},
	}
}

// reset forgets all recorded quotes, so the next tick per symbol is
// always recorded. Called on JST date rotation.
func (f *dedupFilter) reset() {
	f.last = map[string]recordedQuote{}
}

// accept reports whether tick (received at recv) should be recorded.
func (f *dedupFilter) accept(tick market.Tick, recv time.Time) bool {
	symbol := tick.Key.Symbol
	prev, ok := f.last[symbol]
	if !ok {
		f.last[symbol] = recordedQuote{tick.Bid, tick.Ask, tick.Status, recv, recv}
		return true
	}
	changed := !tick.Bid.Equal(prev.bid) || !tick.Ask.Equal(prev.ask) || tick.Status != prev.status
	heartbeatDue := f.heartbeat > 0 && !recv.Before(prev.recordedAt.Add(f.heartbeat))
	reconnected := recv.Sub(prev.receivedAt) > f.reconnectGap
	prev.receivedAt = recv
	if changed || heartbeatDue || reconnected {
		prev.bid, prev.ask, prev.status = tick.Bid, tick.Ask, tick.Status
		prev.recordedAt = recv
		f.last[symbol] = prev
		return true
	}
	f.last[symbol] = prev
	return false
}
