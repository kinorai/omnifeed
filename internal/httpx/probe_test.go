package httpx

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// stopped reports whether no probe goroutine runs.
func (p *RecoveryProbe) stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.running
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// The probe keeps pinging a dead backend, calls up once when it answers, and
// then its goroutine ends. A second Start while it runs adds no goroutine.
func TestRecoveryProbeCallsUpOnceTheBackendAnswers(t *testing.T) {
	var p RecoveryProbe
	var pings, ups atomic.Int32
	ping := func(context.Context) error {
		if pings.Add(1) < 3 {
			return errors.New("connection refused")
		}
		return nil
	}
	up := func() { ups.Add(1) }

	p.Start(time.Millisecond, ping, up)
	p.Start(time.Millisecond, ping, up)
	waitFor(t, "the probe to stop", func() bool { return ups.Load() == 1 && p.stopped() })
	if got := pings.Load(); got != 3 {
		t.Fatalf("pings = %d, want 3 (two failures, one success, one goroutine)", got)
	}
}

// Shutdown closes the client: the probe stops without calling up, so it never
// outlives the process's Redis client.
func TestRecoveryProbeStopsWhenTheBackendIsClosed(t *testing.T) {
	var p RecoveryProbe
	var ups atomic.Int32
	p.Start(time.Millisecond, func(context.Context) error { return ErrBackendClosed }, func() { ups.Add(1) })
	waitFor(t, "the probe to stop", p.stopped)
	if ups.Load() != 0 {
		t.Fatal("up was called for a closed backend")
	}
}

// pingStub is a primary that also answers Ping, so the FallbackLimiter probes it.
type pingStub struct {
	stubLimiter
	pingErr  atomic.Pointer[error]
	answered bool // the failure was an error reply, not a dead backend
}

func (s *pingStub) Unreachable(error) bool { return !s.answered }

func (s *pingStub) Ping(context.Context) error {
	if e := s.pingErr.Load(); e != nil {
		return *e
	}
	return nil
}

// With a Pinger primary the circuit closes on the probe alone, with no acquire.
func TestFallbackLimiterProbesWithoutTraffic(t *testing.T) {
	primary := &pingStub{name: "primary", err: ErrLimiterUnavailable}
	down := errors.New("connection refused")
	primary.pingErr.Store(&down)
	var events atomic.Int32 // +1 per down, +10 per up
	f := &FallbackLimiter{
		Primary:  primary,
		Fallback: &stubLimiter{name: "fallback"},
		Cooldown: time.Millisecond,
		OnDegraded: func(d bool) {
			if d {
				events.Add(1)
			} else {
				events.Add(10)
			}
		},
	}
	if _, err := f.Acquire(context.Background(), "crawl4ai", "https://example.com/"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if events.Load() != 1 {
		t.Fatalf("events = %d, want only the down event while Ping fails", events.Load())
	}
	primary.pingErr.Store(nil)
	waitFor(t, "the circuit to close", func() bool { return events.Load() == 11 && f.probe.stopped() })
	if !f.primaryReady() {
		t.Fatal("the circuit is still open after the probe succeeded")
	}
}

// A backend that answered with an error (an ACL refusal, a full memory) also
// answers PING, so a PING cannot prove it is fixed: no probe starts, and the
// circuit stays open until a real acquire succeeds.
func TestFallbackLimiterDoesNotProbeAnAnsweredError(t *testing.T) {
	primary := &pingStub{name: "primary", err: ErrLimiterUnavailable, answered: true}
	var ups atomic.Int32
	f := &FallbackLimiter{
		Primary:  primary,
		Fallback: &stubLimiter{name: "fallback"},
		Cooldown: time.Millisecond,
		OnDegraded: func(d bool) {
			if !d {
				ups.Add(1)
			}
		},
	}
	if _, err := f.Acquire(context.Background(), "crawl4ai", "https://example.com/"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if ups.Load() != 0 || !f.probe.stopped() {
		t.Fatalf("ups = %d, probe stopped = %v: a PING closed a circuit an error reply opened", ups.Load(), f.probe.stopped())
	}
}
