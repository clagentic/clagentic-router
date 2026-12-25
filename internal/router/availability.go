// internal/router/availability.go — the one answer to "may routing use this
// backend now, and if not, why". Both strategies and every report take it from
// here, so none of them can disagree.
package router

import (
	"time"

	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/state"
)

// strategyOrdered takes backends in chain order instead of scoring them.
const strategyOrdered = "ordered"

// Reason says why routing does not use a backend.
type Reason string

const (
	ReasonDisabled       Reason = "disabled"
	ReasonQuotaExhausted Reason = "quota_exhausted"
	ReasonOffline        Reason = "offline"
	ReasonLoading        Reason = "loading"
	ReasonRateWindowFull Reason = "rate_window_full"
	ReasonNoIdleSlot     Reason = "no_idle_slot"
)

// Availability is whether routing may use a backend, and if not, why.
type Availability struct {
	Reason        Reason          // empty when the backend is usable
	LastErrorType state.ErrorType // only for ReasonOffline
	Until         time.Time       // zero when the end is unknown or already past
}

// Usable reports whether routing may use the backend.
func (a Availability) Usable() bool { return a.Reason == "" }

// availability judges one backend under a routing strategy. It is pure. When
// several reasons hold, the first case wins.
func availability(snap state.Snapshot, cfg *config.BackendConfig, strategy string, now time.Time) Availability {
	var a Availability
	var end time.Time
	switch {
	case snap.Disabled:
		a.Reason = ReasonDisabled
	case snap.QuotaExhausted:
		a.Reason, end = ReasonQuotaExhausted, snap.QuotaResetAt
	case snap.Status == state.StatusOffline:
		a.Reason, a.LastErrorType, end = ReasonOffline, snap.LastErrorType, snap.RateLimitResetAt
	case snap.LocalLoading:
		a.Reason = ReasonLoading
	// The last 5% of the message window is kept back.
	case cfg != nil && cfg.RateWindowMaxMessages > 0 &&
		float64(snap.RateWindowMessages)/float64(cfg.RateWindowMaxMessages) >= 0.95:
		a.Reason = ReasonRateWindowFull
		if cfg.RateWindowSeconds > 0 && !snap.RateWindowStart.IsZero() {
			end = snap.RateWindowStart.Add(time.Duration(cfg.RateWindowSeconds) * time.Second)
		}
	// Last: alone it does not degrade /health, so it must not hide a reason that
	// does. The ordered strategy queues on a busy server rather than pass it by.
	case strategy != strategyOrdered && snap.LocalSlotsTotal > 0 && snap.LocalSlotsIdle == 0:
		a.Reason = ReasonNoIdleSlot
	}
	if end.After(now) {
		a.Until = end
	}
	return a
}
