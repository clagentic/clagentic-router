package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestProxyMaxRequest_DefaultAndExplicit(t *testing.T) {
	var p ProxyConfig
	if got := p.MaxRequest(); got != DefaultMaxRequest {
		t.Errorf("default MaxRequest = %s, want %s", got, DefaultMaxRequest)
	}
	p.MaxRequestSeconds = 45
	if got := p.MaxRequest(); got != 45*time.Second {
		t.Errorf("explicit MaxRequest = %s, want 45s", got)
	}
}

func TestTimeoutPreviouslyUnenforced(t *testing.T) {
	unenforced := []AdapterType{AdapterClaudeCLI, AdapterCodexCLI, AdapterCodexSubagent, AdapterGeminiCLI, AdapterBedrockAPI}
	for _, a := range unenforced {
		if !timeoutPreviouslyUnenforced(a) {
			t.Errorf("%s should be flagged as previously ignoring timeout_seconds", a)
		}
	}
	// An adapter type added later must not be reported as previously unbounded.
	for _, a := range []AdapterType{AdapterOllamaHTTP, AdapterAnthropicAPI, AdapterOpenAIAPI, AdapterType("future_adapter")} {
		if timeoutPreviouslyUnenforced(a) {
			t.Errorf("%s must not be flagged as previously unbounded", a)
		}
	}
}

// The warning text is derived from DefaultBackendTimeout, the same constant
// Timeout() falls back to, so the two cannot drift apart.
func TestTimeoutWarning_DerivedFromDefaultConstant(t *testing.T) {
	var b BackendConfig
	if b.Timeout() != DefaultBackendTimeout {
		t.Fatalf("Timeout() = %s, want DefaultBackendTimeout %s", b.Timeout(), DefaultBackendTimeout)
	}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	c := &Config{Backends: map[string]*BackendConfig{"cli": {Adapter: AdapterClaudeCLI}}}
	if err := c.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !strings.Contains(buf.String(), DefaultBackendTimeout.String()) {
		t.Errorf("warning does not carry %q: %s", DefaultBackendTimeout, buf.String())
	}
}

func TestValidate_MessageLimitNeedsAWindow(t *testing.T) {
	cases := []struct {
		name         string
		seconds      int
		wantLimit    int
		wantWarnings int
	}{
		{name: "no window length", wantWarnings: 1},
		{name: "both set", seconds: 60, wantLimit: 5},
	}

	prev := slog.Default()
	defer slog.SetDefault(prev)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			b := &BackendConfig{Adapter: AdapterOllamaHTTP, URL: "http://unused.invalid",
				RateWindowSeconds: tc.seconds, RateWindowMaxMessages: 5}
			if err := (&Config{Backends: map[string]*BackendConfig{"b": b}}).validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
			if b.RateWindowMaxMessages != tc.wantLimit {
				t.Errorf("limit = %d, want %d", b.RateWindowMaxMessages, tc.wantLimit)
			}
			log := buf.String()
			if got := strings.Count(log, "level=WARN"); got != tc.wantWarnings {
				t.Errorf("warnings = %d, want %d: %s", got, tc.wantWarnings, log)
			}
			if tc.wantWarnings > 0 && (!strings.Contains(log, "rate_window_max_messages") ||
				!strings.Contains(log, "rate_window_seconds") || !strings.Contains(log, "not in force")) {
				t.Errorf("warning does not say what is not in force: %s", log)
			}
		})
	}
}
