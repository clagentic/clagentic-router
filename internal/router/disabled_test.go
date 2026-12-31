// A backend disabled by a person stays out until a person enables it.
package router

import (
	"context"
	"testing"
	"time"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/state"
)

func TestDisabled_StaysOut(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	disable := func(r *Router) { r.ForceDisable("b") }
	// A request that is in flight while the backend is disabled.
	inFlight := func(r *Router) { r.Route(context.Background(), restoreReq(), []string{"b"}) }

	cases := []struct {
		name   string
		during error // what the in-flight request ends with
		act    func(*Router)
	}{
		{name: "quota reset passes", act: func(r *Router) {
			r.ApplyRateLimitEvent("b", "five_hour", "exhausted", past)
			disable(r)
		}},
		{name: "rate limit reset passes", act: func(r *Router) {
			r.recordFailure("b", state.ErrTypeRateLimit, "429", past, 1)
			disable(r)
		}},
		{name: "probe interval passes", act: disable},
		{name: "usage poll reports headroom", act: func(r *Router) {
			r.ApplyRateLimitEvent("b", "five_hour", "exhausted", time.Time{})
			disable(r)
			p := &backend.UsagePoller{BackendID: "b", Interval: time.Hour}
			r.RegisterUsagePollers([]*backend.UsagePoller{p})
			p.OnUpdate(backend.UsageSample{RemainingUSD: 9, TotalUSD: 10})
		}},
		{name: "request in flight succeeds", act: inFlight},
		{name: "request in flight fails", act: inFlight,
			during: &backend.InvokeError{Type: backend.ErrTypeNetwork, Raw: "reset"}},
		{name: "exhaustion reported later", act: func(r *Router) {
			disable(r)
			r.ApplyRateLimitEvent("b", "five_hour", "exhausted", past)
		}},
	}

	for _, tc := range cases {
		calls := 0
		var r *Router
		adapter := &mockAdapter{id: "b", invoke: func(context.Context, *backend.Request) (*backend.Response, error) {
			calls++
			r.ForceDisable("b")
			if tc.during != nil {
				return nil, tc.during
			}
			return &backend.Response{Content: "ok"}, nil
		}}
		alerts := 0
		r, _ = startRouter(t, nil, config.BackendConfig{}, 300, map[string]backend.Adapter{"b": adapter})
		r.alertHook = func(n Notification) {
			// The exhaustion some rows start from is reported before the disable.
			if n.Snapshot.Disabled {
				alerts++
			}
		}
		// One failure is enough for a status change.
		r.cfg.Routing.DegradedFailureThreshold = 1

		tc.act(r)
		sent := calls
		r.passiveProbe()
		r.activeProbe()
		r.offlineRecoveryProbe()

		snap, _ := r.StateSnapshot("b")
		if !snap.Disabled || snap.Status != state.StatusOffline || r.Availability(snap).Reason != ReasonDisabled {
			t.Errorf("%s: disabled=%v status=%q reason=%q", tc.name, snap.Disabled, snap.Status, r.Availability(snap).Reason)
		}
		if calls != sent || alerts != 0 {
			t.Errorf("%s: probe calls = %d, state alerts = %d, want none", tc.name, calls-sent, alerts)
		}
	}
}

// A restart keeps the mark, also for a backend without a success or a failure;
// enable and reset take it away, over a restart too.
func TestDisabled_RestartEnableReset(t *testing.T) {
	for name, back := range map[string]func(*Router, string) error{
		"enable": (*Router).ForceEnable,
		"reset":  (*Router).ForceReset,
	} {
		st, _ := openRestoreStore(t)
		calls := 0
		adapters := map[string]backend.Adapter{"b": countingAdapter(&calls, &backend.Response{Content: "ok"}, nil)}
		restart := func() (*Router, state.Snapshot) {
			r, _ := startRouter(t, st, config.BackendConfig{}, 300, adapters)
			snap, _ := r.StateSnapshot("b")
			return r, snap
		}

		first, _ := restart()
		if err := first.ForceDisable("b"); err != nil {
			t.Fatal(err)
		}
		second, snap := restart()
		if !snap.Disabled || snap.Status != state.StatusOffline {
			t.Errorf("%s: after a restart: %+v, want disabled", name, snap)
		}
		if err := back(second, "b"); err != nil {
			t.Fatal(err)
		}
		now, _ := second.StateSnapshot("b")
		_, later := restart()
		for _, got := range []state.Snapshot{now, later} {
			if got.Disabled || got.Status != state.StatusUnknown {
				t.Errorf("%s: disabled=%v status=%q, want unknown and not disabled", name, got.Disabled, got.Status)
			}
		}
	}
}
