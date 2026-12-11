package acp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dusto/tend/api"
)

// fakeProc is a controllable Process: stop() simulates the process leaving
// (a crash if the pool did not initiate it; a clean exit if it did via Close).
type fakeProc struct {
	id   int
	done chan struct{}
	once sync.Once

	mu         sync.Mutex
	blockClose bool // when set, Close does not exit the process (simulates a slow exit)
}

func (f *fakeProc) Done() <-chan struct{} { return f.done }

func (f *fakeProc) Close() error {
	f.mu.Lock()
	block := f.blockClose
	f.mu.Unlock()
	if !block {
		f.stop()
	}
	return nil
}

func (f *fakeProc) crash()   { f.stop() }
func (f *fakeProc) unblock() { f.stop() }
func (f *fakeProc) stop()    { f.once.Do(func() { close(f.done) }) }

func (f *fakeProc) setBlockClose(b bool) {
	f.mu.Lock()
	f.blockClose = b
	f.mu.Unlock()
}

// spawner hands out fakeProcs and counts spawns; it can be made to fail.
type spawner struct {
	mu    sync.Mutex
	n     int
	procs []*fakeProc
	fail  error
}

func (s *spawner) fn(_ context.Context, _ Key) (Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	s.n++
	fp := &fakeProc{id: s.n, done: make(chan struct{})}
	s.procs = append(s.procs, fp)
	return fp, nil
}

func (s *spawner) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

type fakeEmitter struct {
	mu sync.Mutex
	ev []api.Event
}

func (e *fakeEmitter) Publish(ev api.Event) (api.Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ev = append(e.ev, ev)
	return ev, nil
}

func (e *fakeEmitter) types() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.ev))
	for i, ev := range e.ev {
		out[i] = ev.Type
	}
	return out
}

var testKey = Key{Workspace: "ws1", Provider: "codex"}

func acquire(t *testing.T, p *Pool, sid api.SessionID) *Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l, err := p.Acquire(ctx, testKey, sid)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	return l
}

func TestReuseIdleProcess(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	l1 := acquire(t, p, "s1")
	first := l1.Process()
	l1.Release()

	l2 := acquire(t, p, "s2")
	if l2.Process() != first {
		t.Error("did not reuse the idle process")
	}
	if sp.count() != 1 {
		t.Errorf("spawned %d, want 1 (reuse)", sp.count())
	}
}

func TestSpawnWhenBusy(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 3})
	t.Cleanup(func() { _ = p.Close() })

	l1 := acquire(t, p, "s1")
	l2 := acquire(t, p, "s2") // l1 busy -> spawn a second
	if l1.Process() == l2.Process() {
		t.Error("busy process was reused for a concurrent turn")
	}
	if sp.count() != 2 {
		t.Errorf("spawned %d, want 2", sp.count())
	}
}

func TestQueueWhenAtMax(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1})
	t.Cleanup(func() { _ = p.Close() })

	l1 := acquire(t, p, "s1")

	got := make(chan *Lease, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		l, err := p.Acquire(ctx, testKey, "s2")
		if err != nil {
			t.Errorf("queued Acquire: %v", err)
			return
		}
		got <- l
	}()

	// The second acquire must block while the only process is busy.
	select {
	case <-got:
		t.Fatal("Acquire returned while at max with a busy process")
	case <-time.After(100 * time.Millisecond):
	}

	l1.Release()
	select {
	case l2 := <-got:
		if l2.Process() != l1.Process() {
			t.Error("queued waiter did not reuse the freed process")
		}
		if sp.count() != 1 {
			t.Errorf("spawned %d, want 1", sp.count())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued waiter never unblocked after Release")
	}
}

func TestAcquireRespectsContextCancel(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1})
	t.Cleanup(func() { _ = p.Close() })

	l1 := acquire(t, p, "s1")
	defer l1.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.Acquire(ctx, testKey, "s2"); err == nil {
		t.Fatal("Acquire should fail when at max and ctx expires")
	}
	if sp.count() != 1 {
		t.Errorf("spawned %d, want 1 (no spawn past max)", sp.count())
	}
}

func TestSpawnError(t *testing.T) {
	sp := &spawner{fail: context.DeadlineExceeded}
	p := NewPool(sp.fn, nil, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.Acquire(ctx, testKey, "s1"); err == nil {
		t.Fatal("Acquire should surface a spawn error")
	}
	// The reserved slot is released, so a later successful spawn works.
	sp.mu.Lock()
	sp.fail = nil
	sp.mu.Unlock()
	l := acquire(t, p, "s2")
	l.Release()
}

func TestCrashFailsLeaseAndEmits(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	l := acquire(t, p, "s1")
	sp.procs[0].crash()

	select {
	case <-l.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("lease Done did not fire on crash")
	}

	waitFor(t, func() bool {
		ts := em.types()
		return slices.Contains(ts, "provider_stopped") && slices.Contains(ts, "agent_error")
	}, "crash events")

	// The crashed process is gone, so the next acquire spawns a fresh one.
	l2 := acquire(t, p, "s2")
	if sp.count() != 2 {
		t.Errorf("spawned %d, want 2 after crash", sp.count())
	}
	l2.Release()
}

func TestIdleCrashEmitsStoppedNotAgentError(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	l := acquire(t, p, "s1")
	l.Release() // now idle
	sp.procs[0].crash()

	waitFor(t, func() bool { return slices.Contains(em.types(), "provider_stopped") }, "provider_stopped")
	if slices.Contains(em.types(), "agent_error") {
		t.Error("idle crash should not emit agent_error (no in-flight turn)")
	}
}

func TestIdleEviction(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	clock := &fakeClock{t: time.Now()}
	p := NewPool(sp.fn, em, Options{Max: 2, IdleTTL: time.Minute, Now: clock.now})
	t.Cleanup(func() { _ = p.Close() })

	l := acquire(t, p, "s1")
	proc := l.Process().(*fakeProc)
	l.Release()

	clock.advance(2 * time.Minute)
	p.evictIdle()

	select {
	case <-proc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("idle process not evicted past TTL")
	}
	// Eviction is intentional: no provider_stopped event.
	waitForStable(t)
	if slices.Contains(em.types(), "provider_stopped") {
		t.Error("eviction should not emit provider_stopped")
	}
	// A busy process is never evicted.
	l2 := acquire(t, p, "s2")
	defer l2.Release()
	clock.advance(2 * time.Minute)
	p.evictIdle()
	select {
	case <-l2.Process().(*fakeProc).done:
		t.Fatal("busy process was evicted")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDifferentKeysAreIsolated(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1})
	t.Cleanup(func() { _ = p.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	la, err := p.Acquire(ctx, Key{Workspace: "ws1", Provider: "codex"}, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer la.Release()
	// Same workspace, different provider: own process, no queueing.
	lb, err := p.Acquire(ctx, Key{Workspace: "ws1", Provider: "claude"}, "s2")
	if err != nil {
		t.Fatalf("different provider should not queue: %v", err)
	}
	defer lb.Release()
	if la.Process() == lb.Process() {
		t.Error("different providers shared a process")
	}
}

func TestCloseTerminatesProcesses(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 3})

	l1 := acquire(t, p, "s1")
	l2 := acquire(t, p, "s2")
	_ = l1
	_ = l2

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, fp := range sp.procs {
		select {
		case <-fp.Done():
		case <-time.After(time.Second):
			t.Fatalf("process %d not closed by Close", fp.id)
		}
	}
	if slices.Contains(em.types(), "provider_stopped") {
		t.Error("Close should not emit provider_stopped (intentional shutdown)")
	}
	if _, err := p.Acquire(context.Background(), testKey, "s3"); !errors.Is(err, ErrPoolClosed) {
		t.Errorf("Acquire after Close = %v, want ErrPoolClosed", err)
	}
}

// TestRetiringProcessNotReused covers the eviction-reuse race: a process marked
// retiring (Close called, but it has not exited yet, so the watcher has not
// removed it) must not be handed to a new turn.
func TestRetiringProcessNotReused(t *testing.T) {
	sp := &spawner{}
	clock := &fakeClock{t: time.Now()}
	p := NewPool(sp.fn, nil, Options{Max: 2, IdleTTL: time.Minute, Now: clock.now})
	t.Cleanup(func() { _ = p.Close() })

	l := acquire(t, p, "s1")
	proc := l.Process().(*fakeProc)
	l.Release()
	proc.setBlockClose(true) // its Close will not exit it, so the entry lingers as retiring

	clock.advance(2 * time.Minute)
	p.evictIdle() // marks proc retiring and calls Close (no exit yet)

	l2 := acquire(t, p, "s2")
	defer l2.Release()
	if l2.Process() == proc {
		t.Error("leased a process that is being retired")
	}
	if sp.count() != 2 {
		t.Errorf("spawned %d, want 2 (retiring process not reused)", sp.count())
	}
	proc.unblock() // let the watcher remove it and exit so Close can finish
}

// TestCloseDuringSpawn covers the close-during-spawn race: if Close runs while a
// spawn is in flight, the freshly spawned process must be terminated and Acquire
// must fail with ErrPoolClosed rather than hand out a lease from a closed pool.
func TestCloseDuringSpawn(t *testing.T) {
	spawnStarted := make(chan struct{})
	release := make(chan struct{})
	var spawned *fakeProc
	spawnFn := func(_ context.Context, _ Key) (Process, error) {
		close(spawnStarted)
		<-release
		spawned = &fakeProc{done: make(chan struct{})}
		return spawned, nil
	}
	p := NewPool(spawnFn, nil, Options{Max: 1})

	errCh := make(chan error, 1)
	go func() {
		_, err := p.Acquire(context.Background(), testKey, "s1")
		errCh <- err
	}()

	<-spawnStarted // Acquire is now blocked inside spawn
	_ = p.Close()  // close while the spawn is in flight
	close(release) // let spawn return

	if err := <-errCh; !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("Acquire = %v, want ErrPoolClosed", err)
	}
	select {
	case <-spawned.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("process spawned during Close was not terminated")
	}
}

// --- helpers ---

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitForStable(t *testing.T) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
}

func TestRunningForCountsLiveProcesses(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 3})
	t.Cleanup(func() { _ = p.Close() })

	if got := p.RunningFor(testKey); got != 0 {
		t.Fatalf("RunningFor on empty pool = %d, want 0", got)
	}
	l1 := acquire(t, p, "s1")
	l2 := acquire(t, p, "s2") // l1 busy -> a second process
	if got := p.RunningFor(testKey); got != 2 {
		t.Errorf("RunningFor = %d, want 2", got)
	}
	l1.Release()
	l2.Release()
	if got := p.RunningFor(testKey); got != 2 {
		t.Errorf("RunningFor after release = %d, want 2 (idle still live)", got)
	}
}

func TestStartSpawnsOneAndEmitsStarted(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 3})
	t.Cleanup(func() { _ = p.Close() })

	ctx := context.Background()
	if err := p.Start(ctx, testKey); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if sp.count() != 1 {
		t.Errorf("spawned %d, want 1", sp.count())
	}
	if got := p.RunningFor(testKey); got != 1 {
		t.Errorf("RunningFor = %d, want 1", got)
	}
	if !slices.Contains(em.types(), "provider_started") {
		t.Errorf("Start did not emit provider_started, got %v", em.types())
	}

	// A second Start with a process already live is a no-op (no extra spawn).
	if err := p.Start(ctx, testKey); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if sp.count() != 1 {
		t.Errorf("second Start spawned again: count=%d, want 1", sp.count())
	}
}

func TestStartEmitsStartedOnLazySpawn(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	// A lazy spawn through Acquire (the first-turn path) also emits provider_started.
	l := acquire(t, p, "s1")
	defer l.Release()
	if !slices.Contains(em.types(), "provider_started") {
		t.Errorf("Acquire spawn did not emit provider_started, got %v", em.types())
	}
}

// TestStartNoOpWhileSpawning pins that Start does not spawn a duplicate warmup
// process while an initial spawn is still in flight (reserved in the pool but
// not yet live).
func TestStartNoOpWhileSpawning(t *testing.T) {
	spawnStarted := make(chan struct{})
	release := make(chan struct{})
	var spawns atomic.Int32
	spawnFn := func(_ context.Context, _ Key) (Process, error) {
		if spawns.Add(1) == 1 {
			close(spawnStarted)
		}
		<-release
		return &fakeProc{done: make(chan struct{})}, nil
	}
	p := NewPool(spawnFn, nil, Options{Max: 3})
	t.Cleanup(func() { _ = p.Close() })

	first := make(chan error, 1)
	go func() { first <- p.Start(context.Background(), testKey) }()
	<-spawnStarted // the initial spawn is reserved but not yet live

	done := make(chan error, 1)
	go func() { done <- p.Start(context.Background(), testKey) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second Start: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Start blocked behind the in-flight spawn")
	}
	if n := spawns.Load(); n != 1 {
		t.Errorf("spawned %d, want 1 (no duplicate warmup)", n)
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if n := spawns.Load(); n != 1 {
		t.Errorf("spawned %d after warmup finished, want 1", n)
	}
	if got := p.RunningFor(testKey); got != 1 {
		t.Errorf("RunningFor = %d, want 1", got)
	}
}

func TestStopKeyTerminatesAndEmitsStopped(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 3})
	t.Cleanup(func() { _ = p.Close() })

	l1 := acquire(t, p, "s1")
	l2 := acquire(t, p, "s2")
	l1.Release()
	l2.Release()

	if got := p.StopKey(testKey); got != 2 {
		t.Errorf("StopKey stopped %d, want 2", got)
	}
	waitFor(t, func() bool { return p.RunningFor(testKey) == 0 }, "processes to leave the pool")
	// provider_stopped is emitted asynchronously as each process exits, which can
	// lag the pool's RunningFor dropping to 0. Wait for both events rather than
	// counting once, or the test races the emit and sees fewer than 2.
	countStopped := func() int {
		n := 0
		for _, ty := range em.types() {
			if ty == "provider_stopped" {
				n++
			}
		}
		return n
	}
	waitFor(t, func() bool { return countStopped() == 2 }, "two provider_stopped events")

	// Stopping a key with nothing running reports zero and is not an error.
	if got := p.StopKey(testKey); got != 0 {
		t.Errorf("StopKey on empty key = %d, want 0", got)
	}
}

// placeSession places a new session through AcquireForNewSession and releases
// the session/new turn, returning the chosen process.
func placeSession(t *testing.T, p *Pool) Process {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l, err := p.AcquireForNewSession(ctx, testKey)
	if err != nil {
		t.Fatalf("AcquireForNewSession: %v", err)
	}
	l.Release()
	return l.Process()
}

func concurrentFor(enabled bool) func(api.ProviderID) bool {
	return func(api.ProviderID) bool { return enabled }
}

// TestAcquireForNewSessionReusesPrewarmed pins that a process pre-warmed by
// Start (hosting no sessions) takes the first session instead of a duplicate
// being spawned beside it.
func TestAcquireForNewSessionReusesPrewarmed(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprintf("concurrent=%v", concurrent), func(t *testing.T) {
			sp := &spawner{}
			p := NewPool(sp.fn, nil, Options{Max: 4, ConcurrentTurns: concurrentFor(concurrent)})
			t.Cleanup(func() { _ = p.Close() })

			if err := p.Start(context.Background(), testKey); err != nil {
				t.Fatalf("Start: %v", err)
			}
			got := placeSession(t, p)
			if got != sp.procs[0] {
				t.Error("first session did not land on the pre-warmed process")
			}
			if sp.count() != 1 {
				t.Errorf("spawned %d, want 1 (pre-warmed process reused)", sp.count())
			}
		})
	}
}

// TestAcquireForNewSessionPlacement covers the spread-first placement: without
// concurrent turns each session gets its own process up to Max, then sessions
// share the least-loaded process; with concurrent turns sessions share one.
func TestAcquireForNewSessionPlacement(t *testing.T) {
	tests := []struct {
		name         string
		max          int
		concurrent   bool
		opens        int
		wantSpawns   int
		wantSessions []int // hosted sessions per process, in spawn order
	}{
		{name: "spread up to max", max: 3, opens: 3, wantSpawns: 3, wantSessions: []int{1, 1, 1}},
		{name: "share least loaded at max", max: 2, opens: 5, wantSpawns: 2, wantSessions: []int{3, 2}},
		{name: "max one multiplexes", max: 1, opens: 3, wantSpawns: 1, wantSessions: []int{3}},
		{name: "concurrent turns pack", max: 4, concurrent: true, opens: 3, wantSpawns: 1, wantSessions: []int{3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := &spawner{}
			p := NewPool(sp.fn, nil, Options{Max: tt.max, ConcurrentTurns: concurrentFor(tt.concurrent)})
			t.Cleanup(func() { _ = p.Close() })

			for range tt.opens {
				placeSession(t, p)
			}
			if sp.count() != tt.wantSpawns {
				t.Errorf("spawned %d, want %d", sp.count(), tt.wantSpawns)
			}
			if got := hostedSessions(p, sp); fmt.Sprint(got) != fmt.Sprint(tt.wantSessions) {
				t.Errorf("hosted sessions = %v, want %v", got, tt.wantSessions)
			}
		})
	}
}

// hostedSessions reports each spawned process's hosted-session count.
func hostedSessions(p *Pool, sp *spawner) []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	sp.mu.Lock()
	defer sp.mu.Unlock()
	out := make([]int, len(sp.procs))
	for i, fp := range sp.procs {
		if e := findEntry(p.pools[testKey], fp); e != nil {
			out[i] = e.sessions
		}
	}
	return out
}

// TestAcquireForNewSessionReservesBeforeSessionNew covers two placements racing:
// the first is still running session/new (its lease held) when the second
// arrives, and the up-front session credit steers the second to a new process.
func TestAcquireForNewSessionReservesBeforeSessionNew(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l1, err := p.AcquireForNewSession(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Release()
	l2, err := p.AcquireForNewSession(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Release()
	if l1.Process() == l2.Process() {
		t.Error("racing placements shared a process below Max")
	}
}

// TestAcquireForNewSessionWaitsForBusyAtMax pins that at Max without concurrent
// turns a placement waits for the chosen process's turn to end rather than
// overlapping session/new with it.
func TestAcquireForNewSessionWaitsForBusyAtMax(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1})
	t.Cleanup(func() { _ = p.Close() })

	proc := placeSession(t, p)
	turn, err := p.AcquireOn(context.Background(), testKey, proc, "s1")
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan *Lease, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		l, err := p.AcquireForNewSession(ctx, testKey)
		if err != nil {
			t.Errorf("AcquireForNewSession: %v", err)
			return
		}
		got <- l
	}()
	select {
	case <-got:
		t.Fatal("placement overlapped an in-flight turn at Max")
	case <-time.After(100 * time.Millisecond):
	}
	turn.Release()
	select {
	case l := <-got:
		if l.Process() != proc {
			t.Error("placement at Max did not reuse the only process")
		}
		l.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("placement never proceeded after the turn ended")
	}
}

// TestAcquireForNewSessionSpawnsBesideBusyEmptyProcess pins that a process
// hosting no sessions but still mid-request (its last session was stopped while
// a turn finished) does not stall a new placement below Max: a new process is
// spawned instead of waiting for the busy one.
func TestAcquireForNewSessionSpawnsBesideBusyEmptyProcess(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	proc := placeSession(t, p)
	turn, err := p.AcquireOn(context.Background(), testKey, proc, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer turn.Release()
	p.RemoveSession(testKey, proc) // sessions == 0, inflight == 1

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	l, err := p.AcquireForNewSession(ctx, testKey)
	if err != nil {
		t.Fatalf("AcquireForNewSession stalled behind a busy empty process: %v", err)
	}
	defer l.Release()
	if l.Process() == proc {
		t.Error("placement shared the busy process instead of spawning")
	}
	if sp.count() != 2 {
		t.Errorf("spawned %d, want 2", sp.count())
	}
}

// TestAcquireOnConcurrentTurns pins that a concurrent-turns provider leases
// several turns on one process at once, while the default serializes them.
func TestAcquireOnConcurrentTurns(t *testing.T) {
	tests := []struct {
		name       string
		concurrent bool
		wantSecond bool // the second AcquireOn succeeds while the first is held
	}{
		{name: "serialized by default", concurrent: false, wantSecond: false},
		{name: "concurrent turns overlap", concurrent: true, wantSecond: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := &spawner{}
			p := NewPool(sp.fn, nil, Options{Max: 1, ConcurrentTurns: concurrentFor(tt.concurrent)})
			t.Cleanup(func() { _ = p.Close() })

			proc := placeSession(t, p)
			l1, err := p.AcquireOn(context.Background(), testKey, proc, "s1")
			if err != nil {
				t.Fatal(err)
			}
			defer l1.Release()

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			l2, err := p.AcquireOn(ctx, testKey, proc, "s2")
			if gotSecond := err == nil; gotSecond != tt.wantSecond {
				t.Fatalf("second AcquireOn err = %v, want success=%v", err, tt.wantSecond)
			}
			if l2 != nil {
				l2.Release()
			}
		})
	}
}

// TestCrashFailsEveryConcurrentTurn covers crash attribution with several turns
// in flight on one concurrent-turns process: every lease fails and every
// in-flight session gets agent_error, while a released one does not.
func TestCrashFailsEveryConcurrentTurn(t *testing.T) {
	sp := &spawner{}
	em := &fakeEmitter{}
	p := NewPool(sp.fn, em, Options{Max: 1, ConcurrentTurns: concurrentFor(true)})
	t.Cleanup(func() { _ = p.Close() })

	proc := placeSession(t, p)
	var leases []*Lease
	for _, sid := range []api.SessionID{"s1", "s2", "s3"} {
		l, err := p.AcquireOn(context.Background(), testKey, proc, sid)
		if err != nil {
			t.Fatal(err)
		}
		leases = append(leases, l)
	}
	leases[2].Release() // s3's turn finished before the crash
	sp.procs[0].crash()

	for i, l := range leases[:2] {
		select {
		case <-l.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("lease %d Done did not fire on crash", i)
		}
	}
	want := []api.StreamID{api.SessionStream("s1"), api.SessionStream("s2")}
	waitFor(t, func() bool { return fmt.Sprint(em.agentErrorStreams()) == fmt.Sprint(want) }, "agent_error for s1 and s2")
}

// TestConcurrentTurnsBlockEviction pins that an idle-TTL sweep never reaps a
// process while any of its overlapping turns is still in flight.
func TestConcurrentTurnsBlockEviction(t *testing.T) {
	sp := &spawner{}
	clock := &fakeClock{t: time.Now()}
	p := NewPool(sp.fn, nil, Options{Max: 1, IdleTTL: time.Minute, Now: clock.now, ConcurrentTurns: concurrentFor(true)})
	t.Cleanup(func() { _ = p.Close() })

	l1 := acquire(t, p, "s1")
	l2, err := p.AcquireOn(context.Background(), testKey, l1.Process(), "s2")
	if err != nil {
		t.Fatal(err)
	}
	l1.Release() // one turn still in flight

	clock.advance(2 * time.Minute)
	p.evictIdle()
	select {
	case <-sp.procs[0].Done():
		t.Fatal("process evicted with a turn still in flight")
	default:
	}

	l2.Release()
	clock.advance(2 * time.Minute)
	p.evictIdle()
	select {
	case <-sp.procs[0].Done():
	case <-time.After(2 * time.Second):
		t.Fatal("idle process not evicted once every turn ended")
	}
}

// agentErrorStreams returns the stream ids of the agent_error events emitted.
func (e *fakeEmitter) agentErrorStreams() []api.StreamID {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []api.StreamID
	for _, ev := range e.ev {
		if ev.Type == "agent_error" {
			out = append(out, ev.StreamID)
		}
	}
	return out
}

// TestAcquireOnConcurrentTurnsSerializesSameSession pins that a concurrent-turns
// provider overlaps turns for different sessions on one process, while a second
// request for the same session (e.g. set_model during a prompt) waits for the
// first to release.
func TestAcquireOnConcurrentTurnsSerializesSameSession(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1, ConcurrentTurns: concurrentFor(true)})
	t.Cleanup(func() { _ = p.Close() })

	proc := placeSession(t, p)
	placeSession(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l1, err := p.AcquireOn(ctx, testKey, proc, "s1")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := p.AcquireOn(ctx, testKey, proc, "s2")
	if err != nil {
		t.Fatalf("different session did not overlap on the shared process: %v", err)
	}
	defer l2.Release()

	got := make(chan *Lease, 1)
	go func() {
		l, err := p.AcquireOn(ctx, testKey, proc, "s1")
		if err != nil {
			t.Errorf("same-session AcquireOn: %v", err)
			return
		}
		got <- l
	}()
	select {
	case l := <-got:
		l.Release()
		t.Fatal("same-session request overlapped its in-flight turn")
	case <-time.After(100 * time.Millisecond):
	}
	l1.Release()
	select {
	case l := <-got:
		l.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("same-session request never proceeded after the first released")
	}
}

// TestRemoveSessionWakesPendingPlacements pins that dropping a hosted session
// broadcasts a state change, so a placement waiting in AcquireForNewSession
// re-evaluates against the new load immediately.
func TestRemoveSessionWakesPendingPlacements(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1})
	t.Cleanup(func() { _ = p.Close() })

	proc := placeSession(t, p)
	p.mu.Lock()
	wait := p.pools[testKey].notify
	p.mu.Unlock()

	p.RemoveSession(testKey, proc)
	select {
	case <-wait:
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveSession did not wake pending placements")
	}
}

// TestAcquireForNewSessionPrefersIdleAtMax pins that at Max without concurrent
// turns a placement lands on an idle process even when it hosts more sessions,
// rather than stalling behind a busy process hosting fewer (e.g. one waiting on
// a permission approval).
func TestAcquireForNewSessionPrefersIdleAtMax(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 2})
	t.Cleanup(func() { _ = p.Close() })

	busy := placeSession(t, p)
	idle := placeSession(t, p)
	p.AddSession(testKey, idle) // idle hosts 2 sessions, busy hosts 1
	turn, err := p.AcquireOn(context.Background(), testKey, busy, "s1")
	if err != nil {
		t.Fatal(err)
	}
	defer turn.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l, err := p.AcquireForNewSession(ctx, testKey)
	if err != nil {
		t.Fatalf("placement stalled behind the busy process: %v", err)
	}
	defer l.Release()
	if l.Process() != idle {
		t.Error("placement did not land on the idle process")
	}
	if got := hostedSessions(p, sp); fmt.Sprint(got) != "[1 3]" {
		t.Errorf("hosted sessions = %v, want [1 3]", got)
	}
}

// A single-slot remote runner must be released the moment its last session
// stops, so another worktree can spawn against the same endpoint at once.
func TestCloseWhenSessionlessFreesSlot(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1, CloseWhenSessionless: func(id api.ProviderID) bool { return id == "codex" }})
	t.Cleanup(func() { _ = p.Close() })

	l := acquire(t, p, "")
	proc := l.Process().(*fakeProc)
	key := l.Key()
	p.AddSession(key, proc)
	p.AddSession(key, proc)
	l.Release()

	p.RemoveSession(key, proc)
	select {
	case <-proc.Done():
		t.Fatal("process closed while a session remains")
	default:
	}
	p.RemoveSession(key, proc)
	select {
	case <-proc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("process not closed after last session removed")
	}
	// The freed slot is reusable immediately: a new acquire spawns afresh.
	l2 := acquire(t, p, "s2")
	defer l2.Release()
	if l2.Process() == proc || sp.count() != 2 {
		t.Errorf("slot not freed: spawned %d", sp.count())
	}
}

// If the last session stops mid-turn, the process is closed when the turn ends.
func TestCloseWhenSessionlessDefersWhileBusy(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1, CloseWhenSessionless: func(api.ProviderID) bool { return true }})
	t.Cleanup(func() { _ = p.Close() })

	l := acquire(t, p, "s1")
	proc := l.Process().(*fakeProc)
	p.AddSession(l.Key(), proc)
	p.RemoveSession(l.Key(), proc)
	select {
	case <-proc.Done():
		t.Fatal("closed while a turn is in flight")
	default:
	}
	l.Release()
	select {
	case <-proc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("not closed after turn ended")
	}
}

// Without the option, a sessionless process is kept (local providers).
func TestSessionlessProcessKeptByDefault(t *testing.T) {
	sp := &spawner{}
	p := NewPool(sp.fn, nil, Options{Max: 1})
	t.Cleanup(func() { _ = p.Close() })
	l := acquire(t, p, "")
	proc := l.Process().(*fakeProc)
	p.AddSession(l.Key(), proc)
	l.Release()
	p.RemoveSession(l.Key(), proc)
	select {
	case <-proc.Done():
		t.Fatal("process closed without CloseWhenSessionless")
	case <-time.After(50 * time.Millisecond):
	}
}
