// Router.Route, /health, /doctor, /quota and /v1/capacity give one answer about
// whether a backend is used, under both strategies.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/router"
)

// availStub is an adapter whose next replies are set by the test.
type availStub struct {
	err   error
	calls int
}

func (s *availStub) ID() string { return "stub" }
func (s *availStub) Invoke(context.Context, *backend.Request) (*backend.Response, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &backend.Response{Content: "ok"}, nil
}
func (s *availStub) Capabilities() backend.Capabilities { return backend.Capabilities{} }

// availFleet is backend "b", which each row puts into one state, and an
// untouched backend "c". Chain "only" holds b alone.
func availFleet(strategy string, bcfg config.BackendConfig) (*router.Router, http.Handler, *availStub) {
	bcfg.Adapter = config.AdapterClaudeCLI
	cfg := &config.Config{
		Backends: map[string]*config.BackendConfig{"b": &bcfg, "c": {Adapter: config.AdapterClaudeCLI}},
		Tiers:    map[string][]string{"pair": {"b", "c"}},
		Chains:   map[string][]string{"only": {"b"}},
		Routing: config.RoutingConfig{
			Strategy:                 strategy,
			DegradedFailureThreshold: 3,
			OfflineFailureThreshold:  6,
		},
	}
	b := &availStub{}
	r := router.New(cfg, map[string]backend.Adapter{"b": b, "c": &availStub{}}, nil, nil)
	srv := New(":0", "secret", "secret", false, r, nil, "", "", "", "", false, "", "test-rev")
	return r, srv.httpServer.Handler, b
}

func getJSON(t *testing.T, h http.Handler, path string, into interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", path, rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
		t.Fatalf("GET %s: %v; body=%s", path, err, rec.Body.String())
	}
	t.Logf("GET %s: %s", path, rec.Body.String())
}

type availAnswer struct {
	BackendID     string `json:"backend_id"`
	Routable      *bool  `json:"routable"`
	Reason        string `json:"reason"`
	LastErrorType string `json:"last_error_type"`
	Until         string `json:"until"`
	ProbeStatus   string `json:"probe_status"`
}

func llamaReading(c backend.LlamaCppCapacity) func(*router.Router, *availStub) {
	return func(r *router.Router, _ *availStub) {
		p := backend.NewLlamaCppPoller("b", "http://unused.invalid", time.Hour, nil)
		r.RegisterLlamaCppPoller(p)
		p.OnUpdate(c)
	}
}

func TestAvailability_EveryReaderAgrees(t *testing.T) {
	cases := []struct {
		name       string
		cfg        config.BackendConfig
		put        func(*router.Router, *availStub)
		probeFails bool
		reason     string // under scored
		ordered    string // under ordered
		errType    string
		until      bool
	}{
		{name: "usable"},
		{name: "usable, probe fails", probeFails: true},
		{name: "offline after an auth failure", reason: "offline", ordered: "offline", errType: "auth",
			put: func(r *router.Router, b *availStub) {
				b.err = &backend.InvokeError{Type: backend.ErrTypeAuth, Raw: "no"}
				r.Route(context.Background(), availReq(), []string{"b"})
				b.err = nil
			}},
		{name: "disabled", reason: "disabled", ordered: "disabled",
			put: func(r *router.Router, _ *availStub) { r.ForceDisable("b") }},
		{name: "disabled after a failure", reason: "disabled", ordered: "disabled",
			put: func(r *router.Router, _ *availStub) {
				r.ApplyRateLimitEvent("b", "five_hour", "exhausted", time.Now().Add(time.Hour))
				r.ForceDisable("b")
			}},
		{name: "quota exhausted", reason: "quota_exhausted", ordered: "quota_exhausted", until: true,
			put: func(r *router.Router, _ *availStub) {
				r.ApplyRateLimitEvent("b", "five_hour", "exhausted", time.Now().Add(time.Hour))
			}},
		{name: "message window full", reason: "rate_window_full", ordered: "rate_window_full", until: true,
			cfg: config.BackendConfig{RateWindowMaxMessages: 1, RateWindowSeconds: 3600},
			put: func(r *router.Router, _ *availStub) {
				r.Route(context.Background(), availReq(), []string{"b"})
			}},
		{name: "no idle slot", reason: "no_idle_slot",
			put: llamaReading(backend.LlamaCppCapacity{Healthy: true, TotalSlots: 2})},
		{name: "loading", reason: "loading", ordered: "loading",
			put: llamaReading(backend.LlamaCppCapacity{})},
	}

	for _, strategy := range []string{"scored", "ordered"} {
		for _, tc := range cases {
			t.Run(strategy+"/"+tc.name, func(t *testing.T) {
				want, errType, until := tc.reason, tc.errType, tc.until
				if strategy == "ordered" {
					want = tc.ordered
				}
				r, h, b := availFleet(strategy, tc.cfg)
				if tc.put != nil {
					tc.put(r, b)
				}
				wantProbe := "ok"
				if tc.probeFails {
					b.err, wantProbe = &backend.InvokeError{Type: backend.ErrTypeUnknown, Raw: "no"}, "error"
				}

				var health struct {
					Status  string          `json:"status"`
					Refused []availAnswer   `json:"refused"`
					Chains  map[string]bool `json:"chains"`
				}
				getJSON(t, h, "/health", &health)
				wantStatus := "ok"
				if want != "" && want != "no_idle_slot" {
					wantStatus = "degraded"
				}
				if health.Status != wantStatus {
					t.Errorf("/health status = %q, want %q", health.Status, wantStatus)
				}
				if health.Refused == nil {
					t.Error("/health refused is missing or null")
				}
				if usable, ok := health.Chains["only"]; !ok || usable != (want == "") {
					t.Errorf("/health chains = %v, want only=%v", health.Chains, want == "")
				}
				var refused availAnswer
				for _, e := range health.Refused {
					refused = e
				}
				if want == "" {
					if len(health.Refused) != 0 {
						t.Errorf("/health refused = %+v, want none", health.Refused)
					}
				} else if len(health.Refused) != 1 || refused.BackendID != "b" || refused.Reason != want ||
					refused.LastErrorType != errType || (refused.Until != "") != until {
					t.Errorf("/health refused = %+v, want b %s %q until=%v", health.Refused, want, errType, until)
				}

				var doctor struct {
					Results []availAnswer `json:"results"`
				}
				getJSON(t, h, "/doctor", &doctor)
				got := doctor.Results[0]
				if got.Routable == nil || *got.Routable != (want == "") || got.Reason != want ||
					(got.Until != "") != until || got.ProbeStatus != wantProbe {
					t.Errorf("/doctor = %+v, want routable=%v reason=%q probe=%s", got, want == "", want, wantProbe)
				}

				var quota map[string]map[string]interface{}
				getJSON(t, h, "/quota", &quota)
				var capacity struct {
					Backends []map[string]interface{} `json:"backends"`
				}
				getJSON(t, h, "/v1/capacity", &capacity)
				var fromCapacity map[string]interface{}
				for _, e := range capacity.Backends {
					if e["backend_id"] == "b" {
						fromCapacity = e
					}
				}
				for path, entry := range map[string]map[string]interface{}{"/quota": quota["b"], "/v1/capacity": fromCapacity} {
					reason, present := entry["reason"]
					if !present || (want == "" && reason != nil) || (want != "" && reason != want) {
						t.Errorf("%s reason = %v (present %v), want %q", path, reason, present, want)
					}
				}

				before := b.calls
				r.Route(context.Background(), availReq(), []string{"b"})
				if used := b.calls > before; used != (want == "") {
					t.Errorf("Route used the backend = %v, want %v", used, want == "")
				}

				// Ordered takes the first backend of a tier that it does not refuse.
				if strategy == "ordered" && !tc.probeFails {
					wantID := "b"
					if want != "" {
						wantID = "c"
					}
					_, meta, err := r.Route(context.Background(), availReq(), []string{"pair"})
					if err != nil || meta.BackendID != wantID {
						t.Errorf("tier [b c]: meta = %+v, err = %v, want %s", meta, err, wantID)
					}
				}
			})
		}
	}
}

// When a chain gives up, one log line names the chain as asked for and the
// refused backends with their reasons, or says that there was none to ask,
// without error text or prompt, and the answer is what it was.
func TestChainGivesUp_LogsReasonsOnly(t *testing.T) {
	r, h, b := availFleet("scored", config.BackendConfig{})
	b.err = &backend.InvokeError{Type: backend.ErrTypeAuth, Raw: "RAW-ERROR-TEXT"}
	r.Route(context.Background(), availReq(), []string{"b"})
	r.ForceDisable("c")

	old := slog.Default()
	defer slog.SetDefault(old)

	const unavailable = `{"error":{"code":"backends_unavailable","message":"no available backends in chain"}}` + "\n"
	for _, tc := range []struct {
		name, model, tools, answer string
		code                       int
		want                       []string
	}{
		{name: "refused backends", model: "pair", code: http.StatusServiceUnavailable, answer: unavailable,
			want: []string{`chain="\"pair\""`, `refused="b=offline c=disabled"`, `note=""`}},
		{name: "no backend", model: "chain:nope,nix", code: http.StatusServiceUnavailable, answer: unavailable,
			want: []string{`chain="\"nope,nix\""`, `note="chain has no backend"`}},
		{name: "no backend carries tools", model: "pair", code: http.StatusUnprocessableEntity,
			tools:  `,"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]`,
			answer: `"code":"no_tool_capable_backend"`,
			want:   []string{`chain="\"pair\""`, `note="no backend of the chain can carry tools"`}},
	} {
		var logs bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"`+tc.model+`","messages":[{"role":"user","content":"PROMPT-TEXT"}]`+tc.tools+`}`))
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.answer) {
			t.Errorf("%s: answer = %d %q", tc.name, rec.Code, rec.Body.String())
		}
		if got := strings.Count(logs.String(), `msg="router: chain gave up"`); got != 1 {
			t.Errorf("%s: want one line, got %d:\n%s", tc.name, got, logs.String())
		}
		for _, want := range tc.want {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("%s: log lacks %s:\n%s", tc.name, want, logs.String())
			}
		}
		for _, secret := range []string{"RAW-ERROR-TEXT", "PROMPT-TEXT"} {
			if strings.Contains(logs.String(), secret) {
				t.Errorf("%s: log holds %s:\n%s", tc.name, secret, logs.String())
			}
		}
	}
}

func availReq() *backend.Request {
	return &backend.Request{Messages: []backend.Message{{Role: "user", Content: "hi"}}}
}
