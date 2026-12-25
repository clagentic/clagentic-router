// A healthy backend is never refused on a guess about its quota or on a reading
// that is out of date. The estimate only ranks backends.
package router

import (
	"context"
	"strings"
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
