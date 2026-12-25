// internal/router/router.go — core routing engine.
//
// Router is the central coordinator. It owns all backend state, all adapters,
// and the fallback chain walking logic. It is the only component that mutates
// BackendState.
//
// All public methods are safe for concurrent use.
package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/clagentic/clagentic-router/internal/backend"
	"github.com/clagentic/clagentic-router/internal/config"
	"github.com/clagentic/clagentic-router/internal/state"
	"github.com/clagentic/clagentic-router/internal/store"
)

// ErrAllFailed is returned when every backend in the chain fails.
var ErrAllFailed = errors.New("all backends in chain failed or unavailable")

// ErrNoChain is returned when the chain resolves to no backends.
var ErrNoChain = errors.New("chain resolved to no configured backends")

// ErrNoToolCapableBackend is returned by FilterChainForTools when a chain
// resolves to at least one backend, but none of them declare
// Capabilities().SupportsTools. Callers use this to refuse a tool-bearing
// request explicitly rather than silently dropping the tools and returning
// a 200 (the defect this capability model exists to close).
var ErrNoToolCapableBackend = errors.New("chain has no tool-capable backend")

// ChainExhaustedError wraps ErrAllFailed with the classified ErrorType of the
// last backend that failed before the chain gave up (lr-807319). It carries
// no raw error text, backend id, or any other identifying detail — Type is
// the same state.ErrorType/backend.ErrorType enum (byte-identical string
// values, see adapter.go) already published, type-only, via GET /v1/models'
// "last_error_type" field. This reuses that existing redaction boundary
// rather than inventing a new one: callers on the total-failure path get the
// same category of information ("auth", "quota", ...) that a caller polling
// /v1/models for an individual backend already has, with no new raw-text
// surface.
type ChainExhaustedError struct {
	Type state.ErrorType
}

func (e *ChainExhaustedError) Error() string {
	return fmt.Sprintf("%s: last_error_type=%s", ErrAllFailed, e.Type)
}

func (e *ChainExhaustedError) Unwrap() error { return ErrAllFailed }

// localPoller is the interface implemented by LlamaCppPoller and OllamaPoller.
// Only Start is required; the router manages the goroutine lifecycle.
type localPoller interface {
	Start(ctx context.Context)
}

// RouteMeta carries routing metadata for the caller (surfaced as HTTP headers).
type RouteMeta struct {
	BackendID      string
	ChainPosition  int    // 0 = primary used, 1+ = fallback step N
	FallbackReason string // non-empty when chain was advanced
	LatencyMS      int64
}

// Notification is a status-change event passed to the alert hook.
type Notification struct {
	Event     string
	BackendID string
	Snapshot  state.Snapshot
	Fallback  string // backend that took over, if any
	ChainName string // empty for ad-hoc calls
}

// AlertHook is called on significant state transitions.
type AlertHook func(n Notification)

// Router routes LLM calls across configured backends with fallback and scoring.
type Router struct {
	cfg       *config.Config
	states    map[string]*state.BackendState
	adapters  map[string]backend.Adapter
	store     *store.Store
	alertHook AlertHook

	// usagePollers are started by RegisterUsagePollers and run until Stop.
	usagePollers []*backend.UsagePoller

	// localPollers are started in backgroundLoop and run until Stop.
	// Registered via RegisterLlamaCppPoller / RegisterOllamaPoller.
	localPollers []localPoller

	// quotaProbers runs idle-quota probe loops for claude_cli backends that have
	// quota_probe.enabled=true. Keyed by backend ID.
	quotaProbers map[string]*backend.QuotaProber

	mu sync.RWMutex

	// Background goroutine management
	stopCh chan struct{}
	wg     sync.WaitGroup
}

// New creates a Router from the given config and adapter map.
// store may be nil (no persistence). alertHook may be nil.
func New(cfg *config.Config, adapters map[string]backend.Adapter, st *store.Store, hook AlertHook) *Router {
	states := make(map[string]*state.BackendState, len(adapters))
	var restored []string
	for id := range adapters {
		states[id] = state.New(id)
		if st == nil {
			continue
		}
		snap, err := st.LoadState(id)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				slog.Warn("router: saved state not readable, starting fresh", "backend", id, "err", err)
			}
			continue
		}
		states[id].RestoreFromSnapshot(snap)
		restored = append(restored, id)
	}
	// Build quota probers for claude_cli backends that have quota_probe.enabled.
	probers := make(map[string]*backend.QuotaProber)
	for id, bcfg := range cfg.Backends {
		if !bcfg.QuotaProbe.Enabled {
			continue
		}
		adp, ok := adapters[id]
		if !ok {
			continue
		}
		// Only create probers for ClaudeCLIAdapter; other adapters do not emit
		// rate_limit_event lines so the probe would produce no useful data.
		if _, isClaude := adp.(*backend.ClaudeCLIAdapter); !isClaude {
			continue
		}
		probers[id] = backend.NewQuotaProber(id, bcfg.QuotaProbe, adp)
	}
	r := &Router{
		cfg:          cfg,
		states:       states,
		adapters:     adapters,
		store:        st,
		alertHook:    hook,
		stopCh:       make(chan struct{}),
		quotaProbers: probers,
	}
	slices.Sort(restored)
	for _, id := range restored {
		r.settleRestored(id)
	}
	return r
}

// settleRestored ends what ran out while the router was down, and logs what
// keeps a restored backend unused and what brings it back. The saved error text
// stays out of the log.
func (r *Router) settleRestored(id string) {
	bs := r.states[id]
	bs.TryRecover()
	if cfg := r.cfg.Backends[id]; cfg != nil {
		bs.UpdateRateWindow(cfg.RateWindowSeconds)
	}
	snap := bs.Snapshot()
	a := r.Availability(snap)
	if a.Usable() {
		return
	}
	back := "reset by hand"
	switch {
	case a.Reason == ReasonDisabled:
		back = "enable"
	case a.Reason == ReasonRateWindowFull:
		back = "its window end"
	case !a.Until.IsZero():
		back = "its reset"
	// The probe passes over a wrong model setting.
	case r.cfg.Routing.OfflineRecoveryProbeInterval() > 0 && snap.LastErrorType != state.ErrTypeModelConfig:
		back = "recovery probe"
	}
	attrs := []any{"backend", id, "reason", a.Reason}
	if !a.Until.IsZero() {
		attrs = append(attrs, "until", a.Until.Format(time.RFC3339))
	}
	slog.Info("router: restored backend is not used", append(attrs, "back_by", back)...)
}

// RegisterUsagePollers attaches usage pollers to the router.
// Pollers are started when Start is called and stopped when Stop is called.
// The poller's OnUpdate callback is set to update the corresponding backend state.
// Call before Start; safe to call with an empty slice.
func (r *Router) RegisterUsagePollers(pollers []*backend.UsagePoller) {
	for _, p := range pollers {
		// Capture loop variable
		pp := p
		bid := pp.BackendID
		if bs := r.getState(bid); bs != nil {
			bs.LimitPolledEstimate(pp.Interval)
		}
		pp.OnUpdate = func(sample backend.UsageSample) {
			bs := r.getState(bid)
			if bs == nil {
				return
			}
			// Scale USD to token-equivalent units (1 USD = 1,000,000 units).
			// Only the ratio matters for scoring, so the unit choice is arbitrary.
			const usdScale = 1_000_000
			remaining := int64(sample.RemainingUSD * usdScale)
			total := int64(sample.TotalUSD * usdScale)
			bs.SetQuotaFromPoll(remaining, total, sample.ResetAt, pp.Interval)
			if r.store != nil {
				r.store.SaveState(bs.Snapshot())
			}
			slog.Info("usage_poller: quota updated",
				"backend", bid,
				"remaining_usd", fmt.Sprintf("%.2f", sample.RemainingUSD),
				"total_usd", fmt.Sprintf("%.2f", sample.TotalUSD),
			)
			r.alertQuotaLow(bid, bs)
		}
		r.usagePollers = append(r.usagePollers, pp)
	}
}

// RegisterLlamaCppPoller attaches a llama.cpp capacity poller and wires its
// OnUpdate callback to call SetLocalCapacity on the corresponding backend state.
// Call before Start.
func (r *Router) RegisterLlamaCppPoller(p *backend.LlamaCppPoller) {
	bid := p.BackendID
	if bs := r.getState(bid); bs != nil {
		bs.SetSlotPollInterval(p.Interval)
	}
	p.OnUpdate = func(snap backend.LlamaCppCapacity) {
		bs := r.getState(bid)
		if bs == nil {
			return
		}
		if snap.Healthy {
			// llama.cpp has no VRAM API in this slice; pass -1 (unknown).
			// ModelHot is always true for llama.cpp (it serves one model).
			bs.SetLocalCapacity(snap.SlotsIdle, snap.TotalSlots, -1.0, true)
		} else {
			bs.SetLocalLoading()
		}
		slog.Debug("llamacpp_poller: capacity updated",
			"backend", bid,
			"slots_idle", snap.SlotsIdle,
			"slots_total", snap.TotalSlots,
			"healthy", snap.Healthy,
		)
	}
	r.localPollers = append(r.localPollers, p)
}

// RegisterOllamaPoller attaches an Ollama capacity poller and wires its
// OnUpdate callback to call SetLocalCapacity on the corresponding backend state.
// Call before Start.
func (r *Router) RegisterOllamaPoller(p *backend.OllamaPoller) {
	bid := p.BackendID
	p.OnUpdate = func(snap backend.OllamaCapacity) {
		bs := r.getState(bid)
		if bs == nil {
			return
		}
		// Ollama has no slot API; pass 0 for both slot fields.
		// VRAMHeadroomPct is computed from the snap; -1 when total is unknown.
		var vramPct float64 = -1.0
		if snap.VRAMTotal > 0 {
			vramPct = float64(snap.VRAMHeadroom) / float64(snap.VRAMTotal)
		}
		bs.SetLocalCapacity(0, 0, vramPct, snap.ModelHot)
		slog.Debug("ollama_poller: capacity updated",
			"backend", bid,
			"vram_used", snap.VRAMUsed,
			"vram_total", snap.VRAMTotal,
			"model_hot", snap.ModelHot,
		)
	}
	r.localPollers = append(r.localPollers, p)
}

// Start launches background maintenance goroutines (health probing, state flush).
func (r *Router) Start() {
	r.wg.Add(1)
	go r.backgroundLoop()
}

// startQuotaProbers launches all registered quota probe loops.
// Called from backgroundLoop so they share the same context lifetime.
func (r *Router) startQuotaProbers(ctx context.Context) {
	for bid, p := range r.quotaProbers {
		// Capture loop variables.
		probeBid := bid
		prober := p
		prober.Skip = func() bool { return r.getState(probeBid).Snapshot().Disabled }
		prober.Start(ctx, func(resp *backend.Response) {
			// Probers only ever wrap ClaudeCLIAdapter (see New's construction
			// guard above), so effectiveRateLimitEvent's header-synthesis
			// fallback is always a no-op here (claude_cli never populates
			// RateLimitInfo) — used anyway for a single call path, not two.
			r.applyRateLimitEvent(ctx, probeBid, effectiveRateLimitEvent(resp), time.Time{})
		})
		slog.Info("quota_probe: started probe loop", "backend", probeBid)
	}
}

// stopQuotaProbers shuts down all running quota probe loops.
func (r *Router) stopQuotaProbers() {
	for _, p := range r.quotaProbers {
		p.Stop()
	}
}

// Stop shuts down background goroutines gracefully.
func (r *Router) Stop() {
	close(r.stopCh)
	r.wg.Wait()
}

// Route sends req to the best available backend from chain and returns the response.
// chain is a list of tier aliases or backend IDs in preference order.
// On success, meta describes which backend was used and at what chain position.
func (r *Router) Route(ctx context.Context, req *backend.Request, chain []string) (*backend.Response, *RouteMeta, error) {
	if len(chain) == 0 {
		r.logRefused(chain, backend.RequestIDFromCtx(ctx), false)
		return nil, nil, ErrNoChain
	}

	reqID := backend.RequestIDFromCtx(ctx)
	var lastErr error
	var lastErrType state.ErrorType
	tried := make([]string, 0, len(chain))

	// reqHasTools gates the sticky-through-fallback tool-capability filter
	// below. Gated on req.HasTools (the presence bit every routed entry
	// point sets — see backend.Request.HasTools doc), not len(req.Tools),
	// because req.Tools may be nil even when the wire request carried tools:
	// today's server-layer translation (anthropicToBackendMessages /
	// chatCompletions) does not decode tool definitions into backend.ToolDef
	// at all, only detects presence. Gating on len(req.Tools) would silently
	// stop enforcing the moment a caller sends tools that never get decoded
	// into the neutral IR — exactly backwards for a safety filter.
	//
	// FilterChainForTools (called by the server layer before Route) only
	// screens entries out at the chain-resolution level — a tier-alias or
	// role-chain entry whose candidate set MIXES capable and incapable
	// backends is deliberately kept as-is by that filter (see its doc), on
	// the understanding that Route's own per-candidate walk enforces
	// capability from here on. Without the filter below, a tools-bearing
	// request against such a mixed entry could select an incapable backend
	// when the capable one is unavailable/degraded — silently dropping the
	// tools at the fallback boundary, the exact defect class lr-be9454's
	// refusal was built to close, just relocated one level deeper (lr-add405).
	reqHasTools := req.HasTools

	for i, entry := range chain {
		candidates := r.resolveChainEntry(entry)
		if reqHasTools {
			candidates = r.filterToolCapable(candidates)
		}
		if len(candidates) == 0 {
			slog.Debug("router: chain entry resolved to no backends", "entry", entry, "request_id", reqID, "tools_present", reqHasTools)
			continue
		}

		bid, bidScore := r.selectBest(candidates, req)
		if bid == "" {
			slog.Debug("router: all backends in tier unavailable", "entry", entry, "request_id", reqID)
			continue
		}

		// Snapshot quota state at routing time for the log row.
		var routingUtilization *float64
		var routingRateLimitType string
		if bs := r.getState(bid); bs != nil {
			snap := bs.Snapshot()
			if snap.LastQuotaSnapshot != nil {
				routingRateLimitType = snap.LastQuotaSnapshot.RateLimitType
				routingUtilization = snap.LastQuotaSnapshot.Utilization
			}
		}

		tried = append(tried, bid)
		start := time.Now()
		// The per-backend timeout is enforced here, once, for every adapter
		// family (CLI subprocess, bedrock_api, HTTP) instead of in each
		// adapter: a deadline on the Invoke context kills exec.CommandContext
		// subprocesses and aborts SDK/HTTP calls alike.
		invokeCtx, cancelInvoke := context.WithTimeoutCause(ctx, r.backendTimeout(bid), ErrBackendTimeout)
		resp, err := r.adapters[bid].Invoke(invokeCtx, req)
		// The failure is attributed exactly once, here, from the cause the
		// innermost context recorded at its first event (the cause survives
		// cancelInvoke only until it runs, hence read before it). Which context
		// happens to look done afterwards says nothing about which event came
		// first: a parent expiring while this backend's own deadline already
		// fired must still be charged to the backend.
		var cause error
		if err != nil {
			cause = context.Cause(invokeCtx)
		}
		cancelInvoke()
		latencyMS := time.Since(start).Milliseconds()

		backendTimedOut := errors.Is(cause, ErrBackendTimeout) || errors.Is(cause, ErrChainBudget)
		if err != nil && cause != nil && !backendTimedOut {
			// The caller went away, or the request deadline (the operator's
			// proxy.max_request_seconds, or a deadline set outside the router)
			// expired mid-Invoke. Neither is a backend fault: no health
			// penalty, no further tiers, since delivery is impossible either
			// way. The deadline case gets its own outcome so it is
			// distinguishable from a client disconnect.
			outcome := "cancelled"
			if errors.Is(cause, context.DeadlineExceeded) {
				outcome = "request_deadline"
			}
			slog.Info("router: request context done during invoke, not penalizing backend",
				"backend", bid, "chain_pos", i, "cause", CauseLabel(cause), "outcome", outcome, "latency_ms", latencyMS, "request_id", reqID)
			if r.store != nil {
				r.store.LogCall(store.CallLogInput{
					BackendID:     bid,
					TierAlias:     entry,
					ChainPosition: i,
					Outcome:       outcome,
					LatencyMS:     int(latencyMS),
					Model:         r.cfg.Backends[bid].Model,
					Score:         bidScore,
					RequestID:     reqID,
					FallbackCount: i,
					ToolsPresent:  req.HasTools,
				})
			}
			return nil, nil, fmt.Errorf("router: request context done (%s): %w", outcome, cause)
		}

		if err == nil {
			// Success
			r.recordSuccess(bid, resp, latencyMS)
			event := effectiveRateLimitEvent(resp)
			r.applyRateLimitEvent(ctx, bid, event, fallbackResetAt(resp, event))

			meta := &RouteMeta{
				BackendID:     bid,
				ChainPosition: i,
				LatencyMS:     latencyMS,
			}
			if i > 0 {
				// The winner's own state says nothing about why the chain
				// advanced; report the last failed attempt before it.
				meta.FallbackReason = string(lastErrType)
				if meta.FallbackReason == "" {
					meta.FallbackReason = "chain_advance"
				}
			}

			if r.store != nil {
				r.store.LogCall(store.CallLogInput{
					BackendID:           bid,
					TierAlias:           entry,
					ChainPosition:       i,
					Outcome:             "pass",
					PromptTokensEst:     resp.PromptTokensEst,
					CompletionTokensEst: resp.CompletionTokensEst,
					LatencyMS:           int(latencyMS),
					CostUSD:             resp.CostUSD,
					Model:               r.cfg.Backends[bid].Model,
					Score:               bidScore,
					RequestID:           reqID,
					RateLimitType:       routingRateLimitType,
					Utilization:         routingUtilization,
					FallbackCount:       i,
					ToolsPresent:        req.HasTools,
				})
			}
			r.recordCacheUsage(ctx, bid, resp)

			return resp, meta, nil
		}

		// Failure — classify and record
		var ie *backend.InvokeError
		errType := state.ErrTypeUnknown
		errRaw := err.Error()
		if errors.As(err, &ie) {
			errType = state.ErrorType(ie.Type)
			errRaw = ie.Raw
		}
		if backendTimedOut {
			// Adapters classify a deadline kill inconsistently (CLI adapters via
			// IsContextDeadlineKill, SDK/HTTP adapters as unknown/network);
			// when a backend-charged deadline fired the cause is known, so
			// normalize. An ErrChainBudget expiry is charged the same way even
			// when the backend ran less than its own full timeout: it overran
			// the budget the chain allotted it, including time an earlier tier
			// spent after its own kill.
			errType = state.ErrTypeTimeout
			errRaw = fmt.Sprintf("%s (backend timeout %s)", CauseLabel(cause), r.backendTimeout(bid))
		}

		change := r.recordFailure(bid, errType, errRaw, backend.ParseResetTime(errRaw), latencyMS)

		if r.store != nil {
			r.store.LogCall(store.CallLogInput{
				BackendID:     bid,
				TierAlias:     entry,
				ChainPosition: i,
				Outcome:       "fallback",
				ErrorType:     string(errType),
				LatencyMS:     int(latencyMS),
				Model:         r.cfg.Backends[bid].Model,
				Score:         bidScore,
				RequestID:     reqID,
				RateLimitType: routingRateLimitType,
				Utilization:   routingUtilization,
				FallbackCount: i,
				ToolsPresent:  req.HasTools,
			})
		}

		// Fire alert on state change
		if change.Changed() && r.alertHook != nil {
			snap := r.getState(bid).Snapshot()
			r.alertHook(Notification{
				Event:     stateChangeEvent(change.To, change.ErrorType),
				BackendID: bid,
				Snapshot:  snap,
			})
		}

		lastErr = err
		if backendTimedOut {
			// Carry the cause so the server-side chain-exhausted log names the
			// deadline owner (backend vs chain budget), not just "killed".
			lastErr = fmt.Errorf("%w: %w", cause, err)
		}
		lastErrType = errType
		slog.Info("router: backend failed, advancing chain",
			"backend", bid, "chain_pos", i, "error_type", errType, "latency_ms", latencyMS, "request_id", reqID)

		// A backend-charged timeout advances the chain only while the request
		// itself is still live. This is a decision-time budget check, not
		// attribution: the failure was already charged above. An exhausted
		// chain budget (or a client that left after the backend's own deadline
		// fired) leaves no tier a chance to run.
		if backendTimedOut && ctx.Err() != nil {
			break
		}
	}

	r.logRefused(chain, reqID, reqHasTools)

	if r.store != nil {
		for _, bid := range tried {
			r.store.LogCall(store.CallLogInput{
				BackendID:     bid,
				TierAlias:     strings.Join(chain, ","),
				ChainPosition: len(chain) - 1,
				Outcome:       "degraded",
				ErrorType:     "all_failed",
				Model:         r.cfg.Backends[bid].Model,
				RequestID:     reqID,
				FallbackCount: len(tried),
				ToolsPresent:  req.HasTools,
			})
			break // one degraded row for the whole call
		}
	}

	if lastErr != nil {
		// %w on both ErrAllFailed (via ChainExhaustedError.Unwrap) and the raw
		// lastErr: errors.Is(err, ErrAllFailed) still matches unchanged for
		// existing callers, errors.As(err, &ie) still reaches the wrapped
		// *backend.InvokeError for server-side logging, and a new
		// errors.As(err, &ChainExhaustedError{}) additionally reaches the
		// type-only classification. lastErr's raw text is logged server-side
		// only (handlers.go/messages.go) — never in the client-facing 503 body.
		return nil, nil, fmt.Errorf("%w: last error: %w", &ChainExhaustedError{Type: lastErrType}, lastErr)
	}
	return nil, nil, ErrAllFailed
}

// deliveryMargin is added to a chain's summed backend timeouts when deriving
// the HTTP write deadline, covering response serialization and flush.
const deliveryMargin = 30 * time.Second

// DeliveryMargin is deliveryMargin for the HTTP layer, which reserves the same
// span at the end of a routed request so a Route that succeeds still has time
// to write its response.
const DeliveryMargin = deliveryMargin

// backendTimeout returns the effective per-call timeout for one backend.
func (r *Router) backendTimeout(bid string) time.Duration {
	if bc, ok := r.cfg.Backends[bid]; ok && bc != nil {
		return bc.Timeout()
	}
	return (&config.BackendConfig{}).Timeout()
}

// RequestDeadline returns the longest wall-clock time a routed request over
// chain can legitimately take: for each chain entry the largest backend
// timeout among that entry's candidates (any of them may be selected), summed
// across entries, plus deliveryMargin. The result is capped by
// proxy.max_request_seconds, which wins when explicitly set below the sum.
// The HTTP layer uses it as the per-request write deadline.
//
// capped reports whether max_request_seconds is what bounded the result, so the
// caller can create the route context with the matching cause (ErrRequestCap
// versus ErrChainBudget) and the router can attribute an expiry to the right
// owner.
func (r *Router) RequestDeadline(chain []string) (d time.Duration, capped bool) {
	var total time.Duration
	for _, entry := range chain {
		var longest time.Duration
		for _, bid := range r.resolveChainEntry(entry) {
			if t := r.backendTimeout(bid); t > longest {
				longest = t
			}
		}
		total += longest
	}
	total += deliveryMargin
	if limit := r.cfg.Proxy.MaxRequest(); total > limit {
		return limit, true
	}
	return total, false
}

// MaxRequest returns the configured per-request ceiling used as the write
// deadline for passthrough requests (see config.ProxyConfig.MaxRequest).
func (r *Router) MaxRequest() time.Duration {
	return r.cfg.Proxy.MaxRequest()
}

// ResolveModel parses the model field from a chat completion request into a chain.
// Syntax:
//   - "chain:alias1,alias2,alias3"  → explicit chain
//   - "role:chain-name"             → named chain from config
//   - "backend:backend-id"          → single backend (skip scoring)
//   - "alias"                       → single tier alias
func (r *Router) ResolveModel(model string) []string {
	switch {
	case strings.HasPrefix(model, "chain:"):
		parts := strings.Split(strings.TrimPrefix(model, "chain:"), ",")
		cleaned := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				cleaned = append(cleaned, t)
			}
		}
		return cleaned

	case strings.HasPrefix(model, "role:"):
		name := strings.TrimPrefix(model, "role:")
		if chain, ok := r.cfg.Chains[name]; ok {
			return chain
		}
		slog.Warn("router: unknown role in model field", "role", name)
		return nil

	case strings.HasPrefix(model, "backend:"):
		bid := strings.TrimPrefix(model, "backend:")
		if _, ok := r.adapters[bid]; ok {
			return []string{bid}
		}
		slog.Warn("router: unknown backend in model field", "backend", bid)
		return nil

	default:
		// Try as tier alias, then as direct backend ID
		if candidates := r.resolveChainEntry(model); len(candidates) > 0 {
			return []string{model} // return the alias, resolveChainEntry handles it
		}
		return nil
	}
}

// AdapterCapabilities returns the declared capabilities of one backend's
// adapter, or (Capabilities{}, false) if backendID is not configured.
func (r *Router) AdapterCapabilities(backendID string) (backend.Capabilities, bool) {
	r.mu.RLock()
	adp, ok := r.adapters[backendID]
	r.mu.RUnlock()
	if !ok {
		return backend.Capabilities{}, false
	}
	return adp.Capabilities(), true
}

// UnresolvedBinaryBackends returns the IDs of all configured backends whose
// adapter implements backend.BinaryChecker and reports BinaryResolved() ==
// false — i.e. every CLI-subprocess backend (claude_cli, codex_cli,
// codex_subagent, gemini_cli) whose binary could not be found at
// construction time (or a later refreshBin call). Backends whose adapter
// does not implement BinaryChecker at all (the HTTP adapters — see that
// interface's doc) are never included; "no binary concept" is not the same
// condition as "binary unresolved" (lr-92ee18 B2).
//
// Sorted for deterministic output (used directly in /health's JSON body).
func (r *Router) UnresolvedBinaryBackends() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var unresolved []string
	for id, adp := range r.adapters {
		if bc, ok := adp.(backend.BinaryChecker); ok && !bc.BinaryResolved() {
			unresolved = append(unresolved, id)
		}
	}
	sort.Strings(unresolved)
	return unresolved
}

// FilterChainForTools narrows chain to entries that resolve to at least one
// tool-capable backend. A tier-alias or role-chain entry whose candidate set
// contains a mix of capable and incapable backends is kept as-is — Route's
// own selectBest/fallback walk still needs the full candidate list at that
// position, and per-candidate exclusion happens inside Route via the normal
// scoring/fallback path once a caller has confirmed (via this filter) that
// tool-bearing traffic is permitted on the chain at all.
//
// Returns ErrNoToolCapableBackend when chain is non-empty but resolves to no
// tool-capable backend anywhere in it — the caller (server layer) must
// refuse the request rather than route it through an incapable backend that
// would silently drop the tools.
func (r *Router) FilterChainForTools(chain []string) ([]string, error) {
	if len(chain) == 0 {
		return nil, ErrNoChain
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	filtered := make([]string, 0, len(chain))
	anyCapable := false

	for _, entry := range chain {
		candidates := r.resolveChainEntry(entry)
		entryHasCapable := false
		for _, bid := range candidates {
			adp, ok := r.adapters[bid]
			if !ok {
				continue
			}
			if adp.Capabilities().SupportsTools {
				entryHasCapable = true
				anyCapable = true
				break
			}
		}
		if entryHasCapable {
			filtered = append(filtered, entry)
		}
	}

	if !anyCapable {
		return nil, ErrNoToolCapableBackend
	}
	return filtered, nil
}

// LogToolRefusal records one call_log row for a routed-mode request that was
// refused with 422 no_tool_capable_backend before Route was ever invoked
// (see FilterChainForTools / ErrNoToolCapableBackend).
//
// Without this, a refused tools-bearing request produces NO call_log row at
// all — Route's three LogCall sites are all inside the walk this refusal
// short-circuits, so the very question this instrumentation exists to answer
// ("who is sending tools at routed chains") would still be unanswerable for
// the common case, since routed mode refuses every tool-bearing request
// outright (see FilterChainForTools doc). ctx carries the request ID the
// same way Route does (backend.RequestIDFromCtx); model is the caller's
// original model string, recorded so a refused row is attributable the same
// way a routed row's Model field is. No row when store is nil; the log line of
// a chain that gives up is written either way.
func (r *Router) LogToolRefusal(ctx context.Context, chain []string, model string) {
	r.logRefused(chain, backend.RequestIDFromCtx(ctx), true)
	if r.store == nil {
		return
	}
	r.store.LogCall(store.CallLogInput{
		TierAlias:    strings.Join(chain, ","),
		Outcome:      "refused_no_tool_capable_backend",
		ErrorType:    ErrNoToolCapableBackend.Error(),
		Model:        model,
		RequestID:    backend.RequestIDFromCtx(ctx),
		ToolsPresent: true,
	})
}

// BackendIDs returns the IDs of all configured backends.
func (r *Router) BackendIDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.adapters))
	for id := range r.adapters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// StateSnapshot returns a snapshot of a backend's current state.
func (r *Router) StateSnapshot(backendID string) (state.Snapshot, bool) {
	r.mu.RLock()
	bs, ok := r.states[backendID]
	r.mu.RUnlock()
	if !ok {
		return state.Snapshot{}, false
	}
	return bs.Snapshot(), true
}

// AllSnapshots returns snapshots of all backends.
func (r *Router) AllSnapshots() map[string]state.Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make(map[string]state.Snapshot, len(r.states))
	for id, bs := range r.states {
		result[id] = bs.Snapshot()
	}
	return result
}

// Availability reports whether routing may use the backend of snap now, under
// the configured strategy.
func (r *Router) Availability(snap state.Snapshot) Availability {
	return availability(snap, r.cfg.Backends[snap.BackendID], r.cfg.Routing.Strategy, time.Now())
}

// ChainsUsable reports for each configured chain whether routing may use one of
// its backends now, judged on snaps. empty is true when a configured chain
// resolves to no backend at all.
func (r *Router) ChainsUsable(snaps map[string]state.Snapshot) (usable map[string]bool, empty bool) {
	usable = make(map[string]bool, len(r.cfg.Chains))
	for name, chain := range r.cfg.Chains {
		ids := r.chainBackends(chain)
		empty = empty || len(ids) == 0
		usable[name] = slices.ContainsFunc(ids, func(id string) bool {
			return r.Availability(snaps[id]).Usable()
		})
	}
	return usable, empty
}

// chainBackends lists every configured backend of chain once, in chain order.
func (r *Router) chainBackends(chain []string) []string {
	var ids []string
	for _, entry := range chain {
		for _, id := range r.resolveChainEntry(entry) {
			if _, ok := r.states[id]; ok && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// logRefused writes the one line of a chain that gives up: its entries as asked
// for, every backend routing refuses and why, and whether there was none to ask.
// No error text, and nothing of the request but those entries.
func (r *Router) logRefused(chain []string, reqID string, hasTools bool) {
	var refused []string
	ids := r.chainBackends(chain)
	for _, id := range ids {
		if a := r.Availability(r.getState(id).Snapshot()); !a.Usable() {
			refused = append(refused, id+"="+string(a.Reason))
		}
	}
	var note string
	switch {
	case len(ids) == 0:
		note = "chain has no backend"
	case hasTools && len(r.filterToolCapable(ids)) == 0:
		note = "no backend of the chain can carry tools"
	}
	slog.Warn("router: chain gave up", "chain", fmt.Sprintf("%.200q", strings.Join(chain, ",")),
		"refused", strings.Join(refused, " "), "note", note, "request_id", reqID)
}

// ForceReset resets a backend's state to Unknown for re-probing.
func (r *Router) ForceReset(backendID string) error {
	r.mu.RLock()
	bs, ok := r.states[backendID]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown backend: %s", backendID)
	}
	bs.ForceReset()
	if r.store != nil {
		r.store.SaveState(bs.Snapshot())
	}
	return nil
}

// ForceDisable marks a backend offline manually.
func (r *Router) ForceDisable(backendID string) error {
	r.mu.RLock()
	bs, ok := r.states[backendID]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown backend: %s", backendID)
	}
	bs.ForceOffline()
	if r.store != nil {
		r.store.SaveState(bs.Snapshot())
	}
	return nil
}

// ForceEnable is an alias for ForceReset — clears offline state and re-probes.
func (r *Router) ForceEnable(backendID string) error {
	return r.ForceReset(backendID)
}

// ApplyRateLimitEvent updates backend state from an external rate-limit event
// (e.g. a rate_limit_event from the clagentic-console Anthropic SDK).
//
// status must be "warning" or "exhausted":
//   - "warning"   — calls SetRateLimitWarning; soft penalty only, backend stays online.
//   - "exhausted" — calls RecordFailure(ErrTypeQuota, ...); marks backend offline with
//     the provided resetAt as the quota reset time.
//
// limitType is informational and stored in the log message; it does not affect routing.
// resetsAt may be zero when the value is unknown.
func (r *Router) ApplyRateLimitEvent(backendID, limitType, status string, resetsAt time.Time) error {
	r.mu.RLock()
	bs, ok := r.states[backendID]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown backend: %s", backendID)
	}
	switch status {
	case "warning":
		bs.SetRateLimitWarning(limitType, resetsAt)
		slog.Info("rate_limit_event: warning recorded",
			"backend", backendID, "limit_type", limitType, "resets_at", resetsAt)
	case "exhausted":
		change := bs.RecordFailure(
			state.ErrTypeQuota,
			"rate_limit_event: exhausted (limit_type="+limitType+")",
			resetsAt,
			r.cfg.Routing.DegradedFailureThreshold,
			r.cfg.Routing.OfflineFailureThreshold,
		)
		slog.Info("rate_limit_event: exhausted, backend marked offline",
			"backend", backendID, "limit_type", limitType, "resets_at", resetsAt)
		if change.Changed() && r.alertHook != nil {
			r.alertHook(Notification{
				Event:     "quota_exhausted",
				BackendID: backendID,
				Snapshot:  bs.Snapshot(),
			})
		}
	default:
		return fmt.Errorf("unknown status %q: must be warning or exhausted", status)
	}
	if r.store != nil {
		r.store.SaveState(bs.Snapshot())
	}
	return nil
}

// ProbeBackend runs a live test invocation on one backend.
// Used by /doctor to check actual connectivity.
func (r *Router) ProbeBackend(ctx context.Context, backendID string) (latencyMS int64, err error) {
	adapter, ok := r.adapters[backendID]
	if !ok {
		return 0, fmt.Errorf("unknown backend: %s", backendID)
	}
	probeReq := &backend.Request{
		Messages: []backend.Message{
			{Role: "user", Content: "Reply with the single word: ok"},
		},
		MaxTokens: 10,
	}
	start := time.Now()
	resp, err := adapter.Invoke(ctx, probeReq)
	latencyMS = time.Since(start).Milliseconds()
	if err != nil {
		return latencyMS, err
	}
	if resp.Content == "" {
		return latencyMS, fmt.Errorf("empty response from probe")
	}
	return latencyMS, nil
}

// --- internal helpers ---

func (r *Router) resolveChainEntry(entry string) []string {
	// Tier alias from config tiers map
	if tier, ok := r.cfg.Tiers[entry]; ok {
		return tier
	}
	// Direct backend ID
	if _, ok := r.adapters[entry]; ok {
		return []string{entry}
	}
	return nil
}

// filterToolCapable narrows candidates to backends whose adapter declares
// Capabilities().SupportsTools. Called from Route (not just
// FilterChainForTools) so tool-capability is enforced per-candidate, at
// every chain position, including inside a single tier-alias/role-chain
// entry whose candidate set mixes capable and incapable backends — see the
// sticky-through-fallback comment at Route's call site (lr-add405).
func (r *Router) filterToolCapable(candidates []string) []string {
	filtered := make([]string, 0, len(candidates))
	for _, bid := range candidates {
		adp, ok := r.adapters[bid]
		if !ok {
			continue
		}
		if adp.Capabilities().SupportsTools {
			filtered = append(filtered, bid)
		}
	}
	return filtered
}

// nearTieEpsilon is the fractional score difference within which backends are
// considered tied and subject to random selection. 0.05 = within 5% of the best.
const nearTieEpsilon = 0.05

// selectBest scores all candidates and returns the best backend ID and its score.
// When multiple backends fall within nearTieEpsilon of the top score, one is
// chosen uniformly at random — this spreads load and prevents thundering-herd
// routing without masking real score differences. Returns ("", 0) if all score 0.
func (r *Router) selectBest(candidates []string, req *backend.Request) (string, float64) {
	if r.cfg.Routing.Strategy == strategyOrdered {
		// Ordered strategy: return first usable candidate, no scoring
		for _, bid := range candidates {
			if bs, ok := r.states[bid]; ok && r.Availability(bs.Snapshot()).Usable() {
				return bid, 1.0 // score=1.0 sentinel for ordered strategy
			}
		}
		return "", 0
	}

	// Scored strategy: collect scores, then randomly pick among near-ties
	tokensEst := backend.EstimateTokens(req.Messages)
	type scored struct {
		id    string
		score float64
	}
	scores := make([]scored, 0, len(candidates))
	bestScore := 0.0

	for _, bid := range candidates {
		bs, ok := r.states[bid]
		if !ok {
			continue
		}
		cfg, ok := r.cfg.Backends[bid]
		if !ok {
			continue
		}
		s := Score(bs.Snapshot(), cfg, &r.cfg.Routing, tokensEst)
		if s > 0 {
			scores = append(scores, scored{bid, s})
			if s > bestScore {
				bestScore = s
			}
		}
	}
	if bestScore == 0 {
		return "", 0
	}

	// Collect backends within nearTieEpsilon of the best score
	threshold := bestScore * (1.0 - nearTieEpsilon)
	type tiedEntry struct {
		id    string
		score float64
	}
	var tied []tiedEntry
	for _, sc := range scores {
		if sc.score >= threshold {
			tied = append(tied, tiedEntry{sc.id, sc.score})
		}
	}
	if len(tied) == 1 {
		return tied[0].id, tied[0].score
	}
	// Randomly pick among near-ties to spread load
	pick := tied[rand.IntN(len(tied))]
	return pick.id, pick.score
}

func (r *Router) getState(backendID string) *state.BackendState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.states[backendID]
}

func (r *Router) recordSuccess(bid string, resp *backend.Response, latencyMS int64) {
	bs := r.getState(bid)
	if bs == nil {
		return
	}
	bs.RecordSuccess(
		resp.PromptTokensEst, resp.CompletionTokensEst, resp.CostUSD, latencyMS,
		r.cfg.Routing.DegradedFailureThreshold,
		r.cfg.Routing.OfflineFailureThreshold,
	)
	// Harvest rate-limit header data from the response (fields are zero-value when
	// the adapter did not populate them, e.g. CLI adapters).
	if rl := resp.RateLimitInfo; rl.TokensRemainingKnown() || rl.RequestsRemainingKnown() {
		// -1 tells state to keep a window this response did not report.
		tokens, requests := int64(-1), int64(-1)
		if rl.TokensRemainingKnown() {
			tokens = rl.TokensRemaining
		}
		if rl.RequestsRemainingKnown() {
			requests = rl.RequestsRemaining
		}
		bs.UpdateRateLimitFromResponse(tokens, requests, rl.TokensResetAt, rl.RequestsResetAt)
	}
	if r.store != nil {
		r.store.SaveState(bs.Snapshot())
	}
}

// alertQuotaLow fires quota_low when the estimate has just crossed below the
// warning threshold (edge-triggered, once per crossing). Call it where a new
// estimate was written: a short-lived one may be unknown by the next request.
func (r *Router) alertQuotaLow(bid string, bs *state.BackendState) {
	if r.alertHook == nil {
		return
	}
	if fired, _ := bs.TestAndSetQuotaLow(r.cfg.Routing.QuotaWarningThreshold); fired {
		r.alertHook(Notification{
			Event:     "quota_low",
			BackendID: bid,
			Snapshot:  bs.Snapshot(),
		})
	}
}

// recordCacheUsage folds one successful call's cache-token accounting into
// the store's per-(backend,model) aggregate (lr-718af0). No-op when the
// feature is not opted in (CacheMetrics.Enabled) or when there is no store
// to write to — mirrors every other store write in this file: fire-and-
// forget, never blocking or failing the request on a storage error.
//
// resp.CacheUsage nil vs. non-nil is translated to store.CacheUsageInput.
// Reported, preserving the "cannot report" vs. "reported a real zero"
// distinction all the way to the persisted aggregate — see
// backend.CacheUsage's doc and store/cache_usage.go's schema comment for
// why collapsing the two would make the derived hit-rate metric
// misleading.
func (r *Router) recordCacheUsage(ctx context.Context, bid string, resp *backend.Response) {
	if !r.cfg.CacheMetrics.Enabled || r.store == nil {
		return
	}
	bcfg := r.cfg.Backends[bid]
	model := ""
	if bcfg != nil {
		model = bcfg.Model
	}
	in := store.CacheUsageInput{Model: model}
	if resp.CacheUsage != nil {
		in.Reported = true
		in.InputTokens = resp.CacheUsage.InputTokens
		in.CacheReadTokens = resp.CacheUsage.CacheReadTokens
		in.CacheWriteTokens = resp.CacheUsage.CacheWriteTokens
	}
	r.store.RecordCacheUsage(ctx, bid, in)
}

// effectiveRateLimitEvent returns the event that should flow into
// applyRateLimitEvent for one successful invoke.
//
// claude_cli's real rate_limit_event (resp.RateLimitEvent) always wins when
// present — it carries provider-computed utilization, threshold-crossing
// status, and overage fields no header can express, and it is verified
// present on every claude_cli response regardless of quota level (lr-fe3b).
// Only when that is nil do we fall back to synthesizing an event from
// resp.RateLimitInfo (openai_api/anthropic_api header harvest, lr-1f7e/
// lr-c98c) — this keeps the two backend families sharing one quota_snapshots
// table (this task's stated goal) without ever preferring a synthetic,
// lower-fidelity signal over a real one.
func effectiveRateLimitEvent(resp *backend.Response) *backend.RateLimitEvent {
	if resp.RateLimitEvent != nil {
		return resp.RateLimitEvent
	}
	return synthesizeRateLimitEventFromHeaders(resp.RateLimitInfo)
}

// synthesizeRateLimitEventFromHeaders builds a backend.RateLimitEvent from
// provider rate-limit headers (openai_api/anthropic_api), so header-only
// backends can feed the same quota_snapshots table claude_cli's in-band
// rate_limit_event populates (lr-c98c Slice E goal: "single quota_snapshots
// table as the source of truth for all backends").
//
// A window is used only when the provider sent its remaining count (0
// included) and a positive limit: an absent signal must never become a
// utilization of 0.0 or 1.0. An exhausted window wins over one with headroom,
// because the next request is refused by whichever is empty; of two exhausted
// windows the later reset wins. Otherwise the tokens window is preferred,
// matching this repo's token-oriented scoring model (Score/EMA operate on
// token estimates, not request counts).
//
// Returns nil when neither window is usable — the common case for any adapter
// that does not set RateLimitInfo at all (CLI adapters, ollama_http,
// bedrock_api).
func synthesizeRateLimitEventFromHeaders(rl backend.RateLimitInfo) *backend.RateLimitEvent {
	tokens := rl.TokensRemainingKnown() && rl.TokensLimit > 0
	requests := rl.RequestsRemainingKnown() && rl.RequestsLimit > 0
	if tokens && requests {
		tokensOut, requestsOut := rl.TokensRemaining == 0, rl.RequestsRemaining == 0
		if requestsOut && (!tokensOut || resetOrFallback(rl.RequestsResetAt).After(resetOrFallback(rl.TokensResetAt))) {
			tokens = false
		}
	}

	var (
		remaining, limit int64
		resetAt          time.Time
		rateLimitType    string
	)
	switch {
	case tokens:
		remaining, limit, resetAt, rateLimitType = rl.TokensRemaining, rl.TokensLimit, rl.TokensResetAt, "tokens"
	case requests:
		remaining, limit, resetAt, rateLimitType = rl.RequestsRemaining, rl.RequestsLimit, rl.RequestsResetAt, "requests"
	default:
		return nil
	}

	u := 1.0 - (float64(remaining) / float64(limit))
	if u < 0 {
		u = 0
	}

	return &backend.RateLimitEvent{
		Status:        "allowed", // headers carry no threshold-crossing/rejection signal of their own
		RateLimitType: rateLimitType,
		ResetsAt:      resetAt,
		Utilization:   &u,
		RawJSON: fmt.Sprintf(
			`{"source":"header_harvest","remaining":%d,"limit":%d,"rate_limit_type":%q}`,
			remaining, limit, rateLimitType,
		),
	}
}

// exhaustedResetFallback is how long an exhausted header window with no usable
// reset keeps its backend offline.
const exhaustedResetFallback = state.EstimateFallbackTTL

// resetOrFallback returns resetAt, or the fallback time when it is unknown.
func resetOrFallback(resetAt time.Time) time.Time {
	if resetAt.IsZero() {
		return time.Now().Add(exhaustedResetFallback)
	}
	return resetAt
}

// fallbackResetAt returns when backend state should end an exhaustion that was
// synthesized from headers without a usable reset; zero in every other case.
// Without it nothing would bring the backend back, and a reset time left over
// in state would stay in force. It is kept off the event so quota_snapshots
// records only what the provider sent.
func fallbackResetAt(resp *backend.Response, e *backend.RateLimitEvent) time.Time {
	if resp.RateLimitEvent != nil || e == nil || e.Utilization == nil ||
		!e.ResetsAt.IsZero() || !state.UtilizationExhaustsQuota(*e.Utilization) {
		return time.Time{}
	}
	return resetOrFallback(e.ResetsAt)
}

// applyRateLimitEvent persists a quota snapshot to the store, updates
// BackendState quota fields, and logs the event. e is either a real
// claude_cli rate_limit_event or a synthetic event built by
// effectiveRateLimitEvent from openai_api/anthropic_api rate-limit headers
// (lr-c98c Slice E) — both flow through this single path so quota_snapshots
// is one shared history table regardless of which backend family produced
// the data (this task's stated goal). nil (no event, no usable headers) is
// the common case for gemini_cli, codex_cli, and any adapter whose response
// carries neither — a no-op, not an error. A non-zero fallbackReset (see
// fallbackResetAt) is the reset given to backend state only.
func (r *Router) applyRateLimitEvent(ctx context.Context, bid string, e *backend.RateLimitEvent, fallbackReset time.Time) {
	if e == nil {
		return
	}

	// Persist to quota_snapshots table.
	// Translate backend.RateLimitEvent → store.QuotaSnapshotInput to keep
	// store free of backend imports (import graph: store → state only).
	if r.store != nil {
		inp := store.QuotaSnapshotInput{
			Status:                e.Status,
			RateLimitType:         e.RateLimitType,
			Utilization:           e.Utilization,
			SurpassedThreshold:    e.SurpassedThreshold,
			IsUsingOverage:        e.IsUsingOverage,
			OverageStatus:         e.OverageStatus,
			OverageDisabledReason: e.OverageDisabledReason,
			RawJSON:               e.RawJSON,
		}
		if !e.ResetsAt.IsZero() {
			v := e.ResetsAt.Unix()
			inp.ResetsAt = &v
		}
		if e.OverageResetsAt != nil {
			v := e.OverageResetsAt.Unix()
			inp.OverageResetsAt = &v
		}
		if err := r.store.InsertQuotaSnapshot(ctx, bid, inp); err != nil {
			// Already logged by the store; don't block routing on storage errors.
			_ = err
		}
	}

	// Update in-memory state.
	bs := r.getState(bid)
	if bs == nil {
		return
	}

	// Build the quota snapshot for the /v1/capacity endpoint.
	snap := &state.QuotaSnapshot{
		Status:        e.Status,
		RateLimitType: e.RateLimitType,
		Utilization:   e.Utilization,
		ResetsAt:      e.ResetsAt,
		ObservedAt:    time.Now().UTC(),
	}

	stateResetsAt := e.ResetsAt
	if !fallbackReset.IsZero() {
		stateResetsAt = fallbackReset
	}
	bs.UpdateFromRateLimitEvent(state.RateLimitEventData{
		Status:            e.Status,
		RateLimitType:     e.RateLimitType,
		ResetsAt:          stateResetsAt,
		Utilization:       e.Utilization,
		LastQuotaSnapshot: snap,
	})
	r.alertQuotaLow(bid, bs)

	utilizationLog := "below-threshold"
	if e.Utilization != nil {
		utilizationLog = fmt.Sprintf("%.4f", *e.Utilization)
	}
	slog.Info("rate_limit_event",
		"backend_id", bid,
		"rate_limit_type", e.RateLimitType,
		"status", e.Status,
		"utilization", utilizationLog,
		"resets_at", e.ResetsAt,
	)

	// Notify the quota prober (if any) so it resets its idle timer.
	// This prevents a probe from firing when organic data just arrived.
	if p, ok := r.quotaProbers[bid]; ok {
		p.NotifyEvent()
	}
}

func (r *Router) recordFailure(bid string, errType state.ErrorType, errRaw string, resetAt time.Time, latencyMS int64) state.StatusChange {
	bs := r.getState(bid)
	if bs == nil {
		return state.StatusChange{}
	}
	change := bs.RecordFailure(errType, errRaw,
		resetAt,
		r.cfg.Routing.DegradedFailureThreshold,
		r.cfg.Routing.OfflineFailureThreshold,
	)
	if r.store != nil {
		r.store.SaveState(bs.Snapshot())
	}
	return change
}

// stateChangeEvent maps a status transition to a named alert event.
// When transitioning to OFFLINE, the error type determines whether it is a
// quota exhaustion, auth failure, or generic backend_offline event.
func stateChangeEvent(to state.Status, errType state.ErrorType) string {
	switch to {
	case state.StatusOffline:
		switch errType {
		case state.ErrTypeQuota:
			return "quota_exhausted"
		case state.ErrTypeAuth:
			return "auth_failure"
		}
		return "backend_offline"
	case state.StatusDegraded:
		return "backend_degraded"
	case state.StatusHealthy, state.StatusRecovering:
		return "backend_recovered"
	default:
		return "backend_status_change"
	}
}

// backgroundLoop runs health probing, rate window updates, and usage polling.
func (r *Router) backgroundLoop() {
	defer r.wg.Done()

	// Start usage pollers, local pollers, and quota probers with a context tied to stopCh.
	pollerCtx, pollerCancel := context.WithCancel(context.Background())
	defer pollerCancel()
	defer r.stopQuotaProbers()

	for _, p := range r.usagePollers {
		p.Start(pollerCtx)
	}
	for _, p := range r.localPollers {
		go p.Start(pollerCtx)
	}
	r.startQuotaProbers(pollerCtx)

	probeTicker := time.NewTicker(time.Duration(r.cfg.Routing.HealthProbeIntervalSeconds) * time.Second)
	flushTicker := time.NewTicker(30 * time.Second)
	defer probeTicker.Stop()
	defer flushTicker.Stop()

	for {
		select {
		case <-r.stopCh:
			return

		case <-probeTicker.C:
			r.passiveProbe()
			if r.cfg.Routing.ActiveProbeEnabled {
				r.activeProbe()
			}
			if r.cfg.Routing.OfflineRecoveryProbeInterval() > 0 {
				r.offlineRecoveryProbe()
			}

		case <-flushTicker.C:
			r.flushRateWindows()
			if r.store != nil {
				r.flushStatesToStore()
			}
		}
	}
}

// passiveProbe checks if any offline backends should transition to recovering.
func (r *Router) passiveProbe() {
	r.mu.RLock()
	ids := make([]string, 0, len(r.states))
	for id := range r.states {
		ids = append(ids, id)
	}
	r.mu.RUnlock()

	for _, id := range ids {
		bs := r.getState(id)
		if bs == nil {
			continue
		}
		if bs.TryRecover() {
			slog.Info("router: backend transitioned to recovering", "backend", id)
			if r.store != nil {
				r.store.SaveState(bs.Snapshot())
			}
		}
	}
}

// activeProbe runs live probe calls against RECOVERING and (optionally) DEGRADED
// backends to confirm they are usable before routing real traffic to them.
// Only called when active_probe_enabled = true.
func (r *Router) activeProbe() {
	r.mu.RLock()
	ids := make([]string, 0, len(r.states))
	for id := range r.states {
		ids = append(ids, id)
	}
	r.mu.RUnlock()

	for _, id := range ids {
		bs := r.getState(id)
		if bs == nil {
			continue
		}
		snap := bs.Snapshot()
		// Only probe RECOVERING (mandatory) and DEGRADED (opt-in via active_probe_enabled).
		if snap.Status != state.StatusRecovering && snap.Status != state.StatusDegraded {
			continue
		}

		slog.Debug("router: active probe starting", "backend", id, "status", snap.Status)
		probeTimeout := time.Duration(r.cfg.Routing.ActiveProbeTimeoutSeconds) * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		latencyMS, err := r.ProbeBackend(ctx, id)
		cancel()

		if err == nil {
			slog.Info("router: active probe succeeded", "backend", id, "latency_ms", latencyMS)
			// Synthesize a zero-token success to drive the state machine forward.
			bs.RecordSuccess(0, 0, 0, latencyMS,
				r.cfg.Routing.DegradedFailureThreshold,
				r.cfg.Routing.OfflineFailureThreshold,
			)
			if r.store != nil {
				r.store.SaveState(bs.Snapshot())
			}
		} else {
			slog.Warn("router: active probe failed", "backend", id, "err", err)
		}
	}
}

// offlineRecoveryProbe runs bounded recovery probes against OFFLINE backends
// that have been stuck offline without a known quota/rate-limit reset time.
//
// Motivation: TryRecover() (called by passiveProbe) only transitions OFFLINE
// backends that carry a future QuotaResetAt or RateLimitResetAt. Backends that
// tripped OFFLINE due to auth failures, not-found errors, or soft-failure
// cascades carry no such reset time and would stay offline indefinitely without
// organic traffic to test them. This probe fills that gap.
//
// Gating rule: skip any backend whose quota or rate-limit reset time is still
// in the future — those are already owned by TryRecover and must not be forced
// back into rotation prematurely (QuotaResetAt/RateLimitResetAt are contract
// times, not suggestions).
//
// Rate: at most one probe per backend per OfflineRecoveryProbeIntervalSeconds.
// On success: transition to RECOVERING via a synthesized zero-token success
// (mirrors activeProbe) and persist via store. On failure: log a warning and
// record the attempt timestamp so the interval gate prevents hammering.
func (r *Router) offlineRecoveryProbe() {
	intervalSeconds := r.cfg.Routing.OfflineRecoveryProbeInterval()
	if intervalSeconds <= 0 {
		return
	}

	r.mu.RLock()
	ids := make([]string, 0, len(r.states))
	for id := range r.states {
		ids = append(ids, id)
	}
	r.mu.RUnlock()

	for _, id := range ids {
		bs := r.getState(id)
		if bs == nil {
			continue
		}

		snap := bs.Snapshot()
		if snap.Disabled || snap.Status != state.StatusOffline {
			continue
		}

		// Skip backends where TryRecover already owns recovery via a pending
		// quota or rate-limit reset time. Probing them early would bypass the
		// provider's back-off window.
		if bs.HasPendingReset() {
			continue
		}

		// Skip backends offline due to a locally misconfigured model
		// identifier (lr-2f35bd, B5): sticky by design — no probe interval
		// makes an invalid model name valid, so this is not "pending a
		// reset" (HasPendingReset above is quota/rate-limit-specific and
		// would not catch this) but the same "do not re-probe" contract
		// applies. An operator fixes router.yaml and then restarts, which
		// gives the backend one request, or calls POST /backends/{id}/reset,
		// so this skip does not need its own recovery path here.
		if snap.LastErrorType == state.ErrTypeModelConfig {
			continue
		}

		// Gate: only probe once per interval.
		if !bs.RecoveryProbeDue(intervalSeconds) {
			continue
		}

		slog.Info("router: offline recovery probe starting", "backend", id,
			"last_error_type", snap.LastErrorType,
			"offline_since", snap.LastFailureAt,
		)

		probeTimeout := time.Duration(r.cfg.Routing.ActiveProbeTimeoutSeconds) * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		latencyMS, err := r.ProbeBackend(ctx, id)
		cancel()

		// Always record the probe timestamp to gate the next attempt, regardless
		// of outcome. This prevents a broken backend from being hammered every tick.
		bs.MarkRecoveryProbed()

		if err == nil {
			slog.Info("router: offline recovery probe succeeded", "backend", id,
				"latency_ms", latencyMS,
			)
			// Synthesize a zero-token success to advance OFFLINE → RECOVERING.
			// (A second success from RECOVERING → HEALTHY via RecordSuccess.)
			bs.RecordSuccess(0, 0, 0, latencyMS,
				r.cfg.Routing.DegradedFailureThreshold,
				r.cfg.Routing.OfflineFailureThreshold,
			)
			if r.store != nil {
				r.store.SaveState(bs.Snapshot())
			}
		} else {
			slog.Warn("router: offline recovery probe failed", "backend", id, "err", err)
			// LastRecoveryProbeAt is in-memory/ephemeral — it is not part of the
			// SQLite schema and SaveState does not write it. The gate therefore
			// resets to zero on daemon restart (a missed probe window at restart
			// is harmless). No store write is needed here: the state/status has
			// not changed and nothing durable has been updated.
		}
	}
}

// flushRateWindows resets expired rate windows for all backends.
func (r *Router) flushRateWindows() {
	r.mu.RLock()
	ids := make([]string, 0, len(r.states))
	for id := range r.states {
		ids = append(ids, id)
	}
	r.mu.RUnlock()

	for _, id := range ids {
		cfg, ok := r.cfg.Backends[id]
		if !ok {
			continue
		}
		bs := r.getState(id)
		if bs != nil {
			bs.UpdateRateWindow(cfg.RateWindowSeconds)
		}
	}
}

// flushStatesToStore persists all backend states to SQLite.
func (r *Router) flushStatesToStore() {
	snaps := r.AllSnapshots()
	for _, snap := range snaps {
		r.store.SaveState(snap)
	}
}
