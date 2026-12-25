// internal/router/ratelimit_synthesis_test.go — unit tests for
// synthesizeRateLimitEventFromHeaders and effectiveRateLimitEvent (lr-c98c
// Slice E: wiring openai_api/anthropic_api rate-limit headers into the same
// quota_snapshots table claude_cli's rate_limit_event populates).
package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/state"
	"github.com/clagentic/clagentic-router/internal/store"
)

// headerRoute is one header-reporting API backend behind a test server,
// routed through Router.Route with a real adapter and a real store. Both
// background probes are off, so only the passive recovery check can bring the
// backend back.
type headerRoute struct {
	provider config.AdapterType
	r        *Router
	st       *store.Store
	headers  map[string]string
	hold     *heldReplies // non-nil: requests arriving now are held back
}

// heldReplies keeps requests in flight until release is closed, then answers
// them with status and no rate-limit headers.
type heldReplies struct {
	status           int
	arrived, release chan struct{}
}

const headerBackendID = "header-b"

var headerProviders = []config.AdapterType{config.AdapterOpenAIAPI, config.AdapterAnthropicAPI}

func newHeaderRoute(t *testing.T, provider config.AdapterType) *headerRoute {
	t.Helper()
	h := &headerRoute{provider: provider}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if held := h.hold; held != nil {
			held.arrived <- struct{}{}
			<-held.release
			if held.status != http.StatusOK {
				w.WriteHeader(held.status)
				return
			}
		} else {
			for k, v := range h.headers {
				w.Header().Set(k, v)
			}
		}
		body := `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`
		if provider == config.AdapterAnthropicAPI {
			body = `{"content":[{"type":"text","text":"ok"}]}`
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	h.st = st

	var adapter backend.Adapter = backend.NewOpenAIAPIAdapter(headerBackendID, "m", "test-key", srv.URL, 10*time.Second)
	if provider == config.AdapterAnthropicAPI {
		adapter = backend.NewAnthropicAPIAdapter(headerBackendID, "m", "test-key", srv.URL, 10*time.Second, "", "")
	}
	cfg := &config.Config{
		Backends: map[string]*config.BackendConfig{headerBackendID: {Adapter: provider, Model: "m"}},
	}
	cfg.Routing.DegradedFailureThreshold = 3
	cfg.Routing.OfflineFailureThreshold = 6
	cfg.Routing.OfflineRecoveryProbeIntervalSeconds = offlineRecoveryInterval(0)

	h.r = &Router{
		cfg:      cfg,
		states:   map[string]*state.BackendState{headerBackendID: state.New(headerBackendID)},
		adapters: map[string]backend.Adapter{headerBackendID: adapter},
		store:    st,
		stopCh:   make(chan struct{}),
	}
	return h
}

// route sends one request answered with the given rate-limit windows. Keys are
// "<window>.<field>" (e.g. "tokens.remaining"); reset values "future" and
// "past" are rendered in the provider's own format, anything else verbatim.
func (h *headerRoute) route(t *testing.T, windows map[string]string) {
	t.Helper()
	h.headers = map[string]string{}
	for key, v := range windows {
		window, field, _ := strings.Cut(key, ".")
		if offset, ok := map[string]time.Duration{"future": 10 * time.Minute, "past": -10 * time.Second}[v]; ok {
			v = offset.String()
			if h.provider == config.AdapterAnthropicAPI {
				v = time.Now().Add(offset).UTC().Format(time.RFC3339)
			}
		}
		name := "x-ratelimit-" + field + "-" + window
		if h.provider == config.AdapterAnthropicAPI {
			name = "anthropic-ratelimit-" + window + "-" + field
		}
		h.headers[name] = v
	}
	_, _, err := h.r.Route(context.Background(), &backend.Request{
		Messages: []backend.Message{{Role: "user", Content: "hi"}},
	}, []string{headerBackendID})
	if err != nil {
		t.Fatalf("Route failed: %v", err)
	}
}

// sendHeld puts n requests in flight and returns once all have reached the
// server. The returned func answers them and waits for Route to finish.
func (h *headerRoute) sendHeld(n, status int) (answer func()) {
	held := &heldReplies{status: status, arrived: make(chan struct{}), release: make(chan struct{})}
	h.hold = held
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A failure status is the point of some rows; state is asserted instead.
			_, _, _ = h.r.Route(context.Background(), &backend.Request{
				Messages: []backend.Message{{Role: "user", Content: "hi"}},
			}, []string{headerBackendID})
		}()
		<-held.arrived
	}
	h.hold = nil
	return func() {
		close(held.release)
		wg.Wait()
	}
}

// elapse moves the backend's stored quota reset d into the past, standing in
// for d of wall clock.
func elapse(bs *state.BackendState, d time.Duration) {
	snap := bs.Snapshot()
	snap.QuotaResetAt = snap.QuotaResetAt.Add(-d)
	bs.RestoreFromSnapshot(snap)
}

func TestRoute_ExhaustedWindowComesBack(t *testing.T) {
	const slack = 5 * time.Second

	cases := []struct {
		name       string
		windows    map[string]string
		staleReset bool          // an older, far-off reset is already in state
		wantType   string        // recorded window
		wantReset  bool          // quota_snapshots carries the provider's reset
		backAfter  time.Duration // 0 = at the next recovery check
		rounds     int
		// Requests in flight when the exhaustion arrives, answered after it.
		inFlight, lateStatus int
	}{
		{name: "with reset", wantType: "tokens", wantReset: true, backAfter: 10 * time.Minute,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000", "tokens.reset": "future"}},
		{name: "without reset, twice", wantType: "tokens", backAfter: exhaustedResetFallback, rounds: 2,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000"}},
		{name: "malformed reset", wantType: "tokens", backAfter: exhaustedResetFallback,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000", "tokens.reset": "soon"}},
		{name: "past reset", wantType: "tokens", wantReset: true,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000", "tokens.reset": "past"}},
		{name: "without reset over an older one", staleReset: true, wantType: "tokens", backAfter: exhaustedResetFallback,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000"}},
		{name: "past reset over an older one", staleReset: true, wantType: "tokens", wantReset: true,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000", "tokens.reset": "past"}},
		{name: "requests exhausted, tokens not", wantType: "requests", backAfter: exhaustedResetFallback,
			windows: map[string]string{"tokens.remaining": "900", "tokens.limit": "1000", "requests.remaining": "0", "requests.limit": "10"}},
		{name: "what is left rounds down to nothing, without reset", wantType: "tokens", backAfter: exhaustedResetFallback,
			windows: map[string]string{"tokens.remaining": "1", "tokens.limit": "10000000"}},
		{name: "a success without headers lands after it", wantType: "tokens", backAfter: exhaustedResetFallback,
			inFlight: 1, lateStatus: http.StatusOK,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000"}},
		{name: "soft failures land after it", wantType: "tokens", backAfter: exhaustedResetFallback,
			inFlight: 3, lateStatus: http.StatusInternalServerError,
			windows: map[string]string{"tokens.remaining": "0", "tokens.limit": "1000"}},
	}

	for _, provider := range headerProviders {
		for _, tc := range cases {
			t.Run(string(provider)+"/"+tc.name, func(t *testing.T) {
				h := newHeaderRoute(t, provider)
				bs := h.r.states[headerBackendID]
				if tc.staleReset {
					bs.SetQuotaFromUsage(500, 1000, time.Now().Add(24*time.Hour))
				}

				for round := range max(1, tc.rounds) {
					answer := func() {}
					if tc.inFlight > 0 {
						answer = h.sendHeld(tc.inFlight, tc.lateStatus)
					}
					h.route(t, tc.windows)
					answer()

					row, ok := h.st.LatestQuotaSnapshot(context.Background(), headerBackendID)
					if !ok {
						t.Fatalf("round %d: no quota_snapshots row", round)
					}
					if row.RateLimitType != tc.wantType || row.Utilization == nil || !state.UtilizationExhaustsQuota(*row.Utilization) {
						t.Fatalf("round %d: row = %s %v", round, row.RateLimitType, row.Utilization)
					}
					if (row.ResetsAt != nil) != tc.wantReset {
						t.Fatalf("round %d: row reset = %v, want present=%v", round, row.ResetsAt, tc.wantReset)
					}
					snap := bs.Snapshot()
					if !snap.QuotaExhausted || snap.Status != state.StatusOffline {
						t.Fatalf("round %d: exhausted = %v, status = %s", round, snap.QuotaExhausted, snap.Status)
					}
					if tc.wantReset && (*row.Utilization != 1.0 || *row.ResetsAt != snap.QuotaResetAt.Unix()) {
						t.Fatalf("round %d: utilization = %v, row reset = %d, state reset = %v",
							round, *row.Utilization, *row.ResetsAt, snap.QuotaResetAt)
					}

					if tc.backAfter > 0 {
						elapse(bs, tc.backAfter-slack)
						h.r.passiveProbe()
						if got := bs.Snapshot().Status; got != state.StatusOffline {
							t.Fatalf("round %d: status before the reset = %s", round, got)
						}
						if bid, _ := h.r.selectBest([]string{headerBackendID}, &backend.Request{}); bid != "" {
							t.Fatalf("round %d: selectable before the reset", round)
						}
						elapse(bs, slack)
					}
					h.r.passiveProbe()
					if got := bs.Snapshot(); got.QuotaExhausted || got.Status != state.StatusRecovering {
						t.Fatalf("round %d: after the reset: exhausted = %v, status = %s", round, got.QuotaExhausted, got.Status)
					}
					if bid, _ := h.r.selectBest([]string{headerBackendID}, &backend.Request{}); bid != headerBackendID {
						t.Fatalf("round %d: recovered backend not selectable", round)
					}
				}
			})
		}
	}
}

func TestRoute_UnusableHeadersRecordNothing(t *testing.T) {
	cases := []struct {
		name    string
		windows map[string]string
	}{
		{"no headers", nil},
		{"remaining absent", map[string]string{"tokens.limit": "1000"}},
		{"remaining empty", map[string]string{"tokens.remaining": "", "tokens.limit": "1000"}},
		{"remaining not an integer", map[string]string{"tokens.remaining": "none", "tokens.limit": "1000"}},
		{"remaining negative", map[string]string{"tokens.remaining": "-1", "tokens.limit": "1000"}},
		{"limit absent", map[string]string{"tokens.remaining": "0"}},
		{"limit malformed", map[string]string{"tokens.remaining": "0", "tokens.limit": "many"}},
		{"limit zero", map[string]string{"tokens.remaining": "0", "tokens.limit": "0"}},
		{"limit negative", map[string]string{"requests.remaining": "0", "requests.limit": "-5"}},
	}

	for _, provider := range headerProviders {
		for _, tc := range cases {
			t.Run(string(provider)+"/"+tc.name, func(t *testing.T) {
				h := newHeaderRoute(t, provider)
				h.route(t, tc.windows)

				if row, ok := h.st.LatestQuotaSnapshot(context.Background(), headerBackendID); ok {
					t.Errorf("unexpected quota_snapshots row: %s %v", row.RateLimitType, row.Utilization)
				}
				if h.r.states[headerBackendID].Snapshot().QuotaExhausted {
					t.Error("backend marked quota-exhausted")
				}
			})
		}
	}
}

func TestRoute_ReportedZeroReplacesInMemoryRateLimits(t *testing.T) {
	for _, provider := range headerProviders {
		t.Run(string(provider), func(t *testing.T) {
			h := newHeaderRoute(t, provider)
			bs := h.r.states[headerBackendID]
			// Without limits no window is exhausted-capable, so the backend stays
			// routable and only the in-memory values are under test.
			both := map[string]string{"tokens.remaining": "500", "tokens.reset": "future",
				"requests.remaining": "7", "requests.reset": "future"}
			for _, step := range []struct {
				name                     string
				windows                  map[string]string
				wantTokens, wantRequests int64
				keepsTokens, keepsReqs   bool // that window's reset time must not move
			}{
				{name: "both sent", windows: both, wantTokens: 500, wantRequests: 7},
				{name: "tokens 0 sent alone", windows: map[string]string{"tokens.remaining": "0", "tokens.reset": "future"},
					wantTokens: 0, wantRequests: 7, keepsReqs: true},
				{name: "both sent again", windows: both, wantTokens: 500, wantRequests: 7},
				{name: "requests 0 sent alone", windows: map[string]string{"requests.remaining": "0", "requests.reset": "future"},
					wantTokens: 500, wantRequests: 0, keepsTokens: true},
				{name: "both 0", windows: map[string]string{"tokens.remaining": "0", "requests.remaining": "0"}},
				{name: "both sent once more", windows: both, wantTokens: 500, wantRequests: 7},
				{name: "no headers", wantTokens: 500, wantRequests: 7, keepsTokens: true, keepsReqs: true},
			} {
				before := bs.Snapshot()
				h.route(t, step.windows)
				snap := bs.Snapshot()
				if snap.RateLimitTokensRemaining != step.wantTokens || snap.RateLimitRequestsRemaining != step.wantRequests {
					t.Fatalf("%s: tokens = %d, requests = %d", step.name,
						snap.RateLimitTokensRemaining, snap.RateLimitRequestsRemaining)
				}
				if step.keepsTokens && (before.RateLimitTokensResetAt.IsZero() || !snap.RateLimitTokensResetAt.Equal(before.RateLimitTokensResetAt)) {
					t.Fatalf("%s: tokens reset = %v, was %v", step.name, snap.RateLimitTokensResetAt, before.RateLimitTokensResetAt)
				}
				if step.keepsReqs && (before.RateLimitRequestsResetAt.IsZero() || !snap.RateLimitRequestsResetAt.Equal(before.RateLimitRequestsResetAt)) {
					t.Fatalf("%s: requests reset = %v, was %v", step.name, snap.RateLimitRequestsResetAt, before.RateLimitRequestsResetAt)
				}
			}
		})
	}
}

// TestSynthesizeRateLimitEventFromHeaders_TableDriven mirrors the
// table-driven pattern used by claude_cli's ratelimit_test.go, applied to
// the new header-synthesis path.
func TestSynthesizeRateLimitEventFromHeaders_TableDriven(t *testing.T) {
	resetAt := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name            string
		info            backend.RateLimitInfo
		wantNil         bool
		wantUtilization float64
		wantType        string
	}{
		{
			name:    "both windows absent (zero value, e.g. CLI adapter) -> nil",
			info:    backend.RateLimitInfo{},
			wantNil: true,
		},
		{
			name:    "remaining present but limit absent -> nil (never fabricate a denominator)",
			info:    backend.RateLimitInfo{TokensRemaining: 500},
			wantNil: true,
		},
		{
			name:    "limit present but remaining absent -> nil (never fabricate a numerator)",
			info:    backend.RateLimitInfo{TokensLimit: 1000},
			wantNil: true,
		},
		{
			name: "tokens window fully known -> synthesized event",
			info: backend.RateLimitInfo{
				TokensRemaining: 250,
				TokensLimit:     1000,
				TokensResetAt:   resetAt,
			},
			wantNil:         false,
			wantUtilization: 0.75,
			wantType:        "tokens",
		},
		{
			name: "requests window used when tokens window absent",
			info: backend.RateLimitInfo{
				RequestsRemaining: 10,
				RequestsLimit:     100,
				RequestsResetAt:   resetAt,
			},
			wantNil:         false,
			wantUtilization: 0.90,
			wantType:        "requests",
		},
		{
			name: "tokens window preferred when both windows known",
			info: backend.RateLimitInfo{
				TokensRemaining:   800,
				TokensLimit:       1000,
				RequestsRemaining: 1,
				RequestsLimit:     100,
			},
			wantNil:         false,
			wantUtilization: 0.20,
			wantType:        "tokens",
		},
		{
			name: "remaining greater than limit clamps utilization to 0, not negative",
			info: backend.RateLimitInfo{
				TokensRemaining: 1200,
				TokensLimit:     1000,
			},
			wantNil:         false,
			wantUtilization: 0,
			wantType:        "tokens",
		},
		{
			name:            "tokens exhausted wins over requests headroom",
			info:            backend.RateLimitInfo{TokensRemainingSet: true, TokensLimit: 1000, RequestsRemaining: 5, RequestsLimit: 100},
			wantUtilization: 1,
			wantType:        "tokens",
		},
		{
			name:            "requests exhausted wins over tokens headroom",
			info:            backend.RateLimitInfo{TokensRemaining: 800, TokensLimit: 1000, RequestsRemainingSet: true, RequestsLimit: 100},
			wantUtilization: 1,
			wantType:        "requests",
		},
		{
			name: "both exhausted: later requests reset wins",
			info: backend.RateLimitInfo{
				TokensRemainingSet: true, TokensLimit: 1000, TokensResetAt: time.Now().Add(time.Minute),
				RequestsRemainingSet: true, RequestsLimit: 100, RequestsResetAt: time.Now().Add(time.Hour),
			},
			wantUtilization: 1,
			wantType:        "requests",
		},
		{
			name: "both exhausted: missing requests reset counts as the fallback time",
			info: backend.RateLimitInfo{
				TokensRemainingSet: true, TokensLimit: 1000, TokensResetAt: time.Now().Add(time.Second),
				RequestsRemainingSet: true, RequestsLimit: 100,
			},
			wantUtilization: 1,
			wantType:        "requests",
		},
		{
			name: "both exhausted: a tokens reset past the fallback time wins",
			info: backend.RateLimitInfo{
				TokensRemainingSet: true, TokensLimit: 1000, TokensResetAt: time.Now().Add(time.Hour),
				RequestsRemainingSet: true, RequestsLimit: 100,
			},
			wantUtilization: 1,
			wantType:        "tokens",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := synthesizeRateLimitEventFromHeaders(tc.info)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil event, got nil")
			}
			if got.RateLimitType != tc.wantType {
				t.Errorf("RateLimitType = %q, want %q", got.RateLimitType, tc.wantType)
			}
			if got.Utilization == nil {
				t.Fatal("Utilization is nil, want a populated pointer")
			}
			if diff := *got.Utilization - tc.wantUtilization; diff < -0.0001 || diff > 0.0001 {
				t.Errorf("Utilization = %v, want %v", *got.Utilization, tc.wantUtilization)
			}
			if got.Status != "allowed" {
				t.Errorf("Status = %q, want %q", got.Status, "allowed")
			}
		})
	}
}

// TestEffectiveRateLimitEvent_RealEventWinsOverHeaders verifies claude_cli's
// real rate_limit_event is never displaced by a synthesized header event —
// see effectiveRateLimitEvent's doc for why the real event always wins.
func TestEffectiveRateLimitEvent_RealEventWinsOverHeaders(t *testing.T) {
	u := 0.42
	real := &backend.RateLimitEvent{Status: "allowed_warning", RateLimitType: "five_hour", Utilization: &u}
	resp := &backend.Response{
		RateLimitEvent: real,
		// Header data present too — must be ignored in favor of the real event.
		RateLimitInfo: backend.RateLimitInfo{TokensRemaining: 1, TokensLimit: 1000},
	}

	got := effectiveRateLimitEvent(resp)
	if got != real {
		t.Fatalf("expected the real RateLimitEvent to win, got %+v", got)
	}
}

// TestEffectiveRateLimitEvent_FallsBackToHeaders verifies the header-derived
// synthetic event is used when no real rate_limit_event is present.
func TestEffectiveRateLimitEvent_FallsBackToHeaders(t *testing.T) {
	resp := &backend.Response{
		RateLimitInfo: backend.RateLimitInfo{TokensRemaining: 100, TokensLimit: 200},
	}
	got := effectiveRateLimitEvent(resp)
	if got == nil {
		t.Fatal("expected a synthesized event, got nil")
	}
	if got.RateLimitType != "tokens" {
		t.Errorf("RateLimitType = %q, want tokens", got.RateLimitType)
	}
}

// TestEffectiveRateLimitEvent_NoSignalAtAll verifies the common no-signal
// case (gemini_cli, codex_cli, ollama_http, bedrock_api's non-header path)
// returns nil cleanly rather than fabricating a zero-utilization row.
func TestEffectiveRateLimitEvent_NoSignalAtAll(t *testing.T) {
	resp := &backend.Response{}
	if got := effectiveRateLimitEvent(resp); got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

// TestApplyRateLimitEvent_HeaderSynthesisPersistsToQuotaSnapshots is an
// integration-style test (mirrors tools_present_test.go's store-backed
// pattern) verifying a header-only response (as openai_api/anthropic_api
// would produce) ends up as a row in quota_snapshots with a non-null
// utilization — the actual acceptance criterion from lr-c98c's work item 3.
func TestApplyRateLimitEvent_HeaderSynthesisPersistsToQuotaSnapshots(t *testing.T) {
	const backendID = "openai-b"
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	adapter := &mockAdapter{id: backendID, invoke: func(ctx context.Context, req *backend.Request) (*backend.Response, error) {
		return &backend.Response{
			Content:       "ok",
			RateLimitInfo: backend.RateLimitInfo{TokensRemaining: 300, TokensLimit: 1000},
		}, nil
	}}
	cfg := &config.Config{
		Backends: map[string]*config.BackendConfig{
			backendID: {Adapter: config.AdapterOpenAIAPI, Model: "gpt-test"},
		},
	}
	cfg.Routing.DegradedFailureThreshold = 3
	cfg.Routing.OfflineFailureThreshold = 6

	r := &Router{
		cfg:      cfg,
		states:   map[string]*state.BackendState{backendID: state.New(backendID)},
		adapters: map[string]backend.Adapter{backendID: adapter},
		store:    st,
		stopCh:   make(chan struct{}),
	}

	_, _, err = r.Route(context.Background(), &backend.Request{
		Messages: []backend.Message{{Role: "user", Content: "hi"}},
	}, []string{backendID})
	if err != nil {
		t.Fatalf("Route failed: %v", err)
	}

	got, ok := st.LatestQuotaSnapshot(context.Background(), backendID)
	if !ok {
		t.Fatal("expected a quota_snapshots row, found none")
	}
	if got.RateLimitType != "tokens" {
		t.Errorf("rate_limit_type = %q, want tokens", got.RateLimitType)
	}
	if got.Utilization == nil {
		t.Fatal("utilization is nil, want a populated pointer (never a fabricated zero)")
	}
	wantUtil := 1.0 - (300.0 / 1000.0)
	if diff := *got.Utilization - wantUtil; diff < -0.0001 || diff > 0.0001 {
		t.Errorf("utilization = %v, want %v", *got.Utilization, wantUtil)
	}
}
