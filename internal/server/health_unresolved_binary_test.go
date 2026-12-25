// internal/server/health_unresolved_binary_test.go — regression test for
// lr-92ee18 B2: GET /health must report something other than plain "ok"
// when a configured backend's CLI binary never resolved at startup, and
// must name which backend(s) via unresolved_binaries. Before this fix, a
// backend in this state (WARN-only at startup, no runtime surface) was
// completely invisible to /health, which is the daemon's primary automated
// health-check surface.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/router"
)

// binaryCheckerStubAdapter is a no-op backend.Adapter that also implements
// backend.BinaryChecker, mirroring the real CLI adapters' shape without any
// subprocess-spawning behavior.
type binaryCheckerStubAdapter struct {
	id       string
	resolved bool
	err      error
}

func (s *binaryCheckerStubAdapter) ID() string { return s.id }
func (s *binaryCheckerStubAdapter) Invoke(_ context.Context, _ *backend.Request) (*backend.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &backend.Response{Content: "stub"}, nil
}
func (s *binaryCheckerStubAdapter) Capabilities() backend.Capabilities {
	return backend.Capabilities{}
}
func (s *binaryCheckerStubAdapter) BinaryResolved() bool { return s.resolved }

func TestHealth_UnresolvedBinary_ReportsDegradedAndNamesBackend(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]*config.BackendConfig{
			"broken-cli": {Adapter: config.AdapterClaudeCLI, CostWeight: 1.0},
		},
		Routing: config.RoutingConfig{
			Strategy:                   "scored",
			QuotaWarningThreshold:      0.2,
			HealthProbeIntervalSeconds: 3600,
			DegradedFailureThreshold:   3,
			OfflineFailureThreshold:    6,
		},
	}
	adapters := map[string]backend.Adapter{
		"broken-cli": &binaryCheckerStubAdapter{id: "broken-cli", resolved: false},
	}
	r := router.New(cfg, adapters, nil, nil)

	srv := New(":0", "secret", "secret", false, r, nil, "https://api.anthropic.com", "", "", "", false, "", "test-rev")
	ts := httptest.NewServer(srv.httpServer.Handler)
	defer ts.Close()

	resp := doGet(t, ts, "/health", "secret")
	defer resp.Body.Close()

	var body struct {
		Status             string   `json:"status"`
		Version            string   `json:"version"`
		UnresolvedBinaries []string `json:"unresolved_binaries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /health body: %v", err)
	}

	if body.Status == "ok" {
		t.Errorf("status = %q, want something other than \"ok\" when a configured backend's binary is unresolved", body.Status)
	}
	if len(body.UnresolvedBinaries) != 1 || body.UnresolvedBinaries[0] != "broken-cli" {
		t.Errorf("unresolved_binaries = %v, want [\"broken-cli\"]", body.UnresolvedBinaries)
	}
	if body.Version != "test-rev" {
		t.Errorf("version = %q, want %q", body.Version, "test-rev")
	}
}

func TestHealth_AllBinariesResolved_ReportsOK(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]*config.BackendConfig{
			"working-cli": {Adapter: config.AdapterClaudeCLI, CostWeight: 1.0},
		},
		Routing: config.RoutingConfig{
			Strategy:                   "scored",
			QuotaWarningThreshold:      0.2,
			HealthProbeIntervalSeconds: 3600,
			DegradedFailureThreshold:   3,
			OfflineFailureThreshold:    6,
		},
	}
	adapters := map[string]backend.Adapter{
		"working-cli": &binaryCheckerStubAdapter{id: "working-cli", resolved: true},
	}
	r := router.New(cfg, adapters, nil, nil)

	srv := New(":0", "secret", "secret", false, r, nil, "https://api.anthropic.com", "", "", "", false, "", "test-rev")
	ts := httptest.NewServer(srv.httpServer.Handler)
	defer ts.Close()

	resp := doGet(t, ts, "/health", "secret")
	defer resp.Body.Close()

	var body struct {
		Status             string   `json:"status"`
		UnresolvedBinaries []string `json:"unresolved_binaries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /health body: %v", err)
	}

	if body.Status != "ok" {
		t.Errorf("status = %q, want \"ok\" when every backend's binary resolved", body.Status)
	}
	if len(body.UnresolvedBinaries) != 0 {
		t.Errorf("unresolved_binaries = %v, want empty", body.UnresolvedBinaries)
	}
}

// A missing program and a chain without a backend make /health degraded, but
// routing refuses neither, so neither is in "refused".
func TestHealth_DegradedWithoutARefusedBackend(t *testing.T) {
	cases := []struct {
		name     string
		resolved bool
		chain    []string
		status   string
		usable   bool
	}{
		{name: "program not found, no request yet", chain: []string{"cli"}, status: "degraded", usable: true},
		{name: "chain without a backend", resolved: true, chain: []string{"nosuch"}, status: "degraded"},
		{name: "nothing wrong", resolved: true, chain: []string{"cli"}, status: "ok", usable: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				Backends: map[string]*config.BackendConfig{"cli": {Adapter: config.AdapterClaudeCLI}},
				Chains:   map[string][]string{"c": tc.chain},
			}
			stub := &binaryCheckerStubAdapter{id: "cli", resolved: tc.resolved}
			if !tc.resolved {
				stub.err = errors.New("program not found")
			}
			r := router.New(cfg, map[string]backend.Adapter{"cli": stub}, nil, nil)
			h := New(":0", "secret", "secret", false, r, nil, "", "", "", "", false, "", "test-rev").httpServer.Handler

			var health struct {
				Status             string            `json:"status"`
				Version            string            `json:"version"`
				Backends           map[string]string `json:"backends"`
				UnresolvedBinaries []string          `json:"unresolved_binaries"`
				Refused            []availAnswer     `json:"refused"`
				Chains             map[string]bool   `json:"chains"`
			}
			getJSON(t, h, "/health", &health)
			if health.Status != tc.status || health.Version != "test-rev" || health.Backends["cli"] != "unknown" {
				t.Errorf("status = %q, version = %q, backends = %v", health.Status, health.Version, health.Backends)
			}
			if health.Refused == nil || len(health.Refused) != 0 {
				t.Errorf("refused = %+v, want an empty list", health.Refused)
			}
			if health.Chains["c"] != tc.usable {
				t.Errorf("chains = %v, want c=%v", health.Chains, tc.usable)
			}
			if got := len(health.UnresolvedBinaries) == 1; got == tc.resolved {
				t.Errorf("unresolved_binaries = %v", health.UnresolvedBinaries)
			}
			if !tc.resolved {
				var doctor struct {
					Results []availAnswer `json:"results"`
				}
				getJSON(t, h, "/doctor", &doctor)
				got := doctor.Results[0]
				if got.Routable == nil || !*got.Routable || got.ProbeStatus != "error" {
					t.Errorf("/doctor = %+v, want routable beside a failed probe", got)
				}
			}
		})
	}
}
