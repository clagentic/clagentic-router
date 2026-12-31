package router

import (
	"testing"
	"time"

	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/state"
)

// Which reason wins, when it ends, and that the scored strategy gives 0 exactly
// when the backend is refused.
func TestAvailability_ReasonAndUntil(t *testing.T) {
	now := time.Now()
	ahead, past := now.Add(time.Hour), now.Add(-time.Minute)
	window := config.BackendConfig{RateWindowMaxMessages: 1, RateWindowSeconds: 3600}
	busy := state.Snapshot{LocalSlotsTotal: 2, RateWindowMessages: 1}

	cases := []struct {
		name     string
		snap     state.Snapshot
		cfg      config.BackendConfig
		strategy string
		want     Availability
	}{
		{name: "usable", snap: state.Snapshot{Status: state.StatusDegraded}},
		{name: "disabled before every other reason",
			snap: state.Snapshot{Status: state.StatusOffline, Disabled: true, LastErrorType: state.ErrTypeAuth,
				QuotaExhausted: true, QuotaResetAt: ahead, RateLimitResetAt: ahead},
			want: Availability{Reason: ReasonDisabled}},
		{name: "quota reset ahead", snap: state.Snapshot{Status: state.StatusOffline, QuotaExhausted: true, QuotaResetAt: ahead},
			want: Availability{Reason: ReasonQuotaExhausted, Until: ahead}},
		{name: "quota reset past", snap: state.Snapshot{QuotaExhausted: true, QuotaResetAt: past},
			want: Availability{Reason: ReasonQuotaExhausted}},
		{name: "quota reset unknown", snap: state.Snapshot{QuotaExhausted: true},
			want: Availability{Reason: ReasonQuotaExhausted}},
		{name: "offline, rate limit reset ahead",
			snap: state.Snapshot{Status: state.StatusOffline, LastErrorType: state.ErrTypeAuth, RateLimitResetAt: ahead},
			want: Availability{Reason: ReasonOffline, LastErrorType: state.ErrTypeAuth, Until: ahead}},
		{name: "offline, rate limit reset past", snap: state.Snapshot{Status: state.StatusOffline, RateLimitResetAt: past},
			want: Availability{Reason: ReasonOffline}},
		{name: "usable with a rate limit reset ahead", snap: state.Snapshot{RateLimitResetAt: ahead}},
		{name: "loading before the window", snap: state.Snapshot{LocalLoading: true, RateWindowMessages: 1}, cfg: window,
			want: Availability{Reason: ReasonLoading}},
		{name: "loading, ordered", snap: state.Snapshot{LocalLoading: true}, strategy: strategyOrdered,
			want: Availability{Reason: ReasonLoading}},
		{name: "offline before loading", snap: state.Snapshot{Status: state.StatusOffline, LocalLoading: true},
			want: Availability{Reason: ReasonOffline}},
		{name: "window end ahead", snap: state.Snapshot{RateWindowMessages: 1, RateWindowStart: now}, cfg: window,
			want: Availability{Reason: ReasonRateWindowFull, Until: ahead}},
		{name: "window end past", snap: state.Snapshot{RateWindowMessages: 1, RateWindowStart: now.Add(-2 * time.Hour)}, cfg: window,
			want: Availability{Reason: ReasonRateWindowFull}},
		{name: "busy and window full, scored", snap: busy, cfg: window, want: Availability{Reason: ReasonRateWindowFull}},
		{name: "busy and window full, ordered", snap: busy, cfg: window, strategy: strategyOrdered,
			want: Availability{Reason: ReasonRateWindowFull}},
		{name: "busy, ordered", snap: state.Snapshot{LocalSlotsTotal: 2}, strategy: strategyOrdered},
	}

	for _, tc := range cases {
		got := availability(tc.snap, &tc.cfg, tc.strategy, now)
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
		if tc.strategy != strategyOrdered {
			score := Score(tc.snap, &tc.cfg, &config.RoutingConfig{}, 0)
			if (score > 0) != got.Usable() {
				t.Errorf("%s: score = %v, usable = %v", tc.name, score, got.Usable())
			}
		}
	}
}
