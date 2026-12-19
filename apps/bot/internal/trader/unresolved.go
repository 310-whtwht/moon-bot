package trader

import (
	"context"
	"fmt"

	"github.com/moomoo-trading/core/broker"
	"github.com/shopspring/decimal"
)

// This file is the Phase A boundary around orders whose outcome is not
// settled (pending, unknown or partial):
//
//   - While one exists on the account, new entries are refused. Releasing
//     the kill switch does not resume entries; only resolving the order
//     does. Exits and protective stops are never blocked.
//   - At start-up and on every reconciliation the runner re-looks-up its
//     own unresolved orders. Nothing is ever re-sent: the broker is only
//     asked what happened.
//   - A close whose fills turn up is settled from them. An open whose fills
//     turn up without a recorded position is NOT booked automatically (the
//     planned stop is not stored with a market order), so it stays
//     unresolved for a human, with entries blocked meanwhile.

// entriesBlockedByUnresolved reports whether an unresolved order on the
// account refuses a new entry. A store error refuses too (fail closed).
func (r *Runner) entriesBlockedByUnresolved(ctx context.Context) (bool, string) {
	orders, err := r.store.UnresolvedOrders(ctx, r.dep.Broker, r.dep.AccountID)
	// Record the input itself (count, first order, read failure), not
	// only the refusal message, so the decision can be re-run (R3a).
	r.gateSet("unresolved_input", unresolvedInputCanonical(orders, err))
	if err != nil {
		return true, fmt.Sprintf("entry refused: unresolved orders could not be read (%v)", err)
	}
	if len(orders) == 0 {
		return false, ""
	}
	o := orders[0]
	return true, fmt.Sprintf("entry refused: order %s (%s %s %s) is %s and unresolved; "+
		"new entries stay blocked until it is resolved (releasing the kill switch does not resume them)",
		o.ClientOrderID, o.SettleType, o.Side, o.Symbol, o.Status)
}

// scanUnresolvedAtStartUp runs once when the runner first loads: leftover
// pending/unknown/partial orders from a previous run are re-looked-up, and
// whatever remains unresolved halts new entries and is reported.
func (r *Runner) scanUnresolvedAtStartUp(ctx context.Context) {
	r.resolveUnresolved(ctx)
	orders, err := r.store.UnresolvedOrders(ctx, r.dep.Broker, r.dep.AccountID)
	if err != nil {
		r.logf("%s: scan unresolved orders at start-up: %v", r.dep.Name, err)
		return
	}
	if len(orders) == 0 {
		return
	}
	if r.halt != nil {
		r.halt(ctx, r.dep.Broker, fmt.Sprintf("未解決の注文が %d 件あります", len(orders)))
	}
	for _, o := range orders {
		r.notifyUnresolved(o, "start-up",
			fmt.Sprintf("起動時に未解決の注文 %s（%s %s %s、状態 %s）が残っています。新規エントリーは止めたままです。ブローカーの画面で確認してください",
				o.ClientOrderID, o.SettleType, o.Side, o.Symbol, o.Status))
	}
}

// resolveUnresolved re-looks-up this deployment's unresolved orders at the
// broker. It runs at start-up and on every reconciliation, so an unknown
// order is retried until it settles instead of being forgotten once the
// kill switch is released.
func (r *Runner) resolveUnresolved(ctx context.Context) {
	orders, err := r.store.UnresolvedOrders(ctx, r.dep.Broker, r.dep.AccountID)
	if err != nil {
		r.logf("%s: load unresolved orders: %v", r.dep.Name, err)
		return
	}
	for _, o := range orders {
		if o.DeploymentID != r.dep.ID {
			continue // another deployment's runner looks after its own
		}
		r.resolveOneUnresolved(ctx, o)
	}
}

func (r *Runner) resolveOneUnresolved(ctx context.Context, o UnresolvedOrder) {
	execs, found, err := r.lookupUnresolved(ctx, o)
	if err != nil {
		r.logf("%s: re-lookup unresolved order %s: %v", r.dep.Name, o.ClientOrderID, err)
		return
	}
	filled := filledSize(execs)

	switch {
	case filled.GreaterThanOrEqual(o.Units) && len(execs) > 0:
		r.resolveFilledUnresolved(ctx, o, fillOf(execs))
	case filled.IsPositive():
		// Part filled, the remainder still unaccounted for: record the
		// partial fill and keep tracking it on every reconciliation.
		fill := fillOf(execs)
		reason := fmt.Sprintf("partially filled %s of %s; remainder unaccounted for", filled.String(), o.Units.String())
		if err := r.store.MarkOrderPartial(ctx, o.Order, fill, reason); err != nil {
			r.logf("%s: record partial fill of %s: %v", r.dep.Name, o.ClientOrderID, err)
		}
		if r.halt != nil {
			r.halt(ctx, r.dep.Broker, "注文が一部だけ約定しています: "+o.ClientOrderID)
		}
		r.notifyUnresolved(o, "partial:"+filled.String(),
			fmt.Sprintf("注文 %s は %s / %s だけ約定し、残りが確認できません。新規エントリーは止めたままです。ブローカーの画面で確認してください",
				o.ClientOrderID, filled.String(), o.Units.String()))
	case found:
		r.notifyUnresolved(o, "working",
			fmt.Sprintf("注文 %s はブローカーで有効なままです（約定なし）。解決するまで新規エントリーは止めたままです", o.ClientOrderID))
	default:
		// No trace is not proof the order never executed (the lookup only
		// covers recent fills and working orders), so it is never marked
		// rejected automatically; a human resolves it.
		r.notifyUnresolved(o, "no-trace",
			fmt.Sprintf("注文 %s の痕跡がブローカーに見つかりません。未実行とは断定できないため、解決するまで新規エントリーは止めたままです。ブローカーの画面で確認してください",
				o.ClientOrderID))
	}
}

// lookupUnresolved asks the broker what happened to one unresolved order,
// by broker order ID when known, else by client order ID. found means the
// broker knows the order (filled or still working).
func (r *Runner) lookupUnresolved(ctx context.Context, o UnresolvedOrder) ([]broker.Execution, bool, error) {
	if o.BrokerOrderID != "" {
		execs, err := r.broker.Executions(ctx, o.BrokerOrderID)
		if err != nil {
			return nil, false, err
		}
		if len(execs) > 0 {
			return execs, true, nil
		}
		if checker, ok := r.broker.(interface {
			OrderActive(ctx context.Context, orderID string) (bool, error)
		}); ok {
			active, err := checker.OrderActive(ctx, o.BrokerOrderID)
			if err != nil {
				return nil, false, err
			}
			return nil, active, nil
		}
		// No way to ask whether it is still working: fall through to the
		// client-order-ID lookup, which checks the working orders.
	}
	finder, ok := r.broker.(broker.OrderLookup)
	if !ok {
		return nil, false, fmt.Errorf("broker cannot look orders up")
	}
	return finder.FindOrder(ctx, o.Symbol, o.ClientOrderID)
}

// resolveFilledUnresolved settles an unresolved order whose fills have
// turned up in full.
func (r *Runner) resolveFilledUnresolved(ctx context.Context, o UnresolvedOrder, fill Fill) {
	switch o.SettleType {
	case "close":
		pos := r.pos
		if pos == nil || (o.BrokerPositionID != "" && pos.BrokerPositionID != o.BrokerPositionID) {
			// The position it closed is not the one on record here; leave
			// both for a human rather than guessing.
			r.notifyUnresolved(o, "close-filled-other-position",
				fmt.Sprintf("決済注文 %s の約定が見つかりましたが、対応する建玉が記録と一致しません。ブローカーの画面で確認してください", o.ClientOrderID))
			return
		}
		if err := r.store.MarkOrderFilled(ctx, o.Order, fill); err != nil {
			r.logf("%s: record fill of %s: %v", r.dep.Name, o.ClientOrderID, err)
			return
		}
		if err := r.settleClose(ctx, pos, fill, decimal.Zero, "resolved"); err != nil {
			r.logf("%s: settle resolved close %s: %v", r.dep.Name, o.ClientOrderID, err)
			return
		}
		r.notify("closed", fmt.Sprintf("未解決だった決済注文 %s の約定を確認し、建玉を精算しました", o.ClientOrderID))
	case "open":
		// Booked already (the bot died after recording the position but
		// before the order): only the order row needs settling.
		if pos, err := r.store.OpenPosition(ctx, r.dep.ID); err == nil && pos != nil &&
			fill.BrokerPositionID != "" && pos.BrokerPositionID == fill.BrokerPositionID {
			if err := r.store.MarkOrderFilled(ctx, o.Order, fill); err != nil {
				r.logf("%s: record fill of %s: %v", r.dep.Name, o.ClientOrderID, err)
				return
			}
			if r.pos == nil {
				r.pos = pos
			}
			r.notify("opened", fmt.Sprintf("未解決だった注文 %s の約定を確認しました（建玉は記録済み）", o.ClientOrderID))
			return
		}
		// A position exists at the broker but not on record, and the
		// planned stop was never stored with the order. Booking it with an
		// invented stop would be worse than stopping: keep it unresolved.
		if r.halt != nil {
			r.halt(ctx, r.dep.Broker, "未解決注文の約定が見つかりました（建玉未記録）: "+o.ClientOrderID)
		}
		r.notifyUnresolved(o, "open-filled-unrecorded",
			fmt.Sprintf("注文 %s は約定していましたが、建玉が記録されていません（%s %s @ %s）。自動では記帳しないため、新規エントリーは止めたままです。ブローカーの画面で確認してください",
				o.ClientOrderID, o.Side, fill.Size.String(), fill.Price.String()))
	default:
		r.notifyUnresolved(o, "filled-unknown-settle-type",
			fmt.Sprintf("注文 %s の約定が見つかりましたが、決済区分 %q を処理できません。ブローカーの画面で確認してください",
				o.ClientOrderID, o.SettleType))
	}
}

// notifyUnresolved reports one unresolved state once per process; a restart
// reports it again (the start-up scan), and a changed state reports anew.
func (r *Runner) notifyUnresolved(o UnresolvedOrder, state, msg string) {
	if r.unresolvedNotified == nil {
		r.unresolvedNotified = map[string]map[string]bool{}
	}
	seen := r.unresolvedNotified[o.ClientOrderID]
	if seen == nil {
		seen = map[string]bool{}
		r.unresolvedNotified[o.ClientOrderID] = seen
	}
	if seen[state] {
		return
	}
	seen[state] = true
	r.notify("error", msg)
}
