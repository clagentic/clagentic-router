// A healthy backend is never refused on a guess about its quota or on a reading
// that is out of date. The estimate only ranks backends.
package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/state"
)

// scoredRouter is a one-backend router with the scored strategy, the only one
// that reads the estimate.
func scoredRouter(reply func() *backend.Response) *Router {
	r := newMultiRouter(map[string]func(context.Context, *backend.Request) (*backend.Response, error){
		"b": func(context.Context, *backend.Request) (*backend.Response, error) { return reply(), nil },
	}, nil)
	r.cfg.Routing.Strategy = "scored"
	return r
}

func sizedReq(chars int) *backend.Request {
	return &backend.Request{Messages: []backend.Message{{Role: "user", Content: strings.Repeat("x", chars)}}}
}

func TestRoute_LowEstimateOnHealthyBackendStillRoutes(t *testing.T) {
	utilization := 0.9999
	cases := []struct {
		name  string
		reply backend.Response
	}{
		{name: "claude_cli event near 1", reply: backend.Response{Content: "ok", RateLimitEvent: &backend.RateLimitEvent{
			Status:      "allowed_warning",
			Utilization: &utilization,
			ResetsAt:    time.Now().Add(time.Hour),
		}}},
		{name: "openai_api at 97 percent of its minute", reply: backend.Response{Content: "ok", RateLimitInfo: backend.RateLimitInfo{
			TokensRemaining: 3_000,
			TokensLimit:     100_000,
			TokensResetAt:   time.Now().Add(time.Minute),
		}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := scoredRouter(func() *backend.Response { resp := tc.reply; return &resp })
			if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err != nil {
				t.Fatalf("first request: %v", err)
			}

			// Larger than the units the reply left, so a size check refuses it.
			_, _, err := r.Route(context.Background(), sizedReq(200_000), []string{"b"})
			snap := r.states["b"].Snapshot()
			if err != nil {
				t.Fatalf("status = %s, exhausted = %v, estimate = %d, yet: %v",
					snap.Status, snap.QuotaExhausted, snap.QuotaTokensRemaining, err)
			}
			if snap.Status != state.StatusHealthy {
				t.Errorf("status = %s, want healthy", snap.Status)
			}
		})
	}
}

func TestApplyRateLimitEvent_WithoutUtilization(t *testing.T) {
	cases := []struct {
		status        string
		wantRemaining int64
	}{
		{status: "allowed", wantRemaining: -1},
		{status: "allowed_warning", wantRemaining: 100},
		{status: "rejected", wantRemaining: 100},
	}
	for _, tc := range cases {
		for _, overage := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, overage %v", tc.status, overage), func(t *testing.T) {
				r := scoredRouter(nil)
				bs := r.states["b"]
				bs.RecordSuccess(1, 1, 0, 1, 3, 6)
				resetAt := time.Now().Add(time.Hour)
				bs.SetQuotaFromUsage(100, 1000, resetAt)

				r.applyRateLimitEvent(context.Background(), "b", &backend.RateLimitEvent{
					Status: tc.status, IsUsingOverage: overage, ResetsAt: resetAt.Add(time.Hour),
				}, time.Time{})

				snap := bs.Snapshot()
				if snap.QuotaTokensRemaining != tc.wantRemaining || snap.Status != state.StatusHealthy || snap.QuotaExhausted {
					t.Errorf("remaining = %d, status = %s, exhausted = %v",
						snap.QuotaTokensRemaining, snap.Status, snap.QuotaExhausted)
				}
				if tc.status != "allowed" && !snap.QuotaResetAt.Equal(resetAt) {
					t.Errorf("reset moved to %v", snap.QuotaResetAt)
				}
			})
		}
	}
}

// quota_low fires with the reading that crosses the threshold, once, and never
// from an estimate that is out of date.
func TestQuotaLowAlert_OncePerCrossing(t *testing.T) {
	low, high := 0.95, 0.5
	event := func(status string, u *float64, resetAt time.Time) *backend.RateLimitEvent {
		return &backend.RateLimitEvent{Status: status, Utilization: u, ResetsAt: resetAt}
	}
	ahead := time.Now().Add(time.Hour)
	steps := []struct {
		name  string
		event *backend.RateLimitEvent
		want  int
	}{
		{name: "out of date on arrival", event: event("allowed_warning", &low, time.Unix(0, 0)), want: 0},
		{name: "crossing", event: event("allowed_warning", &low, ahead), want: 1},
		{name: "still low", event: event("allowed_warning", &low, ahead), want: 1},
		{name: "warning without utilization", event: event("allowed_warning", nil, ahead), want: 1},
		{name: "success without an event", want: 1},
		{name: "below the threshold", event: event("allowed", nil, ahead), want: 1},
		{name: "second crossing", event: event("allowed_warning", &low, ahead), want: 2},
		{name: "recovered", event: event("allowed", &high, ahead), want: 2},
		{name: "third crossing", event: event("allowed_warning", &low, ahead), want: 3},
	}

	var next *backend.RateLimitEvent
	r := scoredRouter(func() *backend.Response { return &backend.Response{Content: "ok", RateLimitEvent: next} })
	r.cfg.Routing.QuotaWarningThreshold = 0.2
	fired := 0
	r.alertHook = func(n Notification) {
		if n.Event == "quota_low" {
			fired++
		}
	}
	for _, step := range steps {
		next = step.event
		if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if fired != step.want {
			t.Fatalf("%s: quota_low fired %d times, want %d", step.name, fired, step.want)
		}
	}
}

func TestUsagePollerEstimate_UnknownAfterThreeMissedPolls(t *testing.T) {
	r := scoredRouter(nil)
	r.cfg.Routing.QuotaWarningThreshold = 0.2
	var alerts []int64
	r.alertHook = func(n Notification) { alerts = append(alerts, n.Snapshot.QuotaTokensRemaining) }
	p := backend.NewUsagePoller("b", "k", "", 20*time.Millisecond, nil)
	r.RegisterUsagePollers([]*backend.UsagePoller{p})

	p.OnUpdate(backend.UsageSample{RemainingUSD: 1, TotalUSD: 100, ResetAt: time.Now().Add(time.Hour)})
	if len(alerts) != 1 || alerts[0] != 1_000_000 {
		t.Fatalf("quota_low estimates = %v, want one of 1000000", alerts)
	}
	time.Sleep(100 * time.Millisecond)
	if got := r.states["b"].Snapshot().QuotaTokensRemaining; got != -1 {
		t.Errorf("after the missed polls: remaining = %d, want -1", got)
	}
}

func TestRoute_SlotReadingExpires(t *testing.T) {
	r := scoredRouter(func() *backend.Response { return &backend.Response{Content: "ok"} })
	p := backend.NewLlamaCppPoller("b", "http://unused.invalid", 100*time.Millisecond, nil)
	r.RegisterLlamaCppPoller(p)
	p.OnUpdate(backend.LlamaCppCapacity{SlotsIdle: 0, TotalSlots: 2, Healthy: true})

	if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err == nil {
		t.Fatal("a current reading with no idle slot must refuse the backend")
	}
	time.Sleep(350 * time.Millisecond)
	if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err != nil {
		t.Fatalf("after three missed polls: %v", err)
	}
}

// A llama.cpp server that answers 503 gets no request, under either strategy,
// until a poll answers 200 or the reading is too old. A cold Ollama model is not
// loading and is still used.
func TestRoute_LoadingServer(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, `{"slots_idle":1,"slots_processing":0}`)
	}))
	defer srv.Close()

	for _, strategy := range []string{"scored", strategyOrdered} {
		for _, then := range []string{"poll answers 200", "every later poll fails"} {
			t.Run(strategy+", "+then, func(t *testing.T) {
				r := scoredRouter(func() *backend.Response { return &backend.Response{Content: "ok"} })
				r.cfg.Routing.Strategy = strategy
				p := backend.NewLlamaCppPoller("b", srv.URL, 100*time.Millisecond, nil)
				r.RegisterLlamaCppPoller(p)
				poll := func(code int) {
					status.Store(int32(code))
					reading, err := p.Poll(context.Background())
					if err != nil {
						t.Fatalf("poll: %v", err)
					}
					p.OnUpdate(reading)
				}

				poll(http.StatusServiceUnavailable)
				if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err == nil {
					t.Fatal("a loading server got a request")
				}
				if got := r.Availability(r.states["b"].Snapshot()).Reason; got != ReasonLoading {
					t.Errorf("reason = %q, want loading", got)
				}
				if then == "poll answers 200" {
					poll(http.StatusOK)
				} else {
					time.Sleep(350 * time.Millisecond)
				}
				if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err != nil {
					t.Fatalf("after %s: %v", then, err)
				}
			})
		}
	}

	t.Run("cold Ollama model", func(t *testing.T) {
		r := scoredRouter(func() *backend.Response { return &backend.Response{Content: "ok"} })
		p := backend.NewOllamaPoller("b", "http://unused.invalid", "m", 0, time.Hour, nil)
		r.RegisterOllamaPoller(p)
		p.OnUpdate(backend.OllamaCapacity{})
		if _, _, err := r.Route(context.Background(), testReq(), []string{"b"}); err != nil {
			t.Fatal(err)
		}
	})
}

// One refusal of a request for its size must not keep small ones away.
func TestRoute_SmallRequestAfterSizeRefusal(t *testing.T) {
	r := newMultiRouter(map[string]func(context.Context, *backend.Request) (*backend.Response, error){
		"first": func(_ context.Context, req *backend.Request) (*backend.Response, error) {
			if len(req.Messages[0].Content) > 1000 {
				return nil, &backend.InvokeError{Type: backend.ErrTypeUnknown, Raw: "prompt is too long"}
			}
			return &backend.Response{Content: "ok"}, nil
		},
		"second": okFn,
	}, nil)
	r.cfg.Routing.Strategy = "scored"
	r.cfg.Backends["first"].CostWeight = 2

	for _, step := range []struct {
		chars int
		want  string
	}{{chars: 2000, want: "second"}, {chars: 10, want: "first"}} {
		_, meta, err := r.Route(context.Background(), sizedReq(step.chars), []string{"first", "second"})
		if err != nil || meta.BackendID != step.want {
			t.Fatalf("%d chars: meta = %+v, err = %v, want %s", step.chars, meta, err, step.want)
		}
	}
}
