package httpx

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrBackendClosed is what a Pinger returns once its client was closed, which
// happens on shutdown. A RecoveryProbe that gets it stops for good.
var ErrBackendClosed = errors.New("backend client closed")

// Pinger is a backend that can be checked without doing any real work.
// redislimit.Limiter and the Reddit chain's redisstate.Store implement it.
type Pinger interface {
	Ping(ctx context.Context) error
	// Unreachable reports whether err, the failure that opened the circuit,
	// means the backend did not answer at all. Only then does a Ping that
	// succeeds prove it is back: a backend that answered with an error (an
	// ACL refusal, a full memory, a broken script) answers PING too, and the
	// circuit must stay open until a real operation succeeds.
	Unreachable(err error) bool
}

// RecoveryProbe ends an open circuit when nothing else will. A fail-open
// circuit re-tries its backend only when a request comes, so with no traffic
// (at night) it stays open long after the backend is back: on 2026-12-07 an
// 11 s Redis restart left the degraded gauge at 1 for 8.5 h. The probe pings
// the backend on the cooldown timer while the circuit is open instead.
//
// The zero value is ready to use.
type RecoveryProbe struct {
	mu      sync.Mutex
	running bool
}

// Start pings every interval, in one goroutine, until ping succeeds, then
// calls up and stops. It also stops when ping returns ErrBackendClosed, so
// closing the client on shutdown ends it. Each ping gets interval as its
// deadline. A call while a probe runs does nothing. The cost is one ping per
// interval while the backend is down.
func (p *RecoveryProbe) Start(interval time.Duration, ping func(context.Context) error, up func()) {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.mu.Unlock()

	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for range t.C {
			ctx, cancel := context.WithTimeout(context.Background(), interval)
			err := ping(ctx)
			cancel()
			if err != nil && !errors.Is(err, ErrBackendClosed) {
				continue
			}
			// Cleared before up runs: a circuit that opens again right after
			// must be able to start a new probe.
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
			if err == nil {
				up()
			}
			return
		}
	}()
}
