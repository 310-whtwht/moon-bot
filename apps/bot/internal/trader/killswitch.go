package trader

import (
	"context"
	"fmt"
	"time"
)

// GlobalScope is the kill switch that covers every broker.
const GlobalScope = "global"

// KillSwitch is one row of kill_switches. Scope is GlobalScope or a broker name.
type KillSwitch struct {
	Scope          string
	Active         bool
	ClosePositions bool
	Reason         string
	UpdatedBy      string
	UpdatedAt      time.Time
}

// covers reports whether an active switch applies to the broker.
func (k KillSwitch) covers(brokerName string) bool {
	return k.Active && (k.Scope == GlobalScope || k.Scope == brokerName)
}

// KillStore reads the kill switches.
type KillStore interface {
	KillSwitches(ctx context.Context) ([]KillSwitch, error)
}

// SwitchGuard blocks new entries while a kill switch covers the broker.
// EnvActive is the switch set through the bot's environment (KILL_SWITCH=true),
// which works even when the database is unreachable.
type SwitchGuard struct {
	Store     KillStore
	EnvActive bool
}

// guardInput is what a guard decision was made from, for replay recording
// (R3a): the environment switch, the switch rows as read, and whether the
// rows could be read at all. Recording only; the decision is unchanged.
type guardInput struct {
	EnvActive bool
	// SwitchesRead is false when the environment switch short-circuited
	// before the store was consulted, so "no rows" and "rows not read"
	// stay distinguishable in the record.
	SwitchesRead bool
	Switches     []KillSwitch
	ReadErr      error
}

func (g SwitchGuard) EntriesAllowed(ctx context.Context, brokerName string) (bool, string) {
	allowed, reason, _ := g.entriesAllowedDetail(ctx, brokerName)
	return allowed, reason
}

// entriesAllowedDetail is EntriesAllowed plus the input it decided from.
func (g SwitchGuard) entriesAllowedDetail(ctx context.Context, brokerName string) (bool, string, guardInput) {
	in := guardInput{EnvActive: g.EnvActive}
	if g.EnvActive {
		return false, "kill switch (KILL_SWITCH environment variable)", in
	}
	switches, err := g.Store.KillSwitches(ctx)
	in.SwitchesRead = true
	if err != nil {
		in.ReadErr = err
		// Fail closed: not knowing the switch state must not allow trading.
		return false, fmt.Sprintf("kill switch state unknown: %v", err), in
	}
	in.Switches = switches
	for _, k := range switches {
		if k.covers(brokerName) {
			reason := k.Reason
			if reason == "" {
				reason = "no reason given"
			}
			return false, fmt.Sprintf("kill switch %s (%s)", k.Scope, reason), in
		}
	}
	return true, "", in
}
