// What a start makes of the states a router saved before it.
package router

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/state"
	"github.com/clagentic/clagentic-router/internal/store"
)

func openRestoreStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

// startRouter builds a router on st and returns what it logged while starting.
func startRouter(t *testing.T, st *store.Store, bcfg config.BackendConfig, probeSeconds int, adapters map[string]backend.Adapter) (*Router, string) {
	t.Helper()
	cfg := &config.Config{
		Backends: map[string]*config.BackendConfig{},
		Routing: config.RoutingConfig{
			DegradedFailureThreshold:            3,
			OfflineFailureThreshold:             6,
			ActiveProbeTimeoutSeconds:           5,
			OfflineRecoveryProbeIntervalSeconds: &probeSeconds,
		},
	}
	for id := range adapters {
		cfg.Backends[id] = &bcfg
	}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	return New(cfg, adapters, st, nil), logs.String()
}

func countingAdapter(calls *int, resp *backend.Response, err error) *mockAdapter {
	return &mockAdapter{id: "stub", invoke: func(context.Context, *backend.Request) (*backend.Response, error) {
		*calls++
		return resp, err
	}}
}

func restoreReq() *backend.Request {
	return &backend.Request{Messages: []backend.Message{{Role: "user", Content: "hi"}}}
}

func TestRestore_SavedState(t *testing.T) {
	now := time.Now().UTC()
	ahead, past := now.Add(time.Hour), now.Add(-time.Hour)
	window := config.BackendConfig{RateWindowMaxMessages: 5, RateWindowSeconds: 3600}
	off := func(s state.Snapshot) state.Snapshot {
		s.Status, s.ConsecutiveFailures = state.StatusOffline, 6
		if s.LastErrorType == "" {
			s.LastErrorType = state.ErrTypeAuth
		}
		return s
	}

	cases := []struct {
		name     string
		saved    state.Snapshot
		cfg      config.BackendConfig
		probeOff bool
		status   state.Status
		line     []string // nil: the start says nothing about the backend
		probed   bool     // the first health check's recovery probe calls it
	}{
		{name: "disabled", saved: state.Snapshot{Status: state.StatusOffline, Disabled: true},
			status: state.StatusOffline, line: []string{"reason=disabled", "back_by=enable"}},
		{name: "disabled, quota reset passed", saved: off(state.Snapshot{Disabled: true, QuotaExhausted: true, QuotaResetAt: past}),
			status: state.StatusOffline, line: []string{"reason=disabled", "back_by=enable"}},
		{name: "usable", saved: state.Snapshot{Status: state.StatusDegraded}, status: state.StatusDegraded},
		{name: "quota reset passed", saved: off(state.Snapshot{QuotaExhausted: true, QuotaResetAt: past}),
			status: state.StatusRecovering},
		{name: "rate limit reset passed", saved: off(state.Snapshot{RateLimitResetAt: past}), status: state.StatusRecovering},
		{name: "quota reset ahead", saved: off(state.Snapshot{QuotaExhausted: true, QuotaResetAt: ahead}),
			status: state.StatusOffline, line: []string{"reason=quota_exhausted", "until=", `back_by="its reset"`}},
		{name: "rate limit reset ahead", saved: off(state.Snapshot{RateLimitResetAt: ahead}),
			status: state.StatusOffline, line: []string{"reason=offline", "until=", `back_by="its reset"`}},
		{name: "quota reset unknown", saved: off(state.Snapshot{QuotaExhausted: true}),
			status: state.StatusOffline, probed: true, line: []string{"reason=quota_exhausted", `back_by="recovery probe"`}},
		{name: "offline, probe on", saved: off(state.Snapshot{}),
			status: state.StatusOffline, probed: true, line: []string{"reason=offline", `back_by="recovery probe"`}},
		{name: "offline, probe off", saved: off(state.Snapshot{}), probeOff: true,
			status: state.StatusOffline, line: []string{"reason=offline", `back_by="reset by hand"`}},
		{name: "wrong model setting", saved: off(state.Snapshot{LastErrorType: state.ErrTypeModelConfig}),
			status: state.StatusUnknown},
		{name: "window ended", cfg: window, status: state.StatusHealthy,
			saved: state.Snapshot{Status: state.StatusHealthy, RateWindowMessages: 5, RateWindowStart: now.Add(-2 * time.Hour)}},
		{name: "window running", cfg: window, status: state.StatusHealthy,
			saved: state.Snapshot{Status: state.StatusHealthy, RateWindowMessages: 5, RateWindowStart: now},
			line:  []string{"reason=rate_window_full", "until=", `back_by="its window end"`}},
	}

	for _, tc := range cases {
		st, _ := openRestoreStore(t)
		saved := tc.saved
		saved.BackendID, saved.LastErrorRaw, saved.UpdatedAt = "b", "RAW-ERROR-TEXT", now
		st.SaveState(saved)

		interval, calls := 300, 0
		if tc.probeOff {
			interval = 0
		}
		r, logs := startRouter(t, st, tc.cfg, interval,
			map[string]backend.Adapter{"b": countingAdapter(&calls, &backend.Response{Content: "ok"}, nil)})

		snap, _ := r.StateSnapshot("b")
		if snap.Status != tc.status {
			t.Errorf("%s: status = %q, want %q", tc.name, snap.Status, tc.status)
		}
		if tc.name == "window ended" && snap.RateWindowMessages != 0 {
			t.Errorf("%s: message count = %d, want 0", tc.name, snap.RateWindowMessages)
		}
		if got := r.Availability(snap).Usable(); got != (tc.line == nil) {
			t.Errorf("%s: usable = %v, want %v", tc.name, got, tc.line == nil)
		}
		if got := strings.Count(logs, "backend=b"); (tc.line == nil && got != 0) || (tc.line != nil && got != 1) {
			t.Errorf("%s: log lines naming the backend = %d:\n%s", tc.name, got, logs)
		}
		for _, part := range tc.line {
			if !strings.Contains(logs, part) {
				t.Errorf("%s: log lacks %s:\n%s", tc.name, part, logs)
			}
		}
		if strings.Contains(logs, "RAW-ERROR-TEXT") {
			t.Errorf("%s: log holds the saved error text:\n%s", tc.name, logs)
		}
		if logs != "" {
			t.Logf("%s: %s", tc.name, logs)
		}
		r.offlineRecoveryProbe()
		wantCalls := 0
		if tc.probed {
			wantCalls = 1
		}
		if calls != wantCalls {
			t.Errorf("%s: recovery probe calls = %d, want %d", tc.name, calls, wantCalls)
		}
	}
}

// A backend that never failed keeps its state, and the second router routes to
// it as the first did.
func TestRestore_NeverFailedBackend(t *testing.T) {
	st, _ := openRestoreStore(t)
	used, calls := 0.5, 0
	resp := &backend.Response{Content: "ok", PromptTokensEst: 3, CompletionTokensEst: 4,
		RateLimitEvent: &backend.RateLimitEvent{Status: "allowed_warning", Utilization: &used, ResetsAt: time.Now().Add(time.Hour)}}
	adapters := map[string]backend.Adapter{"b": countingAdapter(&calls, resp, nil)}
	bcfg := config.BackendConfig{RateWindowMaxMessages: 10, RateWindowSeconds: 3600}

	first, _ := startRouter(t, st, bcfg, 0, adapters)
	if _, _, err := first.Route(context.Background(), restoreReq(), []string{"b"}); err != nil {
		t.Fatalf("first Route: %v", err)
	}
	// The event is applied after the success is saved; the periodic flush saves it.
	first.flushStatesToStore()
	want, _ := first.StateSnapshot("b")

	second, _ := startRouter(t, st, bcfg, 0, adapters)
	got, _ := second.StateSnapshot("b")
	if got.Status != want.Status || got.QuotaTokensRemaining != want.QuotaTokensRemaining ||
		got.QuotaTokensTotal != want.QuotaTokensTotal || got.RateWindowMessages != want.RateWindowMessages ||
		got.TotalCalls != want.TotalCalls || got.TotalTokensEst != want.TotalTokensEst {
		t.Errorf("restored %+v, want %+v", got, want)
	}
	if _, meta, err := second.Route(context.Background(), restoreReq(), []string{"b"}); err != nil || meta.BackendID != "b" || calls != 2 {
		t.Errorf("second Route: meta = %+v, err = %v, calls = %d", meta, err, calls)
	}
}

// One warning for a row that cannot be read, none for a backend without a row.
func TestRestore_UnreadableAndMissingRow(t *testing.T) {
	st, path := openRestoreStore(t)
	st.SaveState(state.Snapshot{BackendID: "bad", Status: state.StatusOffline})
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE backend_states SET consecutive_failures = 'x'`); err != nil {
		t.Fatal(err)
	}

	calls := 0
	stub := countingAdapter(&calls, &backend.Response{Content: "ok"}, nil)
	r, logs := startRouter(t, st, config.BackendConfig{}, 0, map[string]backend.Adapter{"bad": stub, "new": stub})

	if strings.Count(logs, "level=WARN") != 1 || !strings.Contains(logs, "backend=bad") || strings.Contains(logs, "backend=new") {
		t.Errorf("want one warning naming bad only:\n%s", logs)
	}
	for _, id := range []string{"bad", "new"} {
		if snap, ok := r.StateSnapshot(id); !ok || snap.Status != state.StatusUnknown {
			t.Errorf("%s: %+v, want a fresh state", id, snap)
		}
	}
}

// A wrong model setting gets one request after a start. Still wrong, it takes
// the backend out again and the chain goes on.
func TestRestore_ModelSettingStillWrong(t *testing.T) {
	st, _ := openRestoreStore(t)
	st.SaveState(state.Snapshot{BackendID: "a", Status: state.StatusOffline, ConsecutiveFailures: 1,
		LastErrorType: state.ErrTypeModelConfig})
	var wrong, good int
	r, _ := startRouter(t, st, config.BackendConfig{}, 300, map[string]backend.Adapter{
		"a": countingAdapter(&wrong, nil, &backend.InvokeError{Type: backend.ErrTypeModelConfig, Raw: "no such model"}),
		"b": countingAdapter(&good, &backend.Response{Content: "ok"}, nil),
	})

	for i := 1; i <= 2; i++ {
		_, meta, err := r.Route(context.Background(), restoreReq(), []string{"a", "b"})
		if err != nil || meta.BackendID != "b" || wrong != 1 || good != i {
			t.Fatalf("Route %d: meta = %+v, err = %v, calls a=%d b=%d", i, meta, err, wrong, good)
		}
	}
	if snap, _ := r.StateSnapshot("a"); snap.Status != state.StatusOffline {
		t.Errorf("a: status = %q, want offline", snap.Status)
	}
}
