// Package redislimit paces outbound requests with the pacing state held in
// Redis, so every replica of a deployment counts against one limit instead of
// one limit each. It implements httpx.Limiter and mirrors *httpx.DomainLimiter:
// the minimum delay is measured from the previous request's COMPLETION, the
// rolling-window quota keeps the admission instants still inside the window
// (not a token bucket, so a burst cannot be spent all at once), and a nonzero
// wait carries jitter.
//
// A caller that abandons its wait books nothing at all, so cancellation needs
// no cleanup — the price is that cross-pod queueing is jittered retry rather
// than the local limiter's future-booked FIFO order.
//
// The divergence MinDelay buys depends on ClusterConcurrency.
//
// With ClusterConcurrency 0 (the default) the acquire script sets the
// next-allowed-at at admission and release bumps it again from completion, so
// with MinDelay > 0 admissions to one host are strictly serialized across the
// whole cluster: same-host concurrency collapses to 1 however many MaxConcurrent
// slots each pod holds. That is politer than the in-process limiter's N
// concurrent requests, and slower — deliberate for a politeness control, and
// crash-safe, since a pod that dies mid-request leaves correct spacing behind.
//
// With ClusterConcurrency > 0 that serialization is the thing being escaped, and
// the two controls split apart. MinDelay then spaces SENDS: the acquire script
// still books next-allowed-at at admission, but release no longer bumps it, so
// admissions leave MinDelay apart while up to N requests run at once. The N
// itself moves into Redis as a ZSET of leases scored by deadline, which is the
// TTL-lease machinery the per-pod semaphore existed to avoid. It needs no
// heartbeat: a lease is purged when its deadline passes, so a pod that dies
// mid-request returns its slot at LeaseTTL instead of never. Set LeaseTTL from
// the caller's own request timeout — too short frees a slot a live request still
// holds, too long strands one after a crash.
//
// Choose by what the upstream punishes. Serialized spacing suits an upstream
// that counts gaps between hits. A cap with spaced sends suits one that counts
// requests in a window, which is what search engines do, and it is the only mode
// that turns N replicas into N times the throughput.
//
// Both scripts take the clock from Redis' TIME rather than from the pod. That
// was gated on a question about the test double: redis.call('TIME') inside
// miniredis' EVAL does honour miniredis.SetTime (verified), so tests drive the
// same server-clock path production uses. Note that miniredis.FastForward
// expires keys WITHOUT moving that clock, so a test that advances time must
// call both.
//
// Redis is never allowed to break retrieval: every backend failure comes back
// wrapped in httpx.ErrLimiterUnavailable for *httpx.FallbackLimiter to absorb.
package redislimit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kinorai/omnifeed/internal/httpx"
	"github.com/redis/go-redis/v9"
)

// keyTTLSlack pads every key's TTL past the instant it stops being needed, so
// no reader can lose a key that still constrains it to a rounding error or a
// slow round-trip.
const keyTTLSlack = 5 * time.Second

// releaseCeiling bounds the release script's own context. The real per-operation
// budget is the client's Dial/Read/WriteTimeout (set at wiring time); this only
// stops a release from pinning a goroutine forever if the client was built
// without one.
const releaseCeiling = 10 * time.Second

// defaultLeaseTTL bounds how long a crashed pod can strand an in-flight slot.
// One minute is longer than any search and shorter than an operator's patience.
const defaultLeaseTTL = 60 * time.Second

// defaultConcurrencyRetry is the poll interval when the in-flight cap is full.
// Slots free on release, which the script cannot foresee, so this trades a few
// wasted EVALSHAs for low queueing latency.
const defaultConcurrencyRetry = 50 * time.Millisecond

// maxJitter bounds the random extra sleep of a waiter in completion-spaced mode.
const maxJitter = 500 * time.Millisecond

// maxSpacedJitter is the same bound in send-spaced mode (ClusterConcurrency
// above 0), where every opening is followed by a queue of waiters and the extra
// sleep adds to each gap. Unlike the in-process limiter's it is not zero:
// waiters here race for the opening instead of holding a booked place, and
// without jitter the pod with the shortest round trip to Redis wins every race
// while the other pods starve. Keep it several times the difference between two
// pods' round trips: close to that difference, the far pod still loses nearly
// every race.
const maxSpacedJitter = 25 * time.Millisecond

// Config describes one limiter scope. Scope separates the key spaces of
// limiters that share a Redis instance ("domain" for crawling, "searxng" for
// queries), so a crawl and a search never consume each other's quota.
type Config struct {
	// Client is a UniversalClient rather than *redis.Client so a deployment can
	// point the same wiring at a standalone, sentinel or cluster Redis. This
	// package only needs EVALSHA, which every variant serves.
	Client redis.UniversalClient

	Scope  string // key-space separator, e.g. "domain" or "searxng"
	Prefix string // key namespace, e.g. "omnifeed:ratelimit"

	MaxConcurrent int           // per-pod, see the package doc
	MinDelay      time.Duration // minimum gap between completion and next send
	Quota         int           // 0 disables the rolling-window cap
	Window        time.Duration // width of that window

	// ClusterConcurrency caps requests in flight to one host across every
	// replica. 0 keeps the pre-cap behaviour: no lease bookkeeping, and MinDelay
	// serializes admissions cluster-wide. Above 0 it becomes the authoritative
	// bound and MinDelay spaces sends instead of gaps. See the package doc.
	//
	// It also raises the per-pod semaphore when MaxConcurrent is smaller, since
	// a pod that admits fewer than the cluster allows would bottleneck the cap
	// and make it look broken.
	ClusterConcurrency int

	// LeaseTTL is how long one in-flight slot stays booked without a release.
	// Only read when ClusterConcurrency > 0. It is a crash-recovery bound, not a
	// request timeout: the request's own ctx already bounds the happy path.
	// Defaults to defaultLeaseTTL.
	LeaseTTL time.Duration

	// ConcurrencyRetry is how long a caller waits before re-attempting when the
	// in-flight cap is full. Only read when ClusterConcurrency > 0. Short,
	// because a slot frees on release and the script cannot predict when.
	// Defaults to defaultConcurrencyRetry.
	ConcurrencyRetry time.Duration
}

// Limiter admits outbound requests against state shared through Redis.
type Limiter struct {
	cfg       Config
	sems      sync.Map     // host → *hostSem
	lastSweep atomic.Int64 // unix nanos of the last idle-semaphore sweep

	// nonce keeps two admissions in the same millisecond distinct as ZSET
	// members. The random prefix is what makes it unique across replicas.
	noncePrefix string
	nonceSeq    atomic.Uint64

	// OnWait, when non-nil, is called on every Acquire exit that made a pacing
	// decision, with the engine that waited, the outcome ("acquired",
	// "canceled" when the caller's ctx died, or "budget_exceeded" when the wait
	// Redis asked for was longer than the caller's remaining deadline) and the
	// time spent blocked. Same contract as DomainLimiter.OnWait. A backend failure deliberately emits
	// NOTHING: FallbackLimiter immediately re-runs the acquire on the in-process
	// limiter, which observes the whole wait itself, and a second observation
	// here would double-count every acquire made while Redis is down. Set once
	// at wiring time.
	OnWait func(engine, outcome string, waited time.Duration)

	// OnError, when non-nil, is called on every backend failure with the
	// operation that failed ("acquire", "release" or "penalize"). Release and
	// penalize failures reach the caller no other way. Set once at wiring time.
	OnError func(op string)

	// OnErrorDetail, when non-nil, is called alongside OnError with the error
	// itself. OnError carries only the op, which makes a rising release-failure
	// counter undiagnosable: the operation is fire-and-forget, so the error
	// reaches nothing else. Wire this to a logger. Set once at wiring time.
	OnErrorDetail func(op string, err error)
}

var _ httpx.Limiter = (*Limiter)(nil)

// New returns a limiter for one scope. Per-operation timeouts are NOT this
// package's business: they belong to the redis client's options, set once at
// wiring time. An Acquire legitimately sleeps for minutes between attempts, so
// there is no timeout this package could impose that would not be wrong.
func New(cfg Config) *Limiter {
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if cfg.ConcurrencyRetry <= 0 {
		cfg.ConcurrencyRetry = defaultConcurrencyRetry
	}
	return &Limiter{cfg: cfg, noncePrefix: noncePrefix()}
}

// Acquire blocks until Redis admits this request, or until ctx is done. The
// returned release func must be called when the request finishes: it is what
// starts the minimum delay for the next one. When ctx carries a deadline and
// the wait Redis asks for is longer than what is left of it, Acquire returns
// *httpx.WaitBudgetError immediately instead of sleeping it out.
func (l *Limiter) Acquire(ctx context.Context, engine, rawURL string) (func(), error) {
	start := time.Now()
	host := hostOf(rawURL)
	hs := l.semFor(host)
	select {
	case hs.sem <- struct{}{}:
	case <-ctx.Done():
		hs.done()
		l.observeWait(engine, "canceled", start)
		return nil, ctx.Err()
	}
	// drop gives the slot back and the reference semFor took.
	drop := func() {
		<-hs.sem
		hs.done()
	}

	winKey, nextKey, inflightKey := l.keys(host)
	var nonce string
	for {
		wait, bookedNonce, err := l.book(ctx, winKey, nextKey, inflightKey)
		nonce = bookedNonce
		if err != nil {
			drop()
			// A caller that walked away mid-EVALSHA is not a backend failure:
			// the redis client reports the CALLER's dead ctx as its own error,
			// and wrapping that would open FallbackLimiter's circuit against a
			// healthy Redis. Same exit as the sleep-cancel path below.
			//
			// Discriminate on ctx, never on the error alone: a
			// DeadlineExceeded raised by the client's own ReadTimeout arrives
			// while ctx is still alive, and that one IS a backend failure.
			if ctx.Err() != nil &&
				(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				l.observeWait(engine, "canceled", start)
				return nil, ctx.Err()
			}
			l.observeError("acquire", err)
			// Wrapped so FallbackLimiter recognizes it and paces in process
			// instead: an unwrapped error here would fail the crawl.
			return nil, fmt.Errorf("redislimit acquire: %w: %w", httpx.ErrLimiterUnavailable, err)
		}
		if wait == 0 {
			break
		}
		// Fail fast when the wait cannot fit in the caller's budget: sleeping it
		// out burns the whole budget and then fails anyway. Compared against the
		// RAW wait, not wait+jitter — jitter is scheduling noise, and letting it
		// decide the verdict would refuse waits that do fit. Nothing is booked
		// on this path, so there is nothing to hand back.
		if budget, hasBudget := httpx.RemainingBudget(ctx); hasBudget && wait > budget {
			drop()
			l.observeWait(engine, "budget_exceeded", start)
			return nil, &httpx.WaitBudgetError{RetryAfter: wait}
		}
		// Jitter so replicas released by the same opening do not re-synchronize
		// on it. The wait itself is not booked, so retrying is the whole
		// protocol: another pod may have taken the opening meanwhile.
		if !sleepCtx(ctx, wait+l.jitter()) {
			drop()
			l.observeWait(engine, "canceled", start)
			return nil, ctx.Err()
		}
	}

	l.observeWait(engine, "acquired", start)
	return func() {
		l.release(nextKey, inflightKey, nonce)
		drop()
	}, nil
}

// book runs one admission attempt. It returns 0 when the request was admitted
// and booked, or the wait Redis says is still owed. The nonce it used comes back
// with it: when a cluster cap is on, that nonce names the lease this admission
// booked and the release has to remove it by name.
func (l *Limiter) book(ctx context.Context, winKey, nextKey, inflightKey string) (time.Duration, string, error) {
	nonce := l.nonce()
	ms, err := acquire.Run(ctx, l.cfg.Client,
		[]string{winKey, nextKey, inflightKey},
		l.cfg.Quota,
		l.cfg.Window.Milliseconds(),
		l.cfg.MinDelay.Milliseconds(),
		keyTTLSlack.Milliseconds(),
		nonce,
		l.cfg.ClusterConcurrency,
		l.cfg.LeaseTTL.Milliseconds(),
		l.cfg.ConcurrencyRetry.Milliseconds(),
	).Int64()
	if err != nil {
		return 0, "", err
	}
	return time.Duration(ms) * time.Millisecond, nonce, nil
}

// release ends one admission. It runs on its own context because the request's
// ctx is usually already dead by the time a caller releases, and errors go to
// the OnError hook only — a failed release costs pacing accuracy, never the
// request that just succeeded.
//
// The two modes do opposite things, and the reason is in the package doc. With
// no cluster cap, releasing means starting the minimum delay from this instant.
// With one, it means handing back the slot and leaving next-allowed-at alone,
// because bumping it from completion is what would collapse the cap to 1.
func (l *Limiter) release(nextKey, inflightKey, nonce string) {
	if l.cfg.ClusterConcurrency > 0 {
		l.freeLease(inflightKey, nonce)
		return
	}
	if l.cfg.MinDelay <= 0 {
		return
	}
	l.bump(nextKey, l.cfg.MinDelay, "release")
}

// freeLease returns one in-flight slot. A failure here is not silent damage:
// the lease still expires at LeaseTTL, so the slot comes back late rather than
// never, which is why this reports through OnError and no further.
func (l *Limiter) freeLease(inflightKey, nonce string) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseCeiling)
	defer cancel()
	if err := freeLease.Run(ctx, l.cfg.Client, []string{inflightKey}, nonce).Err(); err != nil {
		l.observeError("release", err)
	}
}

// Penalize holds the host back for d across every replica — what an upstream's
// Retry-After on a 429 or 503 is worth. It is the same next-allowed-at bump a
// release makes, with the upstream's delay instead of the configured one, so it
// only ever extends the hold and never shortens one another replica reserved.
//
// Fire and forget, like release: a failed penalty costs pacing accuracy, and the
// caller is a response handler with nothing to do about it. A non-positive d
// does nothing.
func (l *Limiter) Penalize(rawURL string, d time.Duration) {
	if d <= 0 {
		return
	}
	// Still a next-allowed-at bump under a cluster cap, and deliberately so: a
	// penalty means "stop sending to this host", which is what that key says.
	// The acquire script reads it in both modes, so an upstream's Retry-After
	// holds every replica back whether or not the in-flight cap is on.
	_, nextKey, _ := l.keys(hostOf(rawURL))
	l.bump(nextKey, d, "penalize")
}

// Ping checks that Redis answers, for the FallbackLimiter's recovery probe
// (httpx.Pinger). A closed client is httpx.ErrBackendClosed, which ends the
// probe on shutdown. Not counted in OnError: the probe only runs while the
// failure that opened the circuit is already counted.
func (l *Limiter) Ping(ctx context.Context) error {
	err := l.cfg.Client.Ping(ctx).Err()
	if errors.Is(err, redis.ErrClosed) {
		return httpx.ErrBackendClosed
	}
	return err
}

// bump pushes the next admission for one host to at least d from now, and
// reports a backend failure under the given op label.
func (l *Limiter) bump(nextKey string, d time.Duration, op string) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseCeiling)
	defer cancel()
	if err := release.Run(ctx, l.cfg.Client, []string{nextKey},
		d.Milliseconds(), keyTTLSlack.Milliseconds()).Err(); err != nil {
		l.observeError(op, err)
	}
}

// keys names the three keys the acquire script takes for one host. The host is
// braced as a Redis Cluster hash tag so all of them land in the same slot: a
// multi-key EVALSHA across two slots is a CROSSSLOT error on every call, which
// on a cluster would mean permanent, silent degradation to per-pod pacing.
func (l *Limiter) keys(host string) (win, next, inflight string) {
	base := l.cfg.Prefix + ":" + l.cfg.Scope + ":{" + host + "}"
	return base + ":win", base + ":next", base + ":inflight"
}

// semSweepEvery is how often Acquire looks for idle per-host semaphores to
// drop, and semIdle the least time one must sit unused before it goes. The
// pacing state lives in Redis, so a dropped semaphore loses nothing: only the
// pod's in-flight count, which is zero when it goes. Same scheme as
// httpx.DomainLimiter's slots.
const (
	semSweepEvery = time.Minute
	semIdle       = 5 * time.Minute
)

// hostSem is one host's per-pod semaphore. refs counts the callers between
// semFor and done, so the sweep never drops one in use; a dropped one is
// marked dead so a caller that loaded it just before looks it up again.
type hostSem struct {
	sem      chan struct{}
	mu       sync.Mutex
	refs     int
	lastUsed time.Time
	dead     bool
}

// done drops the reference semFor took.
func (h *hostSem) done() {
	h.mu.Lock()
	h.refs--
	h.lastUsed = time.Now()
	h.mu.Unlock()
}

// semFor returns host's per-pod semaphore with a reference held; callers
// release it with done. When a cluster cap is configured the pod must be
// willing to admit at least that many, or the smaller local bound wins and the
// cluster cap never binds — a misconfiguration that looks exactly like the cap
// not working.
func (l *Limiter) semFor(host string) *hostSem {
	l.maybeSweep(time.Now())
	for {
		v, ok := l.sems.Load(host)
		if !ok {
			n := max(l.cfg.ClusterConcurrency, l.cfg.MaxConcurrent, 1)
			v, _ = l.sems.LoadOrStore(host, &hostSem{sem: make(chan struct{}, n)})
		}
		h := v.(*hostSem)
		h.mu.Lock()
		if h.dead {
			h.mu.Unlock()
			continue
		}
		h.refs++
		h.mu.Unlock()
		return h
	}
}

// maybeSweep runs sweep at most once per semSweepEvery, on whichever caller
// gets there first.
func (l *Limiter) maybeSweep(now time.Time) {
	last := l.lastSweep.Load()
	if now.UnixNano()-last < int64(semSweepEvery) || !l.lastSweep.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	l.sweep(now)
}

// sweep drops every semaphore no caller holds that sat unused for semIdle.
func (l *Limiter) sweep(now time.Time) {
	l.sems.Range(func(key, val any) bool {
		h := val.(*hostSem)
		h.mu.Lock()
		if h.refs == 0 && now.Sub(h.lastUsed) > semIdle {
			h.dead = true
			l.sems.CompareAndDelete(key, h)
		}
		h.mu.Unlock()
		return true
	})
}

func (l *Limiter) nonce() string {
	return l.noncePrefix + "-" + strconv.FormatUint(l.nonceSeq.Add(1), 10)
}

func (l *Limiter) observeWait(engine, outcome string, start time.Time) {
	if l.OnWait != nil {
		l.OnWait(engine, outcome, time.Since(start))
	}
}

func (l *Limiter) observeError(op string, err error) {
	if l.OnError != nil {
		l.OnError(op)
	}
	if l.OnErrorDetail != nil {
		l.OnErrorDetail(op, err)
	}
}

// hostOf is the in-process limiter's key, so both pace a host under the same
// normalized name.
func hostOf(rawURL string) string {
	return httpx.LimiterHost(rawURL)
}

// sleepCtx waits for d and reports whether it completed. It returns false when
// ctx died first — a canceled caller must not keep queueing behind a host.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// jitter spreads waiters that were released by the same opening. It never
// brings two sends closer: the script decides each admission when the waiter
// comes back.
//
// Scheduling noise, not a secret: nothing downstream is authenticated or made
// unguessable by it, and an attacker able to predict it would learn only when a
// politeness delay ends. crypto/rand would be slower and can fail.
// #nosec G404 -- non-cryptographic timing jitter
func (l *Limiter) jitter() time.Duration {
	bound := maxJitter
	if l.cfg.ClusterConcurrency > 0 {
		bound = maxSpacedJitter
	}
	return time.Duration(mrand.Int63n(int64(bound)))
}

// noncePrefix is drawn once per process so that two replicas admitting in the
// same millisecond write two distinct ZSET members. On the (practically
// impossible) failure of the system entropy source, fall back to the clock:
// a duplicated member would undercount the window, not corrupt it.
func noncePrefix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return hex.EncodeToString(b[:])
}

// Unreachable reports whether err means Redis did not answer at all
// (httpx.Pinger). An error reply (NOPERM, OOM, a script error) is not: PING
// would succeed while the real operation still fails.
func (l *Limiter) Unreachable(err error) bool {
	var reply redis.Error
	return !errors.As(err, &reply)
}
