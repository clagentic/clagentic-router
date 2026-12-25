// internal/state/state_exhaustion_test.go — the rule that an exhausted backend
// is offline until the exhaustion is cleared, whatever order two replies end in.
package state

import (
	"testing"
	"time"
)

// shiftQuotaReset moves the stored quota reset d into the past, standing in for
// d of wall clock.
func shiftQuotaReset(bs *BackendState, d time.Duration) {
	snap := bs.Snapshot()
	snap.QuotaResetAt = snap.QuotaResetAt.Add(-d)
	bs.RestoreFromSnapshot(snap)
}

func TestExhaustionAgainstASecondReply(t *testing.T) {
	const untilReset = time.Minute

	// Each reply makes the calls the router makes for it.
	exhaust := func(bs *BackendState) {
		bs.RecordSuccess(1, 1, 0, 1, 3, 6)
		bs.SetQuotaFromUsage(0, 1000, time.Now().Add(untilReset))
	}
	replies := []struct {
		name     string
		headroom bool
		apply    func(*BackendState)
	}{
		{name: "success without headers", apply: func(bs *BackendState) { bs.RecordSuccess(1, 1, 0, 1, 3, 6) }},
		{name: "success with headroom", headroom: true, apply: func(bs *BackendState) {
			bs.RecordSuccess(1, 1, 0, 1, 3, 6)
			bs.SetQuotaFromUsage(500, 1000, time.Time{})
		}},
		{name: "success reporting 0", apply: exhaust},
		{name: "soft failures to the degraded threshold", apply: func(bs *BackendState) {
			for range 3 {
				bs.RecordFailure(ErrTypeNetwork, "x", time.Time{}, 3, 6)
			}
		}},
		{name: "rate-limit failure", apply: func(bs *BackendState) {
			bs.RecordFailure(ErrTypeRateLimit, "x", time.Now().Add(-time.Second), 3, 6)
		}},
	}

	for _, reply := range replies {
		for _, exhaustionFirst := range []bool{true, false} {
			name, steps := reply.name+" then exhaustion", []func(*BackendState){reply.apply, exhaust}
			if exhaustionFirst {
				name, steps = "exhaustion then "+reply.name, []func(*BackendState){exhaust, reply.apply}
			}
			t.Run(name, func(t *testing.T) {
				bs := New("b")
				exhausted := false
				for i, step := range steps {
					step(bs)
					snap := bs.Snapshot()
					exhausted = snap.QuotaExhausted
					if exhausted != (snap.Status == StatusOffline) {
						t.Fatalf("step %d: exhausted = %v, status = %s", i, exhausted, snap.Status)
					}
				}

				bs.TryRecover()
				wantRefused := !(reply.headroom && exhaustionFirst)
				if snap := bs.Snapshot(); snap.QuotaExhausted != wantRefused || (snap.Status == StatusOffline) != wantRefused {
					t.Fatalf("before the reset: exhausted = %v, status = %s, want refused = %v",
						snap.QuotaExhausted, snap.Status, wantRefused)
				}

				shiftQuotaReset(bs, untilReset)
				bs.TryRecover()
				if snap := bs.Snapshot(); snap.QuotaExhausted || snap.Status == StatusOffline {
					t.Fatalf("after the reset: exhausted = %v, status = %s", snap.QuotaExhausted, snap.Status)
				}
			})
		}
	}
}

func TestExhaustionEndsOnlyOnItsOwnTerms(t *testing.T) {
	ahead := func() time.Time { return time.Now().Add(time.Hour) }
	restore := func(status Status) func(*BackendState) {
		return func(bs *BackendState) {
			bs.RestoreFromSnapshot(Snapshot{Status: status, QuotaExhausted: true, QuotaResetAt: ahead()})
		}
	}

	cases := []struct {
		name          string
		apply         func(*BackendState)
		wantStatus    Status
		wantExhausted bool
	}{
		{name: "probe success, no reset", wantStatus: StatusRecovering, apply: func(bs *BackendState) {
			bs.RecordFailure(ErrTypeQuota, "x", time.Time{}, 3, 6)
			bs.RecordSuccess(0, 0, 0, 1, 3, 6)
		}},
		{name: "probe success, reset passed", wantStatus: StatusRecovering, apply: func(bs *BackendState) {
			bs.RecordFailure(ErrTypeQuota, "x", time.Now().Add(-time.Second), 3, 6)
			bs.RecordSuccess(0, 0, 0, 1, 3, 6)
		}},
		{name: "passed rate-limit reset, quota reset ahead", wantStatus: StatusOffline, wantExhausted: true,
			apply: func(bs *BackendState) {
				bs.RecordFailure(ErrTypeRateLimit, "x", time.Now().Add(-time.Second), 3, 6)
				bs.RecordFailure(ErrTypeQuota, "x", ahead(), 3, 6)
			}},
		{name: "restored as recovering", wantStatus: StatusOffline, wantExhausted: true, apply: restore(StatusRecovering)},
		{name: "restored as degraded", wantStatus: StatusOffline, wantExhausted: true, apply: restore(StatusDegraded)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bs := New("b")
			tc.apply(bs)
			bs.TryRecover()

			snap := bs.Snapshot()
			if snap.Status != tc.wantStatus || snap.QuotaExhausted != tc.wantExhausted {
				t.Fatalf("status = %s, exhausted = %v", snap.Status, snap.QuotaExhausted)
			}
			if !snap.QuotaExhausted && snap.QuotaTokensRemaining == 0 {
				t.Fatal("cleared exhaustion left 0 tokens remaining, which the scorer refuses")
			}
		})
	}
}
