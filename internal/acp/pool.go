package acp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/dusto/tend/api"
)

// ErrPoolClosed is returned by Acquire after the pool has been closed.
var ErrPoolClosed = errors.New("acp: pool closed")

// ErrProcessGone is returned by AcquireOn when the target process is no longer
// in the pool (it crashed or was closed).
var ErrProcessGone = errors.New("acp: process no longer in pool")

// Process is the minimum a pooled ACP process must expose: a Done channel that
// closes when it exits, and Close to terminate it. *Client satisfies it.
type Process interface {
	Done() <-chan struct{}
	Close() error
}

// SpawnFunc creates and initializes a new process for key. The pool calls it
// when it needs another process for a {workspace, provider}, passing the ctx of
// the Acquire that triggered the spawn (see WorktreeRootFromContext).
type SpawnFunc func(ctx context.Context, key Key) (Process, error)

// worktreeRootKey types the spawn-context value carrying a worktree root.
type worktreeRootKey struct{}

// WithWorktreeRoot annotates ctx with the worktree root the session triggering a
// spawn operates in. A pool process is shared per {workspace, provider} across
// worktrees, so this is the root of whichever session first spawns it; per-session
// working directories are still set on each session/new. A SpawnFunc reads it to
// give the process a sensible startup cwd.
func WithWorktreeRoot(ctx context.Context, root string) context.Context {
	return context.WithValue(ctx, worktreeRootKey{}, root)
}

// WorktreeRootFromContext returns the worktree root set by WithWorktreeRoot, or
// "" if none was set.
func WorktreeRootFromContext(ctx context.Context) string {
	root, _ := ctx.Value(worktreeRootKey{}).(string)
	return root
}

// Emitter publishes events. *events.Store satisfies it.
type Emitter interface {
	Publish(api.Event) (api.Event, error)
}

// Key identifies a process pool: one per {workspace, provider}, plus
// WorktreeRoot when a sandboxed provider isolates each process to one worktree.
type Key struct {
	Workspace    api.WorkspaceID
	Provider     api.ProviderID
	WorktreeRoot string
}

func (k Key) matches(filter Key) bool {
	if k.Workspace != filter.Workspace || k.Provider != filter.Provider {
		return false
	}
	return filter.WorktreeRoot == "" || k.WorktreeRoot == filter.WorktreeRoot
}

// Options configures a Pool.
type Options struct {
	// Max is the most processes the pool keeps per key. Values < 1 mean 1.
	Max int
	// IdleTTL is how long an idle process is kept before eviction. 0 disables
	// time-based eviction.
	IdleTTL time.Duration
	// Now returns the current time; nil uses time.Now. Tests inject this to
	// drive idle eviction deterministically.
	Now func() time.Time
	// ConcurrentTurns reports whether a provider's processes accept several
	// in-flight session/prompt turns at once (one per session). When it returns
	// false (or is nil) a process runs one turn at a time, so the pool spreads
	// new sessions across processes up to Max to let their turns run in
	// parallel. When true, sessions are packed onto existing processes and
	// their turns overlap on the shared process.
	ConcurrentTurns func(api.ProviderID) bool
	// PartitionByWorktree, when non-nil and returning true for a provider,
	// includes the session's worktree root in the pool key so a sandboxed
	// process confined to worktree A is never reused for linked worktree B.
	// Local providers (returning false) keep workspace-level reuse.
	PartitionByWorktree func(api.ProviderID) bool
	// CloseWhenSessionless, when non-nil and returning true for a provider,
	// closes its process as soon as the last hosted session is removed (and no
	// turn is in flight), instead of waiting for idle eviction. Remote runners
	// with a single slot use this so another worktree can acquire the endpoint
	// immediately.
	CloseWhenSessionless func(api.ProviderID) bool
}

// Pool keeps long-lived ACP processes per {workspace, provider} and schedules
// in-flight turns onto them. A turn holds a Lease; a process with no leases is
// idle. Acquire reuses an idle process, spawns another up to Max, or blocks
// until one frees. AcquireForNewSession places a new session, spreading
// sessions across processes so their turns can run in parallel. By default a
// process serves one turn at a time; a provider configured for concurrent
// turns (Options.ConcurrentTurns) lets several overlap on one process. A
// crashed process is removed, every in-flight turn on it is failed, and
// stop/error events are emitted. A Pool is safe for concurrent use.
type Pool struct {
	spawn               SpawnFunc
	emit                Emitter
	max                 int
	ttl                 time.Duration
	now                 func() time.Time
	concurrent          func(api.ProviderID) bool
	partitionByWorktree func(api.ProviderID) bool
	closeSessionless    func(api.ProviderID) bool

	mu     sync.Mutex
	pools  map[Key]*keyPool
	closed bool

	wg       sync.WaitGroup // process crash watchers
	janitorD chan struct{}  // closed to stop the eviction janitor
}

type keyPool struct {
	procs  []*procEntry
	notify chan struct{} // closed to broadcast a state change, then replaced
}

func (kp *keyPool) broadcast() {
	close(kp.notify)
	kp.notify = make(chan struct{})
}

type procEntry struct {
	proc      Process
	inflight  int // leased turns; 0 means idle. >0 blocks eviction
	removed   bool
	retiring  bool // intentionally closed (evict/Close): no crash events
	idleSince time.Time
	// inflightSessions counts in-flight turns per session, for crash
	// attribution: every session with a turn on a crashed process gets
	// agent_error. Turns acquired without a session ("") are not tracked.
	inflightSessions map[api.SessionID]int
	sessions         int           // sessions hosted on this process; >0 blocks eviction
	closeIdle        bool          // close once sessionless and idle (see Options.CloseWhenSessionless)
	dead             chan struct{} // closed when the process leaves the pool
}

// begin records one more in-flight turn on e for sessionID.
func (e *procEntry) begin(sessionID api.SessionID) {
	e.inflight++
	if sessionID == "" {
		return
	}
	if e.inflightSessions == nil {
		e.inflightSessions = make(map[api.SessionID]int)
	}
	e.inflightSessions[sessionID]++
}

// end drops one in-flight turn for sessionID from e.
func (e *procEntry) end(sessionID api.SessionID) {
	if e.inflight > 0 {
		e.inflight--
	}
	if sessionID == "" {
		return
	}
	if n := e.inflightSessions[sessionID]; n > 1 {
		e.inflightSessions[sessionID] = n - 1
	} else {
		delete(e.inflightSessions, sessionID)
	}
}

// live reports whether e is a running process that may take new work.
func (e *procEntry) live() bool { return !e.removed && !e.retiring && e.proc != nil }

// NewPool returns a Pool that creates processes with spawn and emits crash
// events through emit (which may be nil to skip emission). It starts an idle
// eviction janitor when opts.IdleTTL > 0.
func NewPool(spawn SpawnFunc, emit Emitter, opts Options) *Pool {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	max := opts.Max
	if max < 1 {
		max = 1
	}
	concurrent := opts.ConcurrentTurns
	if concurrent == nil {
		concurrent = func(api.ProviderID) bool { return false }
	}
	p := &Pool{
		spawn:               spawn,
		emit:                emit,
		max:                 max,
		ttl:                 opts.IdleTTL,
		now:                 now,
		concurrent:          concurrent,
		partitionByWorktree: opts.PartitionByWorktree,
		closeSessionless:    opts.CloseWhenSessionless,
		pools:               make(map[Key]*keyPool),
		janitorD:            make(chan struct{}),
	}
	if p.ttl > 0 {
		go p.janitor()
	}
	return p
}

// Lease is a held process for one in-flight turn. Release frees the turn back
// to the pool; Done closes if the process leaves the pool (e.g. a crash) before
// the turn finishes.
type Lease struct {
	pool      *Pool
	key       Key
	e         *procEntry
	sessionID api.SessionID
	once      sync.Once
}

// Process returns the leased process.
func (l *Lease) Process() Process { return l.e.proc }

// Key returns the resolved pool key (including WorktreeRoot when partitioned)
// under which this process is tracked.
func (l *Lease) Key() Key { return l.key }

// Done closes if the underlying process leaves the pool before Release.
func (l *Lease) Done() <-chan struct{} { return l.e.dead }

// Release returns the process to the pool. It is idempotent.
func (l *Lease) Release() { l.once.Do(func() { l.pool.release(l.key, l.e, l.sessionID) }) }

// resolveKey normalizes key and attaches the context's worktree root when the
// pool partitions this provider by worktree.
func (p *Pool) resolveKey(ctx context.Context, key Key) Key {
	if key.WorktreeRoot == "" && p.partitionByWorktree != nil && p.partitionByWorktree(key.Provider) {
		if root := WorktreeRootFromContext(ctx); root != "" {
			key.WorktreeRoot = filepath.Clean(root)
		}
	} else if key.WorktreeRoot != "" {
		key.WorktreeRoot = filepath.Clean(key.WorktreeRoot)
	}
	return key
}

// Acquire obtains a process for a turn on behalf of sessionID, reusing an idle
// process for key, spawning another up to Max, or blocking until one frees or
// ctx is done.
func (p *Pool) Acquire(ctx context.Context, key Key, sessionID api.SessionID) (*Lease, error) {
	key = p.resolveKey(ctx, key)
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		kp := p.keyPoolLocked(key)

		if e := idleEntry(kp); e != nil {
			lease := p.leaseLocked(key, e, sessionID)
			p.mu.Unlock()
			return lease, nil
		}

		if len(kp.procs) < p.max {
			return p.spawnLocked(ctx, key, kp, sessionID, 0)
		}

		// At capacity with all processes busy: wait for a state change.
		wait := kp.notify
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// AcquireForNewSession picks the process a new session should live on and
// returns a Lease for the turn that creates it (session/new). The placement
// spreads sessions so their turns can run in parallel:
//
//  1. An idle process hosting no sessions (e.g. one pre-warmed by Start) is
//     reused rather than spawning a duplicate.
//  2. Otherwise, when the pool is below Max, no session-less process is still
//     spawning (one would be reused by step 1 once live), and the provider does
//     not take concurrent turns, a new process is spawned so the session gets
//     one to itself. This includes the case where a process hosts no sessions
//     but is busy (e.g. its last session stopped mid-request), so placement
//     never stalls behind it below Max. A concurrent-turns provider spawns only
//     when it has no process at all.
//  3. Otherwise (at Max, or the provider takes concurrent turns) an existing
//     process is shared. With concurrent turns the least-loaded live process
//     (fewest hosted sessions, idle preferred) is taken immediately. Without
//     them the idle process hosting the fewest sessions is used, so a placement
//     never stalls behind a busy process while another sits idle; when every
//     process is busy it waits for one to free.
//
// The chosen process is credited with the new session up front (as AddSession
// would), so concurrent placements see it as occupied and eviction cannot reap
// it before session/new returns. A caller whose session/new fails must undo the
// credit with RemoveSession before releasing the lease.
func (p *Pool) AcquireForNewSession(ctx context.Context, key Key) (*Lease, error) {
	key = p.resolveKey(ctx, key)
	concurrent := p.concurrent(key.Provider)
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		kp := p.keyPoolLocked(key)

		if e := emptyIdleEntry(kp); e != nil {
			e.sessions++
			lease := p.leaseLocked(key, e, "")
			p.mu.Unlock()
			return lease, nil
		}

		if len(kp.procs) < p.max && !hasPendingEmptySpawn(kp) && (!concurrent || activeCount(kp) == 0) {
			return p.spawnLocked(ctx, key, kp, "", 1)
		}

		if e := sharedEntry(kp, concurrent); e != nil {
			e.sessions++
			lease := p.leaseLocked(key, e, "")
			p.mu.Unlock()
			return lease, nil
		}

		// Every process is mid-turn (or a spawn is pending): wait for a state
		// change and re-evaluate the placement.
		wait := kp.notify
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// leaseLocked starts a turn on e for sessionID and returns its Lease. p.mu must
// be held.
func (p *Pool) leaseLocked(key Key, e *procEntry, sessionID api.SessionID) *Lease {
	e.begin(sessionID)
	return &Lease{pool: p, key: key, e: e, sessionID: sessionID}
}

// spawnLocked reserves a slot in kp for a new process that starts with one
// in-flight turn for sessionID and hosts sessions already-reserved sessions,
// spawns the process outside the lock, and returns the turn's Lease. It is
// called with p.mu held and returns with it released.
func (p *Pool) spawnLocked(ctx context.Context, key Key, kp *keyPool, sessionID api.SessionID, sessions int) (*Lease, error) {
	e := &procEntry{sessions: sessions, dead: make(chan struct{})}
	e.begin(sessionID)
	kp.procs = append(kp.procs, e) // reserve the slot before spawning
	p.mu.Unlock()

	proc, err := p.spawn(ctx, key)
	p.mu.Lock()
	if err != nil {
		p.removeLocked(kp, e)
		kp.broadcast()
		p.mu.Unlock()
		return nil, err
	}
	if p.closed {
		// Close ran during the spawn and could not see this process (e.proc was
		// still nil), so terminate it here rather than hand out a lease from a
		// closed pool.
		p.removeLocked(kp, e)
		p.mu.Unlock()
		_ = proc.Close()
		return nil, ErrPoolClosed
	}
	e.proc = proc
	p.watch(key, e)
	lease := &Lease{pool: p, key: key, e: e, sessionID: sessionID}
	kp.broadcast() // a live process joined; placements waiting on it re-evaluate
	p.mu.Unlock()
	p.emitStarted(key) // a process joined the pool, mirror of provider_stopped
	return lease, nil
}

// AcquireOn obtains a turn on a specific process and returns a Lease. It is how
// a pinned session runs a turn on its own process while the pool tracks it (so
// eviction never reaps a process mid-turn). Without concurrent turns it waits
// until proc has no in-flight turn, serializing turns per process; with them it
// takes the turn alongside other sessions' turns, but still waits while
// sessionID itself has a turn in flight (an ACP session handles one request at
// a time, e.g. session/set_model must not overlap that session's prompt). It
// returns ErrProcessGone if proc has left the pool.
func (p *Pool) AcquireOn(ctx context.Context, key Key, proc Process, sessionID api.SessionID) (*Lease, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		kp := p.pools[key]
		e := findEntry(kp, proc)
		if e == nil {
			p.mu.Unlock()
			return nil, ErrProcessGone
		}
		if e.inflight == 0 || (p.concurrent(key.Provider) && (sessionID == "" || e.inflightSessions[sessionID] == 0)) {
			lease := p.leaseLocked(key, e, sessionID)
			p.mu.Unlock()
			return lease, nil
		}
		wait := kp.notify
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// AddSession records that proc now hosts another session, so idle eviction will
// not reap it while sessions remain. RemoveSession is the inverse.
func (p *Pool) AddSession(key Key, proc Process) { p.adjustSessions(key, proc, +1) }

// RemoveSession drops one hosted-session count from proc and wakes pending
// placements so they re-evaluate against the new load.
func (p *Pool) RemoveSession(key Key, proc Process) { p.adjustSessions(key, proc, -1) }

func (p *Pool) adjustSessions(key Key, proc Process, delta int) {
	p.mu.Lock()
	var toClose Process
	kp := p.pools[key]
	if e := findEntry(kp, proc); e != nil {
		e.sessions += delta
		if e.sessions < 0 {
			e.sessions = 0
		}
		if delta < 0 {
			if e.sessions == 0 && p.closeSessionless != nil && p.closeSessionless(key.Provider) {
				e.closeIdle = true
				toClose = p.retireIfSessionlessLocked(e)
			}
			kp.broadcast()
		}
	}
	p.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close() // the watcher removes the entry silently (retiring)
	}
}

// retireIfSessionlessLocked marks e retiring and returns its process to close
// when it is flagged closeIdle, hosts no sessions, and is not serving a turn.
func (p *Pool) retireIfSessionlessLocked(e *procEntry) Process {
	if !e.closeIdle || e.sessions > 0 || e.inflight > 0 || !e.live() {
		return nil
	}
	e.retiring = true
	return e.proc
}

// RunningFor reports how many live processes the pool holds for key (excluding
// ones that have left or are being intentionally retired). When
// key.WorktreeRoot is empty, it sums across all worktree-partitioned pools for
// {key.Workspace, key.Provider}.
func (p *Pool) RunningFor(key Key) int {
	if key.WorktreeRoot != "" {
		key.WorktreeRoot = filepath.Clean(key.WorktreeRoot)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for k, kp := range p.pools {
		if !k.matches(key) {
			continue
		}
		for _, e := range kp.procs {
			if e.live() {
				n++
			}
		}
	}
	return n
}

// Seen reports whether the pool has ever held a process pool for key — that is,
// whether the daemon has tried to run the provider for the workspace (even if
// none is live now). It distinguishes a provider that stopped from one that was
// never started, and never creates a pool as a side effect. When
// key.WorktreeRoot is empty, any worktree-partitioned pool for the workspace
// and provider matches.
func (p *Pool) Seen(key Key) bool {
	if key.WorktreeRoot != "" {
		key.WorktreeRoot = filepath.Clean(key.WorktreeRoot)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.pools {
		if k.matches(key) {
			return true
		}
	}
	return false
}

// Start warms key: it ensures the pool holds at least one process for it,
// spawning one (which emits provider_started) when none exists. It is a no-op
// when a process — busy, idle, or still spawning — already exists. Use it to
// pre-spawn a provider rather than waiting for the first turn to spawn it lazily.
func (p *Pool) Start(ctx context.Context, key Key) error {
	key = p.resolveKey(ctx, key)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrPoolClosed
	}
	kp := p.keyPoolLocked(key)
	if activeCount(kp) > 0 {
		p.mu.Unlock()
		return nil
	}
	// Reserve and spawn under the same lock acquisition as the check, so a
	// concurrent Start or Acquire sees the pending slot; releasing the lease
	// leaves the process idle in the pool.
	lease, err := p.spawnLocked(ctx, key, kp, "", 0)
	if err != nil {
		return err
	}
	lease.Release()
	return nil
}

// StopKey terminates every live process the pool holds for key and returns the
// count it closed. The processes leave the pool through the normal exit path, so
// each emits provider_stopped (and fails any in-flight turn with agent_error) —
// stopping a provider is observed exactly like it crashing. When
// key.WorktreeRoot is empty, it stops processes across all worktrees for
// {key.Workspace, key.Provider}.
func (p *Pool) StopKey(key Key) int {
	if key.WorktreeRoot != "" {
		key.WorktreeRoot = filepath.Clean(key.WorktreeRoot)
	}
	p.mu.Lock()
	var procs []Process
	for k, kp := range p.pools {
		if !k.matches(key) {
			continue
		}
		for _, e := range kp.procs {
			if e.live() {
				procs = append(procs, e.proc)
			}
		}
	}
	p.mu.Unlock()
	for _, proc := range procs {
		_ = proc.Close() // the watcher removes the entry and emits provider_stopped
	}
	return len(procs)
}

// Close terminates all processes and stops the pool. Subsequent Acquire calls
// return ErrPoolClosed. It waits for crash watchers to finish.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	close(p.janitorD)
	var procs []Process
	for _, kp := range p.pools {
		for _, e := range kp.procs {
			e.retiring = true
			if e.proc != nil {
				procs = append(procs, e.proc)
			}
		}
		kp.broadcast() // wake any waiters so they observe closed
	}
	p.mu.Unlock()

	for _, proc := range procs {
		_ = proc.Close()
	}
	p.wg.Wait()
	return nil
}

func (p *Pool) release(key Key, e *procEntry, sessionID api.SessionID) {
	p.mu.Lock()
	if e.removed {
		p.mu.Unlock()
		return
	}
	select {
	case <-e.proc.Done():
		// The process exited and its watcher has not yet removed the entry.
		// Leave the turn recorded: a turn usually ends because its process died
		// (the call fails), and dropping it here would race the watcher out of
		// emitting agent_error for this session.
		p.mu.Unlock()
		return
	default:
	}
	e.end(sessionID)
	var toClose Process
	if e.inflight == 0 {
		e.idleSince = p.now()
		toClose = p.retireIfSessionlessLocked(e)
	}
	if kp := p.pools[key]; kp != nil {
		kp.broadcast()
	}
	p.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

// watch removes the entry and fails its in-flight turns when the process exits,
// emitting provider_stopped plus agent_error for every session with a turn on
// it, unless the exit was an intentional retirement.
func (p *Pool) watch(key Key, e *procEntry) {
	proc := e.proc
	p.wg.Go(func() {
		<-proc.Done()

		p.mu.Lock()
		kp := p.pools[key]
		if kp != nil {
			p.removeLocked(kp, e)
			kp.broadcast() // a slot freed; wake waiters to spawn a replacement
		}
		retiring := e.retiring
		sessions := make([]api.SessionID, 0, len(e.inflightSessions))
		for id := range e.inflightSessions {
			sessions = append(sessions, id)
		}
		p.mu.Unlock()

		close(e.dead) // fail every in-flight lease
		if retiring {
			return
		}
		p.emitStopped(key, "provider process exited")
		slices.Sort(sessions) // deterministic emission order
		for _, id := range sessions {
			p.emitAgentError(id, "provider process exited mid-turn")
		}
	})
}

// evictIdle closes idle processes whose idle time has reached the TTL. It is the
// janitor's unit of work and is called directly by tests.
func (p *Pool) evictIdle() {
	if p.ttl <= 0 {
		return
	}
	p.mu.Lock()
	now := p.now()
	var toClose []Process
	for _, kp := range p.pools {
		for _, e := range kp.procs {
			// Never evict a process that is busy, already retiring, or still
			// hosting sessions (evicting it would fail those sessions).
			if e.inflight == 0 && e.live() && e.sessions == 0 && now.Sub(e.idleSince) >= p.ttl {
				e.retiring = true
				toClose = append(toClose, e.proc)
			}
		}
	}
	p.mu.Unlock()
	for _, proc := range toClose {
		_ = proc.Close() // the watcher removes the entry silently (retiring)
	}
}

func (p *Pool) janitor() {
	t := time.NewTicker(p.ttl)
	defer t.Stop()
	for {
		select {
		case <-p.janitorD:
			return
		case <-t.C:
			p.evictIdle()
		}
	}
}

func (p *Pool) keyPoolLocked(key Key) *keyPool {
	kp := p.pools[key]
	if kp == nil {
		kp = &keyPool{notify: make(chan struct{})}
		p.pools[key] = kp
	}
	return kp
}

func (p *Pool) removeLocked(kp *keyPool, e *procEntry) {
	if e.removed {
		return
	}
	e.removed = true
	for i, x := range kp.procs {
		if x == e {
			kp.procs = append(kp.procs[:i], kp.procs[i+1:]...)
			break
		}
	}
}

func findEntry(kp *keyPool, proc Process) *procEntry {
	if kp == nil {
		return nil
	}
	for _, e := range kp.procs {
		if e.proc == proc {
			return e
		}
	}
	return nil
}

func idleEntry(kp *keyPool) *procEntry {
	for _, e := range kp.procs {
		// A retiring entry is being intentionally closed; never lease it (its
		// exit is silent, so a turn assigned to it would fail without events).
		if e.inflight == 0 && e.live() {
			return e
		}
	}
	return nil
}

// emptyIdleEntry returns a live, idle process that hosts no sessions, or nil.
func emptyIdleEntry(kp *keyPool) *procEntry {
	for _, e := range kp.procs {
		if e.inflight == 0 && e.sessions == 0 && e.live() {
			return e
		}
	}
	return nil
}

// hasPendingEmptySpawn reports whether kp has a process still spawning that
// hosts no sessions (e.g. one being warmed by Start). Once live and idle it is
// reused by a new session, so a placement waits for it rather than spawning a
// duplicate beside it.
func hasPendingEmptySpawn(kp *keyPool) bool {
	for _, e := range kp.procs {
		if e.proc == nil && !e.retiring && !e.removed && e.sessions == 0 {
			return true
		}
	}
	return false
}

// activeCount reports how many processes in kp are live or still spawning
// (that is, not being retired).
func activeCount(kp *keyPool) int {
	n := 0
	for _, e := range kp.procs {
		if !e.retiring && !e.removed {
			n++
		}
	}
	return n
}

// sharedEntry picks the existing process a new session should share when no
// new process is spawned for it: with concurrent turns the least-loaded live
// process, otherwise the least-loaded idle one (nil when all are busy).
func sharedEntry(kp *keyPool, concurrent bool) *procEntry {
	if concurrent {
		return leastLoadedEntry(kp)
	}
	return leastLoadedIdleEntry(kp)
}

// leastLoadedIdleEntry returns the live, idle process hosting the fewest
// sessions, or nil when none is idle.
func leastLoadedIdleEntry(kp *keyPool) *procEntry {
	var best *procEntry
	for _, e := range kp.procs {
		if e.live() && e.inflight == 0 && (best == nil || e.sessions < best.sessions) {
			best = e
		}
	}
	return best
}

// leastLoadedEntry returns the live process hosting the fewest sessions,
// preferring an idle one among equals, or nil when none is live.
func leastLoadedEntry(kp *keyPool) *procEntry {
	var best *procEntry
	for _, e := range kp.procs {
		if !e.live() {
			continue
		}
		if best == nil || cmp.Or(
			cmp.Compare(e.sessions, best.sessions),
			cmp.Compare(min(e.inflight, 1), min(best.inflight, 1)),
		) < 0 {
			best = e
		}
	}
	return best
}

// emitStarted publishes provider_started on the workspace stream: a provider
// joining the pool is a repo-wide event, shared by all worktrees.
func (p *Pool) emitStarted(key Key) {
	if p.emit == nil {
		return
	}
	payload, _ := json.Marshal(api.ProviderStarted{ProviderID: key.Provider})
	_, _ = p.emit.Publish(api.Event{
		StreamID: api.WorkspaceStream(key.Workspace),
		Scope:    api.ScopeWorkspace,
		Type:     "provider_started",
		Payload:  payload,
	})
}

// emitStopped publishes provider_stopped on the workspace stream: a provider
// leaving the pool is a repo-wide event, shared by all worktrees.
func (p *Pool) emitStopped(key Key, reason string) {
	if p.emit == nil {
		return
	}
	payload, _ := json.Marshal(api.ProviderStopped{ProviderID: key.Provider, Reason: reason})
	_, _ = p.emit.Publish(api.Event{
		StreamID: api.WorkspaceStream(key.Workspace),
		Scope:    api.ScopeWorkspace,
		Type:     "provider_stopped",
		Payload:  payload,
	})
}

func (p *Pool) emitAgentError(session api.SessionID, msg string) {
	if p.emit == nil {
		return
	}
	payload, _ := json.Marshal(api.AgentError{SessionID: session, Message: msg})
	_, _ = p.emit.Publish(api.Event{
		StreamID: api.SessionStream(session),
		Scope:    api.ScopeSession,
		Type:     "agent_error",
		Payload:  payload,
	})
}
