package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	defaultVersionedMaxPooledExecutors = 16
	defaultVersionedExecutorIdleTTL    = 10 * time.Minute
)

var (
	// errVersionedResolversPending is retained so pre-implementation regression
	// tests can detect the unimplemented baseline. Implementations never return it.
	errVersionedResolversPending = errors.New("nib worker: versioned plugin resolvers are not implemented")
	errVersionedResolverClosed   = errors.New("nib worker: versioned executor resolver closed")
	errVersionedPoolFull         = errors.New("nib worker: versioned executor pool capacity exhausted")
	// ErrVersionedExecutorUnavailable reports a verified executor that could not
	// be acquired (offline cache miss, digest mismatch, or handshake failure).
	ErrVersionedExecutorUnavailable = errors.New("nib worker: versioned executor unavailable")
)

// VersionedProcessLauncher starts a verified plugin binary and returns a live
// executor whose handshake has completed.
type VersionedProcessLauncher func(ctx context.Context, binary string) (executor.TaskExecutor, error)

// VersionedExecutorOptions configures the verified cache and process pool.
type VersionedExecutorOptions struct {
	Cache              *installer.CacheStore
	MaxPooledExecutors int
	IdleTTL            time.Duration
	Clock              func() time.Time
	Launcher           VersionedProcessLauncher
}

type versionedExecutorKey struct {
	namespace string
	source    string
	version   string
	sha256    string
}

// allowedSourceSet is an immutable, precompiled path-boundary allowlist so
// admission under worker locks never scans the configured grant list.
type allowedSourceSet struct {
	exact map[string]struct{}
}

func compileAllowedSourceSet(raw []string, requireNonEmpty bool) (*allowedSourceSet, error) {
	if len(raw) == 0 {
		if requireNonEmpty {
			return nil, errors.New("plugin trust policy requires at least one allowed source")
		}
		return &allowedSourceSet{exact: map[string]struct{}{}}, nil
	}
	exact := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		canonical, err := model.NormalizePluginSource(entry)
		if err != nil {
			return nil, fmt.Errorf("allowed source %q: %w", entry, err)
		}
		exact[canonical] = struct{}{}
	}
	return &allowedSourceSet{exact: exact}, nil
}

// matches reports whether canonical source equals an allowed source or lies
// under it at a path-segment boundary. Work is bounded by source segments.
func (s *allowedSourceSet) matches(canonical string) bool {
	if s == nil || canonical == "" || len(s.exact) == 0 {
		return false
	}
	if _, ok := s.exact[canonical]; ok {
		return true
	}
	for index := 0; index < len(canonical); index++ {
		if canonical[index] == '/' {
			if _, ok := s.exact[canonical[:index]]; ok {
				return true
			}
		}
	}
	return false
}

type pooledExecutorEntry struct {
	key          versionedExecutorKey
	exec         executor.TaskExecutor
	refs         int
	idleSince    time.Time
	starting     bool
	closed       bool
	ready        chan struct{}
	launchCancel context.CancelFunc
	launchDone   chan struct{}

	idleTimer    *time.Timer
	idleGen      uint64
	retiring     bool
	closeStarted bool
	closeForce   bool
	closeDone    chan struct{}
	closeCancel  context.CancelFunc
}

// VersionedExecutorResolver is the admission and lifecycle boundary for pooled executors.
type VersionedExecutorResolver struct {
	cache          *installer.CacheStore
	maxPooled      int
	idleTTL        time.Duration
	clock          func() time.Time
	launcher       VersionedProcessLauncher
	allowedSources *allowedSourceSet
	policyErr      error

	mu          sync.Mutex
	entries     map[versionedExecutorKey]*pooledExecutorEntry
	retiring    map[*pooledExecutorEntry]struct{}
	closed      bool
	epochCtx    context.Context
	epochCancel context.CancelFunc
}

func NewVersionedExecutorResolver(opts VersionedExecutorOptions) *VersionedExecutorResolver {
	maxPooled := opts.MaxPooledExecutors
	if maxPooled <= 0 {
		maxPooled = defaultVersionedMaxPooledExecutors
	}
	idleTTL := opts.IdleTTL
	if idleTTL <= 0 {
		idleTTL = defaultVersionedExecutorIdleTTL
	}
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	allowed, policyErr := compileAllowedExecutorSources(opts.Cache)
	epochCtx, epochCancel := context.WithCancel(context.Background())
	return &VersionedExecutorResolver{
		cache:          opts.Cache,
		maxPooled:      maxPooled,
		idleTTL:        idleTTL,
		clock:          clock,
		launcher:       opts.Launcher,
		allowedSources: allowed,
		policyErr:      policyErr,
		entries:        make(map[versionedExecutorKey]*pooledExecutorEntry),
		retiring:       make(map[*pooledExecutorEntry]struct{}),
		epochCtx:       epochCtx,
		epochCancel:    epochCancel,
	}
}

func compileAllowedExecutorSources(cache *installer.CacheStore) (*allowedSourceSet, error) {
	if cache == nil {
		return nil, errors.New("nib worker: versioned executor cache is unavailable")
	}
	return compileAllowedSourceSet(cache.Policy.AllowedSources, true)
}

func (r *VersionedExecutorResolver) now() time.Time {
	if r == nil || r.clock == nil {
		return time.Now().UTC()
	}
	return r.clock()
}

// MaxPooledExecutors reports the hard live-process bound enforced by the pool.
func (r *VersionedExecutorResolver) MaxPooledExecutors() int {
	if r == nil {
		return 0
	}
	return r.maxPooled
}

// HasAllowedExecutorSources reports whether versioned executor admission is
// enabled by a usable, non-empty source allowlist.
func (r *VersionedExecutorResolver) HasAllowedExecutorSources() bool {
	return r != nil && r.policyErr == nil && r.allowedSources != nil && len(r.allowedSources.exact) > 0
}

// CanAdmit performs the pure in-memory trust-policy and local-platform check.
// It never touches the cache directory or network, and its locked work is
// bounded by the source header and the single local-platform asset.
func (r *VersionedExecutorResolver) CanAdmit(ref *model.PluginRef) error {
	if r == nil || r.cache == nil {
		return errors.New("nib worker: versioned executor cache is unavailable")
	}
	if ref == nil {
		return errors.New("nib worker: executor plugin ref is required")
	}
	if r.policyErr != nil {
		return r.policyErr
	}
	canonical, err := model.NormalizePluginSource(ref.Source)
	if err != nil {
		return err
	}
	if !r.allowedSources.matches(canonical) {
		return fmt.Errorf("nib worker: executor source %q is not allowed", ref.Source)
	}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	asset, ok := ref.Assets[platform]
	if !ok {
		return fmt.Errorf("plugin %q %s has no asset for platform %q", ref.Source, ref.Version, platform)
	}
	local := model.PluginRef{
		Source:  ref.Source,
		Version: ref.Version,
		Assets:  map[string]model.PluginAsset{platform: asset},
	}
	return local.Validate()
}

// Acquire verifies the pinned binary through the cache and returns a pooled
// executor process isolated by (namespace, source, version, sha256). The
// returned release function must be called exactly once when the lease ends.
func (r *VersionedExecutorResolver) Acquire(ctx context.Context, namespace string, ref *model.PluginRef) (executor.TaskExecutor, func(), error) {
	exec, release, err := r.acquire(ctx, namespace, ref)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrVersionedExecutorUnavailable, err)
	}
	return exec, release, nil
}

func (r *VersionedExecutorResolver) acquire(ctx context.Context, namespace string, ref *model.PluginRef) (executor.TaskExecutor, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key, err := r.admissionKey(namespace, ref)
	if err != nil {
		return nil, nil, err
	}
	epoch, err := r.currentEpoch()
	if err != nil {
		return nil, nil, err
	}

	workCtx, workCancel := context.WithCancel(ctx)
	defer workCancel()
	stopEpoch := context.AfterFunc(epoch, workCancel)
	defer stopEpoch()

	// Revalidate the pinned digest on every acquisition, including warm cache
	// hits and pooled reuse. Disk and network I/O run outside resolver.mu.
	binary, err := r.cache.Ensure(workCtx, *ref, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, nil, err
	}
	return r.acquirePooled(workCtx, epoch, key, binary)
}

func (r *VersionedExecutorResolver) admissionKey(namespace string, ref *model.PluginRef) (versionedExecutorKey, error) {
	if err := r.CanAdmit(ref); err != nil {
		return versionedExecutorKey{}, err
	}
	if err := ref.Validate(); err != nil {
		return versionedExecutorKey{}, err
	}
	if strings.TrimSpace(namespace) == "" {
		return versionedExecutorKey{}, errors.New("nib worker: executor namespace is required")
	}
	canonical, err := model.NormalizePluginSource(ref.Source)
	if err != nil {
		return versionedExecutorKey{}, err
	}
	asset, err := ref.AssetForPlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return versionedExecutorKey{}, err
	}
	return versionedExecutorKey{
		namespace: namespace,
		source:    canonical,
		version:   ref.Version,
		sha256:    asset.SHA256,
	}, nil
}

func (r *VersionedExecutorResolver) currentEpoch() (context.Context, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errVersionedResolverClosed
	}
	return r.epochCtx, nil
}

type poolAcquireAttempt struct {
	exec        executor.TaskExecutor
	release     func()
	ready       chan struct{}
	retire      []*pooledExecutorEntry
	awaitRetire []<-chan struct{}
	waitRetire  bool
	newEntry    *pooledExecutorEntry
	retry       bool
}

func acquisitionContextErr(workCtx, epoch context.Context) error {
	if err := workCtx.Err(); err != nil {
		return err
	}
	return epoch.Err()
}

func (r *VersionedExecutorResolver) acquirePooled(workCtx, epoch context.Context, key versionedExecutorKey, binary string) (executor.TaskExecutor, func(), error) {
	for {
		if err := acquisitionContextErr(workCtx, epoch); err != nil {
			return nil, nil, err
		}
		attempt, err := r.nextPoolAttempt(epoch, key)
		if err != nil {
			return nil, nil, err
		}
		if len(attempt.retire) > 0 {
			if err := r.handleRetirementAttempt(workCtx, attempt.retire, attempt.waitRetire); err != nil {
				return nil, nil, err
			}
			continue
		}
		if len(attempt.awaitRetire) > 0 {
			if err := waitForAnyRetirement(workCtx, attempt.awaitRetire); err != nil {
				return nil, nil, err
			}
			continue
		}
		if attempt.retry {
			continue
		}
		if attempt.ready != nil {
			if err := waitForPoolReady(workCtx, attempt.ready); err != nil {
				return nil, nil, err
			}
			continue
		}
		if attempt.newEntry != nil {
			return r.launch(workCtx, epoch, binary, attempt.newEntry)
		}
		return r.finishPooledAttempt(workCtx, epoch, attempt)
	}
}

func (r *VersionedExecutorResolver) handleRetirementAttempt(workCtx context.Context, entries []*pooledExecutorEntry, wait bool) error {
	for _, entry := range entries {
		go r.runRetirement(entry)
	}
	if !wait {
		return nil
	}
	return r.waitRetirements(workCtx, entries)
}

func (r *VersionedExecutorResolver) finishPooledAttempt(workCtx, epoch context.Context, attempt poolAcquireAttempt) (executor.TaskExecutor, func(), error) {
	if err := acquisitionContextErr(workCtx, epoch); err != nil {
		if attempt.release != nil {
			attempt.release()
		}
		return nil, nil, err
	}
	return attempt.exec, attempt.release, nil
}

func (r *VersionedExecutorResolver) nextPoolAttempt(epoch context.Context, key versionedExecutorKey) (poolAcquireAttempt, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return poolAcquireAttempt{}, errVersionedResolverClosed
	}
	if err := epoch.Err(); err != nil {
		r.mu.Unlock()
		return poolAcquireAttempt{}, err
	}
	if expired := r.reapExpiredLocked(r.now()); len(expired) > 0 {
		r.mu.Unlock()
		return poolAcquireAttempt{retire: expired, waitRetire: true}, nil
	}
	if entry, ok := r.entries[key]; ok {
		return r.reuseEntryLocked(entry), nil
	}
	if r.liveCountLocked() >= r.maxPooled {
		if victim := r.evictOldestIdleLocked(); victim != nil {
			r.mu.Unlock()
			return poolAcquireAttempt{retire: []*pooledExecutorEntry{victim}, waitRetire: true}, nil
		}
		if waiters := r.retiringWaitersLocked(); len(waiters) > 0 {
			r.mu.Unlock()
			return poolAcquireAttempt{awaitRetire: waiters}, nil
		}
		r.mu.Unlock()
		return poolAcquireAttempt{}, errVersionedPoolFull
	}
	entry := &pooledExecutorEntry{
		key:        key,
		refs:       1,
		starting:   true,
		ready:      make(chan struct{}),
		launchDone: make(chan struct{}),
	}
	r.entries[key] = entry
	r.mu.Unlock()
	return poolAcquireAttempt{newEntry: entry}, nil
}

func (r *VersionedExecutorResolver) liveCountLocked() int {
	return len(r.entries) + len(r.retiring)
}

func (r *VersionedExecutorResolver) retiringWaitersLocked() []<-chan struct{} {
	if len(r.retiring) == 0 {
		return nil
	}
	waiters := make([]<-chan struct{}, 0, len(r.retiring))
	for entry := range r.retiring {
		if entry != nil && entry.closeDone != nil {
			waiters = append(waiters, entry.closeDone)
		}
	}
	return waiters
}

func (r *VersionedExecutorResolver) reuseEntryLocked(entry *pooledExecutorEntry) poolAcquireAttempt {
	if entry.starting {
		ready := entry.ready
		r.mu.Unlock()
		return poolAcquireAttempt{ready: ready}
	}
	if entry.closed || entry.exec == nil {
		delete(r.entries, entry.key)
		r.mu.Unlock()
		return poolAcquireAttempt{retry: true}
	}
	if !executorAlive(entry.exec) {
		if r.beginRetireLocked(entry) {
			r.mu.Unlock()
			return poolAcquireAttempt{retire: []*pooledExecutorEntry{entry}, waitRetire: true}
		}
		r.mu.Unlock()
		return poolAcquireAttempt{retry: true}
	}
	if entry.idleTimer != nil {
		entry.idleTimer.Stop()
		entry.idleTimer = nil
	}
	entry.idleGen++
	entry.idleSince = time.Time{}
	entry.refs++
	exec := entry.exec
	r.mu.Unlock()
	return poolAcquireAttempt{exec: exec, release: r.releaseFunc(entry)}
}

func executorAlive(exec executor.TaskExecutor) bool {
	if exec == nil {
		return false
	}
	liveness, ok := exec.(interface{ SupportedExecutors() []string })
	if !ok {
		return true
	}
	return len(liveness.SupportedExecutors()) > 0
}

func waitForPoolReady(ctx context.Context, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func waitForAnyRetirement(ctx context.Context, waiters []<-chan struct{}) error {
	if len(waiters) == 0 {
		return nil
	}
	if len(waiters) == 1 {
		select {
		case <-waiters[0]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ready := make(chan struct{}, 1)
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var watchers sync.WaitGroup
	for _, done := range waiters {
		watchers.Add(1)
		go func(done <-chan struct{}) {
			defer watchers.Done()
			select {
			case <-done:
				select {
				case ready <- struct{}{}:
				default:
				}
			case <-waitCtx.Done():
			}
		}(done)
	}
	select {
	case <-ready:
		cancel()
		watchers.Wait()
		return nil
	case <-ctx.Done():
		cancel()
		watchers.Wait()
		return ctx.Err()
	}
}

func (r *VersionedExecutorResolver) launch(ctx context.Context, epoch context.Context, binary string, entry *pooledExecutorEntry) (executor.TaskExecutor, func(), error) {
	launchCtx, launchCancel := context.WithCancel(ctx)
	r.mu.Lock()
	if r.closed || entry.closed || epoch.Err() != nil {
		launchErr := errVersionedResolverClosed
		if epoch.Err() != nil {
			launchErr = epoch.Err()
		}
		r.mu.Unlock()
		launchCancel()
		r.finishLaunch(entry, nil, launchErr)
		return nil, nil, launchErr
	}
	entry.launchCancel = launchCancel
	r.mu.Unlock()

	if r.launcher == nil {
		launchCancel()
		err := errors.New("nib worker: versioned process executor launcher is not configured")
		r.finishLaunch(entry, nil, err)
		return nil, nil, err
	}
	proc, err := r.launcher(launchCtx, binary)
	if err != nil {
		launchCancel()
		r.finishLaunch(entry, nil, err)
		return nil, nil, err
	}
	if ctxErr := launchCtx.Err(); ctxErr != nil {
		launchCancel()
		r.finishLaunch(entry, proc, ctxErr)
		return nil, nil, ctxErr
	}
	launchCancel()
	r.finishLaunch(entry, proc, nil)
	r.mu.Lock()
	closed := entry.closed || r.closed || r.entries[entry.key] != entry
	r.mu.Unlock()
	if closed {
		return nil, nil, errVersionedResolverClosed
	}
	return proc, r.releaseFunc(entry), nil
}

func (r *VersionedExecutorResolver) finishLaunch(entry *pooledExecutorEntry, exec executor.TaskExecutor, launchErr error) {
	var toClose executor.TaskExecutor
	var closeCtx context.Context
	var closeCancel context.CancelFunc
	r.mu.Lock()
	if launchErr != nil || r.launchShutdownLocked(entry) {
		toClose, closeCtx, closeCancel = r.prepareFailedLaunchLocked(entry, exec)
	} else {
		entry.exec = exec
		entry.starting = false
	}
	r.signalLaunchSettledLocked(entry)
	r.mu.Unlock()

	if toClose != nil {
		r.closeDetachedLaunch(entry, toClose, closeCtx, closeCancel)
	}
}

func (r *VersionedExecutorResolver) launchShutdownLocked(entry *pooledExecutorEntry) bool {
	return entry.closed || r.closed || r.entries[entry.key] != entry
}

func (r *VersionedExecutorResolver) prepareFailedLaunchLocked(entry *pooledExecutorEntry, exec executor.TaskExecutor) (executor.TaskExecutor, context.Context, context.CancelFunc) {
	if r.entries[entry.key] == entry {
		delete(r.entries, entry.key)
	}
	entry.closed = true
	entry.starting = false
	if exec == nil {
		return nil, nil, nil
	}
	if entry.retiring {
		if _, active := r.retiring[entry]; active {
			// An existing retirement goroutine owns closeDone and will close
			// this process after launchDone wakes it.
			entry.exec = exec
			return nil, nil, nil
		}
	}
	// No retirement goroutine tracks this process yet. Account for it in
	// retiring capacity while closing outside r.mu.
	entry.retiring = true
	entry.closeStarted = true
	if entry.closeDone == nil {
		entry.closeDone = make(chan struct{})
	}
	if r.retiring == nil {
		r.retiring = make(map[*pooledExecutorEntry]struct{})
	}
	r.retiring[entry] = struct{}{}
	closeCtx, closeCancel := newRetirementContext(entry.closeForce)
	entry.closeCancel = closeCancel
	return exec, closeCtx, closeCancel
}

func (r *VersionedExecutorResolver) signalLaunchSettledLocked(entry *pooledExecutorEntry) {
	entry.launchCancel = nil
	if entry.ready != nil {
		close(entry.ready)
		entry.ready = nil
	}
	if entry.launchDone != nil {
		close(entry.launchDone)
		entry.launchDone = nil
	}
}

func (r *VersionedExecutorResolver) closeDetachedLaunch(entry *pooledExecutorEntry, exec executor.TaskExecutor, closeCtx context.Context, closeCancel context.CancelFunc) {
	r.closeExecutorContext(exec, closeCtx)
	if closeCancel != nil {
		closeCancel()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry.closeCancel = nil
	delete(r.retiring, entry)
	if entry.closeDone != nil {
		close(entry.closeDone)
		entry.closeDone = nil
	}
}

func (r *VersionedExecutorResolver) releaseFunc(entry *pooledExecutorEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if entry.refs > 0 {
				entry.refs--
			}
			if entry.refs == 0 && !entry.closed && !entry.starting && !entry.retiring {
				entry.idleSince = r.now()
				entry.idleGen++
				r.scheduleIdleTimerLocked(entry, entry.idleGen)
			}
		})
	}
}

func (r *VersionedExecutorResolver) scheduleIdleTimerLocked(entry *pooledExecutorEntry, gen uint64) {
	if r.idleTTL <= 0 || r.closed {
		return
	}
	if entry.idleTimer != nil {
		entry.idleTimer.Stop()
	}
	entry.idleTimer = time.AfterFunc(r.idleTTL, func() { r.onIdleTimer(entry, gen) })
}

func (r *VersionedExecutorResolver) onIdleTimer(entry *pooledExecutorEntry, gen uint64) {
	var start bool
	r.mu.Lock()
	if r.closed || entry == nil || entry.closed || entry.retiring || entry.starting ||
		entry.refs > 0 || entry.idleGen != gen || entry.idleSince.IsZero() {
		r.mu.Unlock()
		return
	}
	elapsed := r.now().Sub(entry.idleSince)
	if elapsed < r.idleTTL {
		remaining := r.idleTTL - elapsed
		if remaining < time.Millisecond {
			remaining = time.Millisecond
		}
		entry.idleTimer = time.AfterFunc(remaining, func() { r.onIdleTimer(entry, gen) })
		r.mu.Unlock()
		return
	}
	entry.idleTimer = nil
	start = r.beginRetireLocked(entry)
	r.mu.Unlock()
	if start {
		go r.runRetirement(entry)
	}
}

func (r *VersionedExecutorResolver) beginRetireLocked(entry *pooledExecutorEntry) bool {
	if entry == nil {
		return false
	}
	if entry.idleTimer != nil {
		entry.idleTimer.Stop()
		entry.idleTimer = nil
	}
	entry.idleGen++
	if r.entries[entry.key] == entry {
		delete(r.entries, entry.key)
	}
	entry.closed = true
	if entry.retiring {
		return false
	}
	entry.retiring = true
	if entry.closeDone == nil {
		entry.closeDone = make(chan struct{})
	}
	if entry.launchCancel != nil {
		entry.launchCancel()
	}
	if r.retiring == nil {
		r.retiring = make(map[*pooledExecutorEntry]struct{})
	}
	r.retiring[entry] = struct{}{}
	if entry.closeStarted {
		return false
	}
	entry.closeStarted = true
	return true
}

func (r *VersionedExecutorResolver) runRetirement(entry *pooledExecutorEntry) {
	if entry == nil {
		return
	}
	r.mu.Lock()
	starting := entry.starting
	launchDone := entry.launchDone
	r.mu.Unlock()
	if starting && launchDone != nil {
		// Keep this entry in retiring accountability until the launch settles
		// (finishLaunch hands the process back or releases it). Teardown waiters
		// still bound themselves with their supplied context.
		<-launchDone
	}

	r.mu.Lock()
	exec := entry.exec
	entry.exec = nil
	force := entry.closeForce
	r.mu.Unlock()

	ctx, cancel := newRetirementContext(force)
	r.mu.Lock()
	entry.closeCancel = cancel
	if entry.closeForce {
		cancel()
	}
	r.mu.Unlock()
	if exec != nil {
		r.closeExecutorContext(exec, ctx)
	}
	cancel()

	r.mu.Lock()
	entry.closeCancel = nil
	delete(r.retiring, entry)
	if entry.closeDone != nil {
		close(entry.closeDone)
	}
	r.mu.Unlock()
}

func newRetirementContext(force bool) (context.Context, context.CancelFunc) {
	if force {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), executorCloseTimeout)
}

func (r *VersionedExecutorResolver) reapExpiredLocked(now time.Time) []*pooledExecutorEntry {
	if r.idleTTL <= 0 {
		return nil
	}
	var expired []*pooledExecutorEntry
	for _, entry := range r.entries {
		if entry == nil || entry.closed || entry.starting || entry.refs > 0 {
			continue
		}
		if entry.idleSince.IsZero() || now.Sub(entry.idleSince) < r.idleTTL {
			continue
		}
		if r.beginRetireLocked(entry) {
			expired = append(expired, entry)
		}
	}
	return expired
}

func (r *VersionedExecutorResolver) evictOldestIdleLocked() *pooledExecutorEntry {
	var victim *pooledExecutorEntry
	for _, entry := range r.entries {
		if entry == nil || entry.closed || entry.starting || entry.refs > 0 {
			continue
		}
		if victim == nil || entry.idleSince.Before(victim.idleSince) ||
			(entry.idleSince.Equal(victim.idleSince) && entry.key.source < victim.key.source) {
			victim = entry
		}
	}
	if victim != nil && r.beginRetireLocked(victim) {
		return victim
	}
	return nil
}

func (r *VersionedExecutorResolver) drainAllLocked(force bool) (touched, started []*pooledExecutorEntry) {
	seen := make(map[*pooledExecutorEntry]struct{}, len(r.entries)+len(r.retiring))
	for _, entry := range r.entries {
		if entry == nil {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		touched = append(touched, entry)
		if r.beginRetireLocked(entry) {
			started = append(started, entry)
		}
		if force {
			entry.closeForce = true
			if entry.closeCancel != nil {
				entry.closeCancel()
			}
		}
	}
	for entry := range r.retiring {
		if entry == nil {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		touched = append(touched, entry)
		if force {
			entry.closeForce = true
			if entry.closeCancel != nil {
				entry.closeCancel()
			}
		}
	}
	return touched, started
}

func (r *VersionedExecutorResolver) startRetirements(entries []*pooledExecutorEntry) {
	for _, entry := range entries {
		go r.runRetirement(entry)
	}
}

func (r *VersionedExecutorResolver) waitRetirements(ctx context.Context, entries []*pooledExecutorEntry) error {
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		r.mu.Lock()
		done := entry.closeDone
		r.mu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *VersionedExecutorResolver) closeExecutorContext(exec executor.TaskExecutor, ctx context.Context) {
	if exec == nil {
		return
	}
	closer, ok := exec.(executor.ExecutorCloser)
	if !ok {
		return
	}
	_ = closer.Close(ctx)
}

// CloseAll permanently shuts down the resolver and reaps every pooled process.
func (r *VersionedExecutorResolver) CloseAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	if r.epochCancel != nil {
		r.epochCancel()
	}
	touched, started := r.drainAllLocked(false)
	r.mu.Unlock()
	r.startRetirements(started)
	ctx, cancel := context.WithTimeout(context.Background(), executorCloseTimeout+time.Second)
	defer cancel()
	_ = r.waitRetirements(ctx, touched)
}

// EmergencyTerminateContext force-terminates every captured pooled process
// within ctx while keeping the resolver usable for a fresh generation.
func (r *VersionedExecutorResolver) EmergencyTerminateContext(ctx context.Context) {
	if r == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.epochCancel != nil {
		r.epochCancel()
	}
	r.epochCtx, r.epochCancel = context.WithCancel(context.Background())
	touched, started := r.drainAllLocked(true)
	r.mu.Unlock()
	r.startRetirements(started)
	waitCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		waitCtx, cancel = context.WithTimeout(ctx, executorCloseTimeout)
		defer cancel()
	}
	_ = r.waitRetirements(waitCtx, touched)
}

// EmergencyTerminate kills every pooled process while keeping the resolver
// usable once the emergency stop is cleared.
func (r *VersionedExecutorResolver) EmergencyTerminate() {
	r.EmergencyTerminateContext(context.Background())
}

// VersionedHostHelperOptions configures per-helper source policy and the verified cache.
type VersionedHostHelperOptions struct {
	Cache          *installer.CacheStore
	AllowedSources map[string][]string
	LegacyGitScope bool
}

// VersionedHostHelperResolver resolves pinned helpers under a separate policy.
type VersionedHostHelperResolver struct {
	cache          *installer.CacheStore
	allowedSources map[string][]string
	legacyGitScope bool

	mu           sync.Mutex
	helperCaches map[string]*installer.CacheStore
}

func NewVersionedHostHelperResolver(opts VersionedHostHelperOptions) *VersionedHostHelperResolver {
	allowed := make(map[string][]string, len(opts.AllowedSources))
	for name, sources := range opts.AllowedSources {
		allowed[name] = append([]string(nil), sources...)
	}
	return &VersionedHostHelperResolver{
		cache:          opts.Cache,
		allowedSources: allowed,
		legacyGitScope: opts.LegacyGitScope,
		helperCaches:   make(map[string]*installer.CacheStore),
	}
}

// Resolve authorizes a (helper name, source) pair independently of the
// executor allowlist, verifies the pinned binary through the cache, and
// returns an ExternalHostHelper using the fixed `host-helper <name>` convention.
func (r *VersionedHostHelperResolver) Resolve(ctx context.Context, task executor.AssignedTask, name string) (HostHelperRegistration, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || r.cache == nil {
		return HostHelperRegistration{}, false, errors.New("nib worker: versioned host helper cache is unavailable")
	}
	name = strings.TrimSpace(name)
	if !externalHostHelperNamePattern.MatchString(name) {
		return HostHelperRegistration{}, false, fmt.Errorf("nib worker: invalid host helper name %q", name)
	}
	ref, ok := task.Spec.HostHelperRefs[name]
	if !ok {
		return HostHelperRegistration{}, false, nil
	}
	if err := ref.Validate(); err != nil {
		return HostHelperRegistration{}, false, err
	}
	canonical, err := model.NormalizePluginSource(ref.Source)
	if err != nil {
		return HostHelperRegistration{}, false, err
	}
	allowed, err := normalizeHostHelperAllowedSources(r.allowedSources[name])
	if err != nil {
		return HostHelperRegistration{}, false, err
	}
	if !model.MatchAllowedSource(canonical, allowed) {
		return HostHelperRegistration{}, false, fmt.Errorf(
			"nib worker: host helper %q source %q is not allowed", name, canonical,
		)
	}
	if _, err := ref.AssetForPlatform(runtime.GOOS, runtime.GOARCH); err != nil {
		return HostHelperRegistration{}, false, err
	}
	binary, err := r.cacheForSource(canonical).Ensure(ctx, ref, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return HostHelperRegistration{}, false, err
	}
	scopes := []string{model.SecretScopeHostHelper}
	if r.legacyGitScope {
		scopes = append(scopes, model.SecretScopeGitCredHelper)
	}
	return HostHelperRegistration{
		Scopes:         scopes,
		ExternalBinary: binary,
	}, true, nil
}

func (r *VersionedHostHelperResolver) cacheForSource(source string) *installer.CacheStore {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cache := r.helperCaches[source]; cache != nil {
		return cache
	}
	cache := &installer.CacheStore{
		CacheDir: r.cache.CacheDir,
		Policy: installer.TrustPolicy{
			AllowedSources:  []string{source},
			Offline:         r.cache.Policy.Offline,
			DownloadTimeout: r.cache.Policy.DownloadTimeout,
		},
		Fetcher: r.cache.Fetcher,
	}
	r.helperCaches[source] = cache
	return cache
}

// routingHostHelperResolver routes pinned helper names exclusively to the
// independent versioned policy and unpinned names to static registrations.
type routingHostHelperResolver struct {
	versioned HostHelperResolver
	static    HostHelperResolver
}

func (r *routingHostHelperResolver) Resolve(ctx context.Context, task executor.AssignedTask, name string) (HostHelperRegistration, bool, error) {
	if _, pinned := task.Spec.HostHelperRefs[name]; pinned {
		if r == nil || r.versioned == nil {
			return HostHelperRegistration{}, false, fmt.Errorf(
				"nib worker: versioned host helper policy is not configured for %q", name,
			)
		}
		return r.versioned.Resolve(ctx, task, name)
	}
	if r == nil || r.static == nil {
		return HostHelperRegistration{}, false, nil
	}
	return r.static.Resolve(ctx, task, name)
}

func normalizeHostHelperAllowedSources(sources []string) ([]string, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(sources))
	for _, raw := range sources {
		canonical, err := model.NormalizePluginSource(raw)
		if err != nil {
			return nil, fmt.Errorf("host helper allowed source %q: %w", raw, err)
		}
		normalized = append(normalized, canonical)
	}
	return normalized, nil
}
