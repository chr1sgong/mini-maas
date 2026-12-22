package proxy

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCircuitBreakerStateTransitions(t *testing.T) {
	now := time.Unix(1000, 0)
	cb := NewCircuitBreakerWithClock(CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 3,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   2,
	}, func() time.Time { return now })

	ep := "10.0.0.1:8000"
	if !cb.CanTry(ep) || cb.State(ep) != StateClosed {
		t.Fatalf("initial state = %s, want closed", cb.State(ep))
	}

	// 2 failures -> still Closed; 1 success resets streak.
	for range 2 {
		l, ok := cb.Acquire(ep)
		if !ok {
			t.Fatal("expected acquire in closed state")
		}
		l.Finish(OutcomeFailure)
	}
	if cb.State(ep) != StateClosed {
		t.Fatalf("state after 2 failures = %s, want closed", cb.State(ep))
	}
	l, _ := cb.Acquire(ep)
	l.Finish(OutcomeSuccess)

	// 3 consecutive failures -> Open.
	for range 3 {
		l, ok := cb.Acquire(ep)
		if !ok {
			t.Fatal("expected acquire before trip")
		}
		l.Finish(OutcomeFailure)
	}
	if cb.State(ep) != StateOpen || cb.CanTry(ep) {
		t.Fatalf("expected open and non-callable after 3 failures, state=%s canTry=%v", cb.State(ep), cb.CanTry(ep))
	}
	if _, ok := cb.Acquire(ep); ok {
		t.Fatal("expected Acquire to reject while Open before timeout")
	}

	// Advance past OpenTimeout: CanTry becomes true WITHOUT consuming probe slot.
	now = now.Add(10 * time.Second)
	if !cb.CanTry(ep) {
		t.Fatal("expected CanTry=true after open timeout")
	}
	if cb.State(ep) != StateOpen {
		t.Fatalf("CanTry must not mutate state, got %s", cb.State(ep))
	}

	// Acquire transitions Open -> HalfOpen and reserves the single probe slot.
	probe1, ok := cb.Acquire(ep)
	if !ok || cb.State(ep) != StateHalfOpen {
		t.Fatalf("expected HalfOpen after first Acquire, ok=%v state=%s", ok, cb.State(ep))
	}
	if cb.CanTry(ep) {
		t.Fatal("expected CanTry=false while single HalfOpen probe is in flight")
	}
	if _, ok := cb.Acquire(ep); ok {
		t.Fatal("expected second concurrent Acquire in HalfOpen to fail")
	}

	// Probe fails -> immediately re-opens and resets openUntil.
	probe1.Finish(OutcomeFailure)
	if cb.State(ep) != StateOpen || cb.CanTry(ep) {
		t.Fatalf("expected Open after failed probe, state=%s canTry=%v", cb.State(ep), cb.CanTry(ep))
	}

	// Advance again -> HalfOpen requires 2 successes to close.
	now = now.Add(10 * time.Second)
	p1, ok := cb.Acquire(ep)
	if !ok {
		t.Fatal("expected Acquire after second cooldown")
	}
	p1.Finish(OutcomeSuccess)
	if cb.State(ep) != StateHalfOpen {
		t.Fatalf("expected HalfOpen after 1/2 successes, got %s", cb.State(ep))
	}

	// Neutral outcome (e.g. client cancel or 4xx) releases probe slot without closing or opening.
	pNeutral, ok := cb.Acquire(ep)
	if !ok {
		t.Fatal("expected Acquire for neutral probe")
	}
	pNeutral.Finish(OutcomeNeutral)
	if cb.State(ep) != StateHalfOpen || !cb.CanTry(ep) {
		t.Fatalf("expected HalfOpen + callable after neutral release, state=%s canTry=%v", cb.State(ep), cb.CanTry(ep))
	}

	// Second success closes the breaker.
	p2, ok := cb.Acquire(ep)
	if !ok {
		t.Fatal("expected Acquire for 2nd success probe")
	}
	p2.Finish(OutcomeSuccess)
	if cb.State(ep) != StateClosed {
		t.Fatalf("expected Closed after 2/2 successes, got %s", cb.State(ep))
	}
}

func TestCircuitBreakerHalfOpenConcurrencyOnlyAdmitsMaxProbes(t *testing.T) {
	now := time.Unix(2000, 0)
	cb := NewCircuitBreakerWithClock(CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         5 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	}, func() time.Time { return now })

	ep := "10.0.0.2:8000"
	l, _ := cb.Acquire(ep)
	l.Finish(OutcomeFailure)
	now = now.Add(5 * time.Second)

	const workers = 32
	var acquired atomic.Int32
	var wg sync.WaitGroup
	leases := make(chan *BreakerLease, workers)

	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if lease, ok := cb.Acquire(ep); ok {
				acquired.Add(1)
				leases <- lease
			}
		}()
	}
	close(start)
	wg.Wait()
	close(leases)

	if got := acquired.Load(); got != 1 {
		t.Fatalf("acquired half-open probes = %d, want exactly 1", got)
	}
	for lease := range leases {
		lease.Finish(OutcomeSuccess)
	}
	if cb.State(ep) != StateClosed {
		t.Fatalf("state after probe success = %s, want closed", cb.State(ep))
	}
}

func TestCircuitBreakerPruneAndSnapshot(t *testing.T) {
	cb := NewCircuitBreaker(CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})

	cb.Prune(map[string]struct{}{
		"ep-a": {},
		"ep-b": {},
	})
	l, _ := cb.Acquire("ep-a")
	l.Finish(OutcomeFailure)

	snap := cb.Snapshot()
	if snap["ep-a"] != int(StateOpen) || snap["ep-b"] != int(StateClosed) {
		t.Fatalf("unexpected snapshot: %v", snap)
	}

	// Remove ep-a from active endpoints -> pruned from snapshot.
	cb.Prune(map[string]struct{}{"ep-b": {}})
	snap = cb.Snapshot()
	if _, exists := snap["ep-a"]; exists {
		t.Fatalf("expected stale ep-a to be pruned, got %v", snap)
	}
	if snap["ep-b"] != int(StateClosed) {
		t.Fatalf("expected active ep-b=closed, got %v", snap)
	}
}
