package node_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/node/sofahooks"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const (
	sha1 = "1111111111111111111111111111111111111111"
	sha2 = "2222222222222222222222222222222222222222"
	sha3 = "3333333333333333333333333333333333333333"
)

type memoryStateManager struct {
	mu         sync.Mutex
	persisted  map[string][]byte
	staged     map[string]stagedEntry
	saveCount  int
	failSaveAt int
	// failSaves injects that many transient Save failures before a write commits.
	failSaves int
	// failReads makes every read fail, so the outbox retry path can be exercised under a
	// transient state-store error.
	failReads bool
}

// setFailReads toggles transient read failures for the outbox retry tests.
func (m *memoryStateManager) setFailReads(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failReads = fail
}

type stagedEntry struct {
	remove bool
	data   []byte
}

func newMemoryStateManager() *memoryStateManager {
	return &memoryStateManager{
		persisted: make(map[string][]byte),
		staged:    make(map[string]stagedEntry),
	}
}

func (m *memoryStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[stateName]; ok {
		return fmt.Errorf("duplicate staged key %q", stateName)
	}
	if _, ok := m.persisted[stateName]; ok {
		return fmt.Errorf("duplicate persisted key %q", stateName)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failReads {
		return errors.New("transient state read failure")
	}
	if entry, ok := m.staged[stateName]; ok {
		if entry.remove {
			return fmt.Errorf("state %q marked for removal", stateName)
		}
		return json.Unmarshal(entry.data, reply)
	}
	raw, ok := m.persisted[stateName]
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *memoryStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *memoryStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = stagedEntry{remove: true}
	return nil
}

func (m *memoryStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failReads {
		return false, errors.New("transient state read failure")
	}
	if entry, ok := m.staged[stateName]; ok {
		return !entry.remove, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *memoryStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveCount++
	if m.failSaveAt != 0 && m.saveCount == m.failSaveAt {
		m.failSaveAt = 0
		return errors.New("transient state save failure")
	}
	if m.failSaves > 0 {
		m.failSaves--
		return errors.New("injected transient state save failure")
	}
	for k, entry := range m.staged {
		if entry.remove {
			delete(m.persisted, k)
		} else {
			m.persisted[k] = append([]byte(nil), entry.data...)
		}
	}
	m.staged = make(map[string]stagedEntry)
	return nil
}

func (m *memoryStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]stagedEntry)
}

func (m *memoryStateManager) SaveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveCount
}

type fakeConfigResolver struct {
	mu         sync.Mutex
	values     map[string]string
	secretKeys []string
	err        error
	calls      []config.ResolveForNodeReq
}

func (f *fakeConfigResolver) ResolveForNode(_ context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, *req)
	if f.err != nil {
		return nil, f.err
	}
	out := make(map[string]string)
	var missing []string
	for _, k := range req.Keys {
		if v, ok := f.values[k]; ok {
			out[k] = v
		} else {
			missing = append(missing, k)
		}
	}
	return &config.ResolveForNodeResp{
		Values:      out,
		MissingKeys: missing,
		SecretKeys:  slices.Clone(f.secretKeys),
	}, nil
}

type fakeSlotManager struct {
	mu             sync.Mutex
	claimResponses []registry.ClaimSlotResp
	claimCalls     []registry.ClaimSlotReq
	releaseCalls   []registry.ReleaseSlotReq
	releaseErrs    []error
	suspectCalls   []registry.ReportSuspectReq
	nextLeaseSeq   int
	// failReleases injects that many transient ReleaseSlot failures before a release commits.
	failReleases int
	// claimHook runs after a claim has been recorded and before the response is returned, outside
	// the fake's mutex, so a test can inject an interleaved RPC into the dispatch window.
	claimHook func()
}

func (f *fakeSlotManager) ClaimSlot(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	f.mu.Lock()
	f.claimCalls = append(f.claimCalls, *req)
	hook := f.claimHook
	var resp registry.ClaimSlotResp
	if len(f.claimResponses) > 0 {
		resp = f.claimResponses[0]
		f.claimResponses = f.claimResponses[1:]
	} else {
		f.nextLeaseSeq++
		resp = registry.ClaimSlotResp{
			Granted:   true,
			LeaseID:   fmt.Sprintf("lease-%d", f.nextLeaseSeq),
			LeaseKey:  req.LeaseKey,
			ProcessID: fmt.Sprintf("proc-%d", f.nextLeaseSeq),
			AppID:     fmt.Sprintf("sofa-worker-proc-%d", f.nextLeaseSeq),
		}
	}
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return &resp, nil
}

func (f *fakeSlotManager) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls = append(f.releaseCalls, *req)
	if len(f.releaseErrs) > 0 {
		err := f.releaseErrs[0]
		f.releaseErrs = f.releaseErrs[1:]
		return nil, err
	}
	if f.failReleases > 0 {
		f.failReleases--
		return nil, errors.New("injected transient registry release failure")
	}
	return &registry.ReleaseSlotResp{Released: true}, nil
}

func (f *fakeSlotManager) ReportSuspect(_ context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspectCalls = append(f.suspectCalls, *req)
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type startNodeCall struct {
	AppID string
	Req   daemon.StartNodeRequest
}

type abortNodeCall struct {
	AppID string
	Req   daemon.AbortNodeRequest
}

type pauseNodeCall struct {
	AppID string
	Req   daemon.PauseNodeRequest
}

type fakeWorkerDispatcher struct {
	mu          sync.Mutex
	startCalls  []startNodeCall
	abortCalls  []abortNodeCall
	abortErrs   []error
	pauseCalls  []pauseNodeCall
	startErrs   []error
	startResult *daemon.StartNodeResponse
	// startEntered and startRelease let a test park StartNode so another RPC can be interleaved
	// between the RUNNING commit and the daemon start.
	startEntered chan struct{}
	startRelease chan struct{}
}

func (f *fakeWorkerDispatcher) StartNode(_ context.Context, appID string, req daemon.StartNodeRequest) (daemon.StartNodeResponse, error) {
	f.mu.Lock()
	f.startCalls = append(f.startCalls, startNodeCall{AppID: appID, Req: req})
	var startErr error
	if len(f.startErrs) > 0 {
		startErr = f.startErrs[0]
		f.startErrs = f.startErrs[1:]
	}
	result := f.startResult
	entered, release := f.startEntered, f.startRelease
	f.mu.Unlock()

	if entered != nil {
		entered <- struct{}{}
	}
	if release != nil {
		<-release
	}
	if startErr != nil {
		return daemon.StartNodeResponse{}, startErr
	}
	if result != nil {
		return *result, nil
	}
	return daemon.StartNodeResponse{Accepted: true, ProcessID: req.ProcessID}, nil
}

func (f *fakeWorkerDispatcher) AbortNode(_ context.Context, appID string, req daemon.AbortNodeRequest) (daemon.AbortNodeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.abortCalls = append(f.abortCalls, abortNodeCall{AppID: appID, Req: req})
	if len(f.abortErrs) > 0 {
		err := f.abortErrs[0]
		f.abortErrs = f.abortErrs[1:]
		return daemon.AbortNodeResponse{}, err
	}
	return daemon.AbortNodeResponse{Aborted: true}, nil
}

func (f *fakeWorkerDispatcher) PauseNode(_ context.Context, appID string, req daemon.PauseNodeRequest) (daemon.PauseNodeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauseCalls = append(f.pauseCalls, pauseNodeCall{AppID: appID, Req: req})
	return daemon.PauseNodeResponse{Accepted: true}, nil
}

type fakeRunNotifier struct {
	mu             sync.Mutex
	branches       []node.RegisterManagedBranchReq
	events         []node.NodeEventNotification
	branchErr      error
	branchErrMap   map[string]error
	eventErrs      []error
	eventStale     bool
	eventNotFound  bool
	eventDeleted   bool
	acceptedStatus string
}

func (f *fakeRunNotifier) RegisterManagedBranch(_ context.Context, req node.RegisterManagedBranchReq) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.branchErrMap[req.Branch]; err != nil {
		return err
	}
	if f.branchErr != nil {
		return f.branchErr
	}
	f.branches = append(f.branches, req)
	return nil
}

func (f *fakeRunNotifier) NotifyNodeEvent(_ context.Context, ev node.NodeEventNotification) protocol.AckVerdict {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	if len(f.eventErrs) > 0 {
		err := f.eventErrs[0]
		f.eventErrs = f.eventErrs[1:]
		if err != nil {
			return protocol.AckRetryableError
		}
	}
	if f.eventStale || f.eventNotFound || f.eventDeleted {
		return protocol.AckStaleOrDeleted
	}
	f.acceptedStatus = string(ev.Status)
	return protocol.AckAccepted
}

type fakeReminderScheduler struct {
	mu              sync.Mutex
	registeredNames []string
	registeredDue   []time.Duration
	registeredEvery []time.Duration
	unregistered    []string
}

func (f *fakeReminderScheduler) RegisterSlotRetryReminder(_ context.Context, _, _, reminderName string, dueTime, period time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registeredNames = append(f.registeredNames, reminderName)
	f.registeredDue = append(f.registeredDue, dueTime)
	f.registeredEvery = append(f.registeredEvery, period)
	return nil
}

func (f *fakeReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, _, _, reminderName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unregistered = append(f.unregistered, reminderName)
	return nil
}

func (f *fakeReminderScheduler) unregisteredNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.unregistered...)
}

func (f *fakeReminderScheduler) registeredCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, registered := range f.registeredNames {
		if registered == name {
			count++
		}
	}
	return count
}

func (f *fakeReminderScheduler) unregisteredCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, unregistered := range f.unregistered {
		if unregistered == name {
			count++
		}
	}
	return count
}

type fakePresigner struct {
	mu          sync.Mutex
	getKeys     []string
	getTTLs     []time.Duration
	getErr      error
	getFailKeys map[string]error
	putKeys     []string
	putTTLs     []time.Duration
}

// reset clears recorded calls (not injected failures) so a test can assert that a
// denied request never reached the presigner.
func (f *fakePresigner) reset() {
	f.mu.Lock()
	f.getKeys = nil
	f.getTTLs = nil
	f.putKeys = nil
	f.putTTLs = nil
	f.mu.Unlock()
}

// callCount reports how many presign attempts were observed in total.
func (f *fakePresigner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.getKeys) + len(f.putKeys)
}

// lastTTL returns the TTL handed to the most recent presign attempt.
func (f *fakePresigner) lastTTL() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.putTTLs); n > 0 {
		return f.putTTLs[n-1]
	}
	if n := len(f.getTTLs); n > 0 {
		return f.getTTLs[n-1]
	}
	return 0
}

func (f *fakePresigner) PresignGet(_ context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	f.mu.Lock()
	f.getKeys = append(f.getKeys, key)
	f.getTTLs = append(f.getTTLs, ttl)
	err := f.getErr
	if err == nil {
		err = f.getFailKeys[key]
	}
	f.mu.Unlock()
	if err != nil {
		return blob.PresignedURL{}, err
	}
	return blob.PresignedURL{
		URL:       "https://presign.example/" + key + "?X-Amz-Signature=stub",
		Method:    http.MethodGet,
		ExpiresAt: time.Now().Add(ttl),
	}, nil
}

func (f *fakePresigner) PresignHead(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	u, err := f.PresignGet(ctx, key, ttl)
	if err != nil {
		return blob.PresignedURL{}, err
	}
	u.Method = http.MethodHead
	return u, nil
}

func (f *fakePresigner) PresignPut(_ context.Context, key, sha256Hex string, sizeBytes int64, ttl time.Duration) (blob.PresignedURL, error) {
	f.mu.Lock()
	f.putKeys = append(f.putKeys, key)
	f.putTTLs = append(f.putTTLs, ttl)
	err := f.getErr
	if err == nil {
		err = f.getFailKeys[key]
	}
	f.mu.Unlock()
	if err != nil {
		return blob.PresignedURL{}, err
	}
	if !blob.IsValidSHA256Hex(sha256Hex) {
		return blob.PresignedURL{}, fmt.Errorf("%w: invalid sha256", blob.ErrDigestMismatch)
	}
	if sizeBytes < 0 {
		return blob.PresignedURL{}, fmt.Errorf("%w: negative size", blob.ErrDigestMismatch)
	}
	return blob.PresignedURL{
		URL:       "https://presign.example/" + key + "?X-Amz-Signature=stub",
		Method:    http.MethodPut,
		ExpiresAt: time.Now().Add(ttl),
		Headers: map[string]string{
			"X-Amz-Meta-Sofa-Sha256": sha256Hex,
			"Content-Length":         strconv.FormatInt(sizeBytes, 10),
		},
	}, nil
}

func (f *fakePresigner) Put(context.Context, string, io.Reader, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errFakePresignerNoStore
}

func (f *fakePresigner) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	return nil, blob.ObjectMeta{}, errFakePresignerNoStore
}

func (f *fakePresigner) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errFakePresignerNoStore
}

func (f *fakePresigner) Delete(context.Context, string) error { return errFakePresignerNoStore }

func (f *fakePresigner) DeletePrefix(context.Context, string) error { return errFakePresignerNoStore }

var errFakePresignerNoStore = errors.New("fakePresigner does not store objects")

var _ blob.Presigner = (*fakePresigner)(nil)

// checkpointNodeKeyForTest mirrors internal/checkpoint's node key sanitizer so the
// minting allow-list tests can build checkpoint blob keys without exporting it.
func checkpointNodeKeyForTest(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])
	var b strings.Builder
	prevUnderscore := false
	for i := 0; i < len(nodeAddr); i++ {
		c := nodeAddr[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
			b.WriteByte(c)
			prevUnderscore = false
		default:
			if b.Len() > 0 && !prevUnderscore {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = prefix[:64]
	}
	return prefix + "_" + shortHash
}

func newDirectStub(actorID string, a *node.NodeActor) *node.ClientStub {
	return &node.ClientStub{
		ActorID:                  actorID,
		StartOrResume:            a.StartOrResume,
		OnWorkerDead:             a.OnWorkerDead,
		PauseNode:                a.PauseNode,
		AdvanceForRework:         a.AdvanceForRework,
		ResetForRerun:            a.ResetForRerun,
		SeedReusedNode:           a.SeedReusedNode,
		ReportNodeOutcome:        a.ReportNodeOutcome,
		SubmitDecision:           a.SubmitDecision,
		GetState:                 a.GetState,
		BindMigrationStart:       a.BindMigrationStart,
		GetMigrationStart:        a.GetMigrationStart,
		RegisterCheckpointBranch: a.RegisterCheckpointBranch,
		RegisterWorkBranch:       a.RegisterWorkBranch,
		BeginCheckpoint:          a.BeginCheckpoint,
		AppendFinalSHA:           a.AppendFinalSHA,
		CompleteCheckpoint:       a.CompleteCheckpoint,
		ListCheckpoints:          a.ListCheckpoints,
		EnqueueInterjection:      a.EnqueueInterjection,
		DrainInterjections:       a.DrainInterjections,
		HasPendingInterjections:  a.HasPendingInterjections,
		SaveQCLedgerSnapshot:     a.SaveQCLedgerSnapshot,
		LoadQCLedgerSnapshot:     a.LoadQCLedgerSnapshot,
		RecordAfterSteps:         a.RecordAfterSteps,
		RaiseTrapDecision:        a.RaiseTrapDecision,
		MintScopedBlobURL:        a.MintScopedBlobURL,
		ListConversation:         a.ListConversation,
		PostBoardMessage:         a.PostBoardMessage,
		BootstrapSessionContext:  a.BootstrapSessionContext,
	}
}

type testRig struct {
	actorID   string
	sm        *memoryStateManager
	cfg       *fakeConfigResolver
	slots     *fakeSlotManager
	workers   *fakeWorkerDispatcher
	runNotify *fakeRunNotifier
	reminders *fakeReminderScheduler
	store     blob.Store
	actor     *node.NodeActor
	stub      *node.ClientStub
	clock     func() time.Time
}

func newTestRig(t *testing.T, runID, nodeAddr string) *testRig {
	t.Helper()
	return newTestRigWithStore(t, runID, nodeAddr, nil)
}

// newTestRigWithStore builds a rig whose NodeActor gets the given blob store, so
// dispatch presigning and scoped URL minting can be exercised with fakes.
func newTestRigWithStore(t *testing.T, runID, nodeAddr string, store blob.Store) *testRig {
	return newTestRigWithOptions(t, runID, nodeAddr, store, nil)
}

// newTestRigWithClock pins the actor clock so a test can advance time between a
// queued claim and its reminder-driven retry.
func newTestRigWithClock(t *testing.T, runID, nodeAddr string, clock func() time.Time) *testRig {
	return newTestRigWithOptions(t, runID, nodeAddr, nil, clock)
}

func newTestRigWithOptions(t *testing.T, runID, nodeAddr string, store blob.Store, clock func() time.Time) *testRig {
	t.Helper()
	actorID, err := node.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)

	sm := newMemoryStateManager()
	cfg := &fakeConfigResolver{values: map[string]string{}}
	slots := &fakeSlotManager{}
	workers := &fakeWorkerDispatcher{}
	runNotify := &fakeRunNotifier{branchErrMap: map[string]error{}}
	reminders := &fakeReminderScheduler{}

	makeActor := func() *node.NodeActor {
		a := node.NewNodeActor(node.Options{
			Hooks:             sofahooks.New(),
			Domain:            sofahooks.New(),
			ConfigResolver:    cfg,
			SlotManager:       slots,
			WorkerDispatcher:  workers,
			RunNotifier:       runNotify,
			ReminderScheduler: reminders,
			SlotRetryInterval: 50 * time.Millisecond,
			BlobStore:         store,
			Clock:             clock,
		})
		a.SetID(actorID)
		a.SetStateManager(sm)
		return a
	}

	a := makeActor()
	return &testRig{
		actorID:   actorID,
		sm:        sm,
		cfg:       cfg,
		slots:     slots,
		workers:   workers,
		runNotify: runNotify,
		reminders: reminders,
		store:     store,
		actor:     a,
		stub:      newDirectStub(actorID, a),
		clock:     clock,
	}
}

// freshActor rebuilds a NodeActor over the same StateManager so a test can prove a value was
// actually persisted rather than merely cached on the live actor.
func (r *testRig) freshActor() *node.NodeActor {
	a := node.NewNodeActor(node.Options{
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
		ConfigResolver:    r.cfg,
		SlotManager:       r.slots,
		WorkerDispatcher:  r.workers,
		RunNotifier:       r.runNotify,
		ReminderScheduler: r.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
		BlobStore:         r.store,
		Clock:             r.clock,
	})
	a.SetID(r.actorID)
	a.SetStateManager(r.sm)
	return a
}

func (r *testRig) newDaprModeActor() *node.NodeActor {
	a := node.NewNodeActor(node.Options{
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
		ClientProvider:    func() daprclient.Client { return nil },
		ConfigResolver:    r.cfg,
		SlotManager:       r.slots,
		WorkerDispatcher:  r.workers,
		RunNotifier:       r.runNotify,
		ReminderScheduler: r.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
		BlobStore:         r.store,
		Clock:             r.clock,
	})
	a.SetID(r.actorID)
	a.SetStateManager(r.sm)
	return a
}

func baseStartReq(runID, nodeAddr string) *node.StartOrResumeReq {
	return &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
		BaseSHA:     sha1,
		Worker:      mustWorkerPlan(workerspec.Config{}),
	}
}

func TestEncodeDecodeNodeActorID_URLSafeLosslessRoundTrip(t *testing.T) {
	urlSafeRe := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

	cases := []struct {
		runID    string
		nodeAddr string
	}{
		{"run-1", "worker.impl"},
		{"run_2026/11", `dynamic_worker.x["a/b"]`},
		{"run:special", `module.child["k\"quote/slash[1] % space"]`},
		{"run__double", `dynamic_worker.matrix["测试/路径"]`},
	}

	for _, tc := range cases {
		id, err := node.EncodeNodeActorID(tc.runID, tc.nodeAddr)
		require.NoError(t, err)
		assert.Regexp(t, urlSafeRe, id, "actor ID must only contain [A-Za-z0-9_-]")
		assert.NotContains(t, id, "/")
		assert.NotContains(t, id, "%")
		assert.NotContains(t, id, `"`)
		assert.NotContains(t, id, " ")

		gotRun, gotAddr, err := node.DecodeNodeActorID(id)
		require.NoError(t, err)
		assert.Equal(t, tc.runID, gotRun)
		assert.Equal(t, tc.nodeAddr, gotAddr)
	}

	_, err := node.EncodeNodeActorID("", "worker.impl")
	require.Error(t, err)
	_, err = node.EncodeNodeActorID("run-1", "   ")
	require.Error(t, err)
	_, _, err = node.DecodeNodeActorID("invalid-without-separator")
	require.Error(t, err)
}

func TestNodeActor_EpochFencingAcrossAllControlPlaneRPCs(t *testing.T) {
	ctx := context.Background()
	runID := "run-fence"
	nodeAddr := `dynamic_worker.x["a/b"]`
	rig := newTestRig(t, runID, nodeAddr)

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	assert.Equal(t, uint64(1), startResp.Epoch)
	assert.Equal(t, node.StatusRunning, startResp.Status)

	// Pause immediately and resume -> advances authoritative epoch from 1 to 2.
	pauseResp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "preempt"})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), pauseResp.Epoch)
	assert.Equal(t, node.StatusPaused, pauseResp.Status)
	assert.True(t, pauseResp.AbortedWorker)

	resumeResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, resumeResp.Epoch, uint64(2))
	activeEpoch := resumeResp.Epoch

	activeCP, err := node.NewRemoteNodeControlPlane(rig.stub, activeEpoch)
	require.NoError(t, err)
	zombieCP, err := node.NewRemoteNodeControlPlane(rig.stub, 1)
	require.NoError(t, err)

	// Active epoch creates checkpoint seq=1, QC snapshot, and queued interjection.
	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, activeEpoch)
	require.NoError(t, activeCP.RegisterCheckpointBranch(ctx, activeEpoch, "https://example.com/repo.git", ckptBranch, sha1))
	diary := session.DiaryInput{Completed: []string{"step1"}, NextSteps: []string{"step2"}}
	seq, err := activeCP.BeginCheckpoint(ctx, activeEpoch, ckptBranch, sha1, diary)
	require.NoError(t, err)
	require.NoError(t, activeCP.SaveQCLedgerSnapshot(ctx, activeEpoch, []byte(`{"epoch":2}`)))
	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "keep going"})
	require.NoError(t, err)

	// Zombie worker at epoch=1 MUST get checkpoint.ErrStaleEpoch on every mutating RPC and MUST NOT pollute activeEpoch state.
	err = zombieCP.RegisterCheckpointBranch(ctx, 1, "https://example.com/repo.git", git.CheckpointBranchName(runID, nodeAddr, 1), sha1)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	_, err = zombieCP.BeginCheckpoint(ctx, 1, git.CheckpointBranchName(runID, nodeAddr, 1), sha1, diary)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	err = zombieCP.AppendFinalSHA(ctx, 1, seq, sha3)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	err = zombieCP.CompleteCheckpoint(ctx, 1, seq, sha3, &blob.ObjectMeta{
		Key:       "runs/run-fence/checkpoints/x/seq-000001-e1-artifacts.zip",
		SHA256:    strings.Repeat("a", 64),
		SizeBytes: 12,
	})
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	err = zombieCP.SaveQCLedgerSnapshot(ctx, 1, []byte(`{"zombie":true}`))
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	err = zombieCP.RegisterWorkBranch(ctx, 1, "https://example.com/repo.git", git.WorkBranchName(runID, nodeAddr), sha1)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	_, err = zombieCP.DrainInterjections(ctx)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    1,
		Outcome:  runner.NodeOutcome{Status: runner.StatusFailed, FailureReason: "zombie failure"},
	})
	require.NoError(t, err)
	assert.True(t, outResp.StaleEpoch)

	// Active epoch state must remain completely intact.
	qcSnap, err := activeCP.LoadQCLedgerSnapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"epoch":2}`), qcSnap)

	items, err := activeCP.DrainInterjections(ctx)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "keep going", items[0].Message)

	ckpts, err := activeCP.ListCheckpoints(ctx)
	require.NoError(t, err)
	require.Len(t, ckpts, 1)
	assert.Equal(t, checkpoint.StatusPending, ckpts[0].Status)
	assert.Empty(t, ckpts[0].FinalSHA)
}

func TestNodeActor_QueuedSlotReminderRetryAndExplicitPersistence(t *testing.T) {
	ctx := context.Background()
	runID := "run-queue"
	nodeAddr := "worker.build"
	rig := newTestRig(t, runID, nodeAddr)

	rig.slots.claimResponses = []registry.ClaimSlotResp{
		{Granted: false, Reason: "all workers full"},
		{Granted: false, Reason: "still full"},
		{Granted: true, LeaseID: "lease-ready", LeaseKey: "k1", ProcessID: "proc-ready", AppID: "sofa-worker-proc-ready"},
	}

	resp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	assert.Equal(t, node.StatusQueuedSlot, resp.Status)
	assert.Equal(t, uint64(1), resp.Epoch)
	assert.NotEmpty(t, rig.reminders.registeredNames)
	assert.Empty(t, rig.workers.startCalls)

	// First reminder tick: still saturated -> remains QUEUED_SLOT and persists explicitly.
	savesBefore := rig.sm.SaveCount()
	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	stateAfterFirstTick, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusQueuedSlot, stateAfterFirstTick.Status)

	// Second reminder tick: slot granted -> transitions to RUNNING, dispatches StartNode,
	// unregisters reminder, and explicitly persists state (verified via fresh NodeActor reload).
	rig.actor.ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	assert.Greater(t, rig.sm.SaveCount(), savesBefore)
	require.Len(t, rig.workers.startCalls, 1)
	assert.Equal(t, "sofa-worker-proc-ready", rig.workers.startCalls[0].AppID)
	assert.NotEmpty(t, rig.reminders.unregistered)

	// Rehydrate a brand-new NodeActor from the same memoryStateManager to verify explicit Set+Save inside ReminderCall.
	reloaded := node.NewNodeActor(node.Options{Hooks: sofahooks.New(), Domain: sofahooks.New()})
	reloaded.SetID(rig.actorID)
	reloaded.SetStateManager(rig.sm)
	reloadedState, err := reloaded.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, reloadedState.Status)
	assert.Equal(t, "lease-ready", reloadedState.LeaseID)
	assert.Equal(t, "proc-ready", reloadedState.WorkerProcessID)
	assert.Equal(t, "sofa-worker-proc-ready", reloadedState.WorkerAppID)

	// StartNode failure must release slot, ReportSuspect, and fall back to QUEUED_SLOT.
	rig2 := newTestRig(t, runID, "worker.suspect")
	rig2.workers.startErrs = []error{errors.New("connection refused")}
	resp2, err := rig2.actor.StartOrResume(ctx, baseStartReq(runID, "worker.suspect"))
	require.NoError(t, err)
	assert.Equal(t, node.StatusQueuedSlot, resp2.Status)
	require.Len(t, rig2.slots.releaseCalls, 1)
	require.Len(t, rig2.slots.suspectCalls, 1)
	assert.Equal(t, "proc-1", rig2.slots.suspectCalls[0].ProcessID)
}

// TestNodeActor_QueuedClaimRetryReusesFirstIssuance covers QC-029 for the
// production node producer: a queued acquisition keeps the IssuedAt first
// persisted before its ClaimSlot RPC, even across an actor restart and a clock
// jump past the registry's admission deadline. Restamping here would let a
// delayed retry extend the immutable first-issuance deadline.
func TestNodeActor_QueuedClaimRetryReusesFirstIssuance(t *testing.T) {
	ctx := context.Background()
	runID := "run-issued"
	nodeAddr := "worker.issued"
	var clockMu sync.Mutex
	current := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	rig := newTestRigWithClock(t, runID, nodeAddr, func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	})
	rig.slots.claimResponses = []registry.ClaimSlotResp{{Granted: false, Reason: "all workers full"}}

	resp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusQueuedSlot, resp.Status)
	require.Len(t, rig.slots.claimCalls, 1)
	first := rig.slots.claimCalls[0]
	require.False(t, first.IssuedAt.IsZero())

	clockMu.Lock()
	current = current.Add(registry.MaxClaimLifetime + registry.MaxClockSkew + time.Second)
	clockMu.Unlock()

	// A fresh actor proves the issuance was persisted, not merely kept in memory.
	rig.freshActor().ReminderCall(node.DefaultSlotRetryReminderName, nil, "", "")
	require.Len(t, rig.slots.claimCalls, 2)
	second := rig.slots.claimCalls[1]
	assert.Equal(t, first.LeaseKey, second.LeaseKey, "the queued acquisition must keep its key")
	assert.Equal(t, first.IssuedAt, second.IssuedAt, "the retry must reuse the first persisted issuance")
}

func TestNodeActor_OutboxRetriesNotifyNodeEventUntilRunActorAcks(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-outbox-retry"
	nodeAddr := "worker.outbox"
	rig := newTestRig(t, runID, nodeAddr)
	rig.runNotify.eventErrs = []error{
		errors.New("run actor temporarily unavailable"),
		errors.New("run actor still unavailable"),
		nil,
	}

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, startResp.Status)

	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    startResp.Epoch,
		LeaseID:  startResp.LeaseID,
		Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	require.True(t, outResp.Accepted)

	committed := readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1, "failed notification must remain durably pending")
	assert.Equal(t, startResp.Epoch, committed.PendingEventAcks[0].Epoch)
	assert.Equal(t, node.StatusSucceeded, committed.PendingEventAcks[0].Status)
	require.Equal(t, 1, rig.reminders.registeredCount("node-ack-retry"))

	rig.actor.ReminderCall("node-ack-retry", nil, "", "")
	committed = readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1, "second retryable failure must retain the event")

	rig.actor.ReminderCall("node-ack-retry", nil, "", "")
	committed = readCommittedNodeState(t, rig)
	assert.Empty(t, committed.PendingEventAcks)
	assert.GreaterOrEqual(t, len(rig.runNotify.events), 3)
	assert.Equal(t, string(node.StatusSucceeded), rig.runNotify.acceptedStatus)
	assert.GreaterOrEqual(t, rig.reminders.unregisteredCount("node-ack-retry"), 1)
}

func TestNodeActor_OutboxClearsImmediatelyOnStaleEpochOrDeletedRun(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*fakeRunNotifier)
	}{
		{
			name: "stale epoch",
			configure: func(n *fakeRunNotifier) {
				n.eventStale = true
			},
		},
		{
			name: "run not found",
			configure: func(n *fakeRunNotifier) {
				n.eventNotFound = true
			},
		},
		{
			name: "run deleted",
			configure: func(n *fakeRunNotifier) {
				n.eventDeleted = true
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			runID := "run-node-outbox-stale"
			nodeAddr := "worker.stale"
			rig := newTestRig(t, runID, nodeAddr)
			tc.configure(rig.runNotify)

			startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
			require.NoError(t, err)
			require.Equal(t, node.StatusRunning, startResp.Status)

			savesBefore := rig.sm.SaveCount()
			outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
				RunID:    runID,
				NodeAddr: nodeAddr,
				Epoch:    startResp.Epoch,
				LeaseID:  startResp.LeaseID,
				Outcome:  runner.NodeOutcome{Status: runner.StatusFailed, FailureReason: "fenced"},
			})
			require.NoError(t, err)
			require.True(t, outResp.Accepted)
			assert.GreaterOrEqual(t, rig.sm.SaveCount(), savesBefore+2,
				"the pending event must be committed before the settling acknowledgement is applied")

			committed := readCommittedNodeState(t, rig)
			assert.Empty(t, committed.PendingEventAcks)
			assert.GreaterOrEqual(t, rig.reminders.unregisteredCount("node-ack-retry"), 1)
			assert.Equal(t, 1, len(rig.runNotify.events))
		})
	}
}

func TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-outbox-dapr"
	nodeAddr := "worker.dapr"
	rig := newTestRig(t, runID, nodeAddr)
	actor := rig.newDaprModeActor()

	startResp, err := actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, startResp.Status)

	outResp, err := actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    startResp.Epoch,
		LeaseID:  startResp.LeaseID,
		Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	require.True(t, outResp.Accepted)

	committed := readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1)
	assert.Empty(t, rig.runNotify.events, "Dapr mode must return before invoking RunActor")
	rig.reminders.mu.Lock()
	require.NotEmpty(t, rig.reminders.registeredNames)
	last := len(rig.reminders.registeredNames) - 1
	assert.Equal(t, node.DefaultEventAckReminderName, rig.reminders.registeredNames[last])
	assert.Equal(t, 10*time.Millisecond, rig.reminders.registeredDue[last])
	assert.Equal(t, 5*time.Second, rig.reminders.registeredEvery[last])
	rig.reminders.mu.Unlock()
}

func TestNodeActor_OnWorkerDeadTakeover(t *testing.T) {
	ctx := context.Background()
	runID := "run-dead"
	nodeAddr := "worker.code"
	rig := newTestRig(t, runID, nodeAddr)

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, startResp.Status)
	assert.Equal(t, uint64(1), startResp.Epoch)
	assert.Equal(t, "lease-1", startResp.LeaseID)

	// Mismatched/stale dead notification must be ignored.
	staleResp, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID:   "lease-old",
		ProcessID: "proc-old",
		AppID:     "sofa-worker-proc-old",
		Reason:    "stale",
	})
	require.NoError(t, err)
	assert.False(t, staleResp.Handled)
	assert.Equal(t, uint64(1), staleResp.Epoch)

	// Matching active lease notification increments epoch and re-dispatches to new worker.
	deadResp, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID:   startResp.LeaseID,
		ProcessID: startResp.WorkerProcessID,
		AppID:     startResp.WorkerAppID,
		Reason:    "ping failed 3 times",
	})
	require.NoError(t, err)
	assert.True(t, deadResp.Handled)
	assert.Equal(t, uint64(2), deadResp.Epoch)
	assert.Equal(t, node.StatusRunning, deadResp.Status)

	require.Len(t, rig.workers.startCalls, 2)
	assert.Equal(t, uint64(2), rig.workers.startCalls[1].Req.Epoch)
	assert.Equal(t, "proc-2", rig.workers.startCalls[1].Req.ProcessID)
	assert.Nil(t, rig.workers.startCalls[0].Req.SecretKeys,
		"a node without resolved config keys must dispatch no secret keys")
}

func TestNodeActor_ForwardsSensitiveVarValuesOutOfEnv(t *testing.T) {
	ctx := context.Background()
	runID := "run-sensitive-vars"
	nodeAddr := "worker.vars"
	rig := newTestRig(t, runID, nodeAddr)

	const planVarSecret = "sk-plan-var-secret-value-1"
	req := baseStartReq(runID, nodeAddr)
	req.SensitiveVarValues = []string{planVarSecret}

	resp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, resp.Status)

	require.Len(t, rig.workers.startCalls, 1)
	dispatched := rig.workers.startCalls[0].Req
	assert.Equal(t, []string{planVarSecret}, dispatched.SecretValues,
		"sensitive plan variable values must reach the worker redactor")
	for name, value := range dispatched.ResolvedEnv {
		assert.NotEqual(t, planVarSecret, value,
			"sensitive plan variable %q must never leak into ResolvedEnv", name)
	}
}

func TestNodeActor_GitCredentialMaterialization(t *testing.T) {
	ctx := context.Background()
	runID := "run-creds"
	nodeAddr := "worker.git"
	rig := newTestRig(t, runID, nodeAddr)

	tokenRef := "GITHUB_TOKEN"
	rig.cfg.values = map[string]string{
		"GEMINI_API_KEY": "gem-secret-val",
		"GITHUB_TOKEN":   "ghp-secret-val",
		"UNRELATED_KEY":  "must-not-leak",
	}
	rig.cfg.secretKeys = []string{"GEMINI_API_KEY", "GITHUB_TOKEN"}

	req := baseStartReq(runID, nodeAddr)
	req.RequiredEnvKeys = []string{"GEMINI_API_KEY"}
	req.TokenRef = &tokenRef

	resp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, resp.Status)

	require.Len(t, rig.workers.startCalls, 1)
	dispatched := rig.workers.startCalls[0].Req
	assert.Equal(t, map[string]string{
		"GEMINI_API_KEY": "gem-secret-val",
		"GITHUB_TOKEN":   "ghp-secret-val",
	}, dispatched.ResolvedEnv)
	assert.Equal(t, []string{"GEMINI_API_KEY", "GITHUB_TOKEN"}, dispatched.SecretKeys,
		"the config resolver's secret key set must reach the worker so it can scrub those values")
	require.NotNil(t, dispatched.Auth.TokenRef)
	assert.Equal(t, "GITHUB_TOKEN", *dispatched.Auth.TokenRef)
	assert.Nil(t, dispatched.Auth.SSHKeyRef)

	// Missing required credential must fail cleanly without calling StartNode.
	rigMissing := newTestRig(t, runID, "worker.missing")
	reqMissing := baseStartReq(runID, "worker.missing")
	reqMissing.TokenRef = &tokenRef
	respMissing, err := rigMissing.actor.StartOrResume(ctx, reqMissing)
	require.NoError(t, err)
	assert.Equal(t, node.StatusFailed, respMissing.Status)
	assert.Contains(t, respMissing.ErrorMessage, "GITHUB_TOKEN")
	assert.Empty(t, rigMissing.workers.startCalls)
}

func TestNodeActor_TrapHumanBindSHAArtifactsAndInvalidation(t *testing.T) {
	ctx := context.Background()
	runID := "run-trap-bind"
	nodeAddr := "worker.deploy"
	rig := newTestRig(t, runID, nodeAddr)

	req := baseStartReq(runID, nodeAddr)
	startResp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), startResp.Epoch)

	arts := []artifact.PublishedArtifact{{ID: "art-1", Name: "report", RelPath: "report.md", Type: "file"}}
	raised, err := rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:    "trap-card-run-trap-bind-worker.deploy-0",
		Prompt:    "Ship this revision?",
		Context:   "after chain step 0",
		TrapType:  "human",
		TrapName:  "review",
		CommitSHA: sha2,
		Artifacts: arts,
		TrapOptions: []node.TrapOption{
			{ID: "approve", Label: "Approve"},
			{ID: "rework", Label: "Rework", RequireFeedback: true},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, raised.Card)

	card := raised.Card
	assert.Equal(t, node.StatusWaitingHuman, raised.Status)
	assert.Equal(t, node.DecisionKindTrapHuman, card.Kind)
	assert.Equal(t, node.DecisionStatusPending, card.Status)
	assert.Equal(t, "human", card.TrapType)
	assert.Equal(t, "review", card.TrapName)
	assert.Equal(t, "Ship this revision?", card.Question)
	assert.Equal(t, "after chain step 0", card.Context)
	assert.Equal(t, sha2, card.CommitSHA)
	assert.Equal(t, []string{"art-1"}, card.ArtifactIDs)
	assert.Equal(t, arts, card.Artifacts)
	require.Len(t, card.TrapOptions, 2)
	assert.Equal(t, "rework", card.TrapOptions[1].ID)
	assert.True(t, card.TrapOptions[1].RequireFeedback)

	// require_feedback option without answer_text is rejected and leaves the card pending.
	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "rework",
		AnswerText:     "   ",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, node.ErrInvalidInput)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
	assert.Contains(t, err.Error(), "required")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, node.DecisionStatusPending, state.DecisionCards[0].Status)

	// Supplying the feedback answers the card without opening a new epoch.
	answered, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "rework",
		AnswerText:     "please add tests",
	})
	require.NoError(t, err)
	require.NotNil(t, answered.Card)
	assert.Equal(t, node.DecisionStatusAnswered, answered.Card.Status)
	assert.Equal(t, "rework", answered.Card.SelectedOption)
	assert.Equal(t, "please add tests", answered.Card.AnswerText)
	assert.Equal(t, uint64(1), answered.Epoch)
	assert.False(t, answered.AutoResumed)

	// A node success invalidates any remaining pending card; the answered card is then stale.
	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	out, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     1,
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:    runner.StatusSucceeded,
			CommitSHA: sha1,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, node.StatusSucceeded, out.Status)

	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "approve",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
}

func TestNodeActor_SubmitDecisionManualPauseGuardAndPauseForHuman(t *testing.T) {
	ctx := context.Background()
	runID := "run-human"
	nodeAddr := "worker.design"
	rig := newTestRig(t, runID, nodeAddr)

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	// Operator enqueues a wait_for_confirmation interjection.
	enq, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{
		Message:             "Confirm API style?",
		WaitForConfirmation: true,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, enq.ID)
	assert.True(t, enq.WaitForConfirmation)

	// Worker finishes turn via sofa_pause_for_human -> WAITING_HUMAN card created.
	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     1,
		LeaseID:   startResp.LeaseID,
		ProcessID: startResp.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:      runner.StatusWaitingHuman,
			PauseReason: "Answered API style question, awaiting confirmation",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, node.StatusWaitingHuman, outResp.Status)
	require.NotNil(t, outResp.DecisionCard)
	assert.Equal(t, node.DecisionKindPauseForHuman, outResp.DecisionCard.Kind)

	// Manually pause the node (or Run) before human submits decision.
	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "run paused"})
	require.NoError(t, err)

	startCallsBefore := len(rig.workers.startCalls)
	subResp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:     outResp.DecisionCard.CardID,
		AnswerText: "Proceed with REST JSON",
		RunPaused:  true,
	})
	require.NoError(t, err)
	assert.True(t, subResp.Accepted)
	assert.False(t, subResp.AutoResumed)
	assert.Equal(t, node.DecisionStatusAnswered, subResp.Card.Status)
	assert.Equal(t, startCallsBefore, len(rig.workers.startCalls), "must never start worker container while paused")

	// When RunActor later resumes, StartOrResume clears ManualPaused and dispatches with the queued answer interjection.
	resumed, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, resumed.Status)
	assert.Equal(t, uint64(2), resumed.Epoch)

	cp2, err := node.NewRemoteNodeControlPlane(rig.stub, 2)
	require.NoError(t, err)
	interjs, err := cp2.DrainInterjections(ctx)
	require.NoError(t, err)
	require.Len(t, interjs, 2) // original enqueued if undrained + decision answer
	assert.Contains(t, interjs[len(interjs)-1].Message, "Proceed with REST JSON")
}

func TestNodeActor_BranchLedgerSyncAndReworkRerun(t *testing.T) {
	ctx := context.Background()
	runID := "run-rework"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	// RunNotifier error on protected branch must block RegisterWorkBranch synchronously.
	rig.runNotify.branchErrMap["main"] = git.ErrProtectedSourceBranch
	cp1, err := node.NewRemoteNodeControlPlane(rig.stub, 1)
	require.NoError(t, err)
	err = cp1.RegisterWorkBranch(ctx, 1, "https://example.com/repo.git", "main", sha1)
	require.ErrorIs(t, err, node.ErrProtectedSourceRef)

	workBranch := git.WorkBranchName(runID, nodeAddr)
	require.NoError(t, cp1.RegisterWorkBranch(ctx, 1, "https://example.com/repo.git", workBranch, sha1))
	require.Len(t, rig.runNotify.branches, 1)
	assert.Equal(t, node.RefKindWork, rig.runNotify.branches[0].Kind)

	// AdvanceForRework with upgraded BaseSHA=sha2 must not carry stale publication state.
	reworkResp, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA: sha2,
		Reason:  "Merge conflict in shared.txt against latest main",
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), reworkResp.Epoch)
	assert.Equal(t, node.StatusPending, reworkResp.Status)
	assert.True(t, reworkResp.AbortedWorker)
	require.Len(t, rig.workers.abortCalls, 1)

	// ResetForRerun increments epoch again and leaves clean PENDING state.
	rerunResp, err := rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{Reason: "manual rerun"})
	require.NoError(t, err)
	assert.Equal(t, uint64(3), rerunResp.Epoch)
	assert.Equal(t, node.StatusPending, rerunResp.Status)

	// Re-dispatch after rework carries upgraded BaseSHA=sha2 and rework reason interjection.
	dispatchAfter, err := rig.actor.StartOrResume(ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(3), dispatchAfter.Epoch)
	lastStart := rig.workers.startCalls[len(rig.workers.startCalls)-1]
	assert.Equal(t, sha2, lastStart.Req.BaseSHA)

	cp3, err := node.NewRemoteNodeControlPlane(rig.stub, 3)
	require.NoError(t, err)
	drained, err := cp3.DrainInterjections(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, drained)
	assert.True(t, slices.ContainsFunc(drained, func(item session.HumanInterjection) bool {
		return strings.Contains(item.Message, "Merge conflict in shared.txt")
	}))
}

func TestNodeActor_AdvanceForReworkExpectedEpochIsIdempotent(t *testing.T) {
	ctx := context.Background()
	runID := "run-rework-idempotent"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	first, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "integration/target",
		Reason:        "merge conflict",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), first.Epoch)

	before := readCommittedNodeState(t, rig)
	require.Equal(t, uint64(2), before.CurrentEpoch)
	require.Equal(t, sha2, before.Dispatch.BaseSHA)
	require.Equal(t, "integration/target", before.Dispatch.BasedSource)

	retry, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha3,
		BasedSource:   "release/updated",
		Reason:        "duplicate delivery",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), retry.Epoch, "duplicate advancement must not skip to epoch 3")
	assert.Equal(t, node.StatusPending, retry.Status)

	after := readCommittedNodeState(t, rig)
	assert.Equal(t, uint64(2), after.CurrentEpoch)
	assert.Equal(t, sha3, after.Dispatch.BaseSHA, "idempotent retry may realign the target pair")
	assert.Equal(t, "release/updated", after.Dispatch.BasedSource)
	require.Len(t, rig.sm.persisted, 1, "the node state must remain persisted")

	reworkInterjections := 0
	for _, item := range after.PendingInterjections {
		if strings.Contains(item.Message, "[Rework Required]") {
			reworkInterjections++
		}
	}
	assert.Equal(t, 1, reworkInterjections, "duplicate advancement must not append another rework interjection")
}

func TestNodeActor_ResetForRerunSequenceIsIdempotent(t *testing.T) {
	t.Parallel()
	rig := newTestRig(t, "run-reset-sequence", "worker.w1")
	_, err := rig.actor.StartOrResume(context.Background(), baseStartReq("run-reset-sequence", "worker.w1"))
	require.NoError(t, err)
	rig.workers.mu.Lock()
	rig.workers.abortErrs = []error{errors.New("transient abort failure")}
	rig.workers.mu.Unlock()

	_, err = rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{
		Reason:        "operator rerun",
		RerunSequence: 7,
	})
	require.NoError(t, err, "a lost worker must not block the fenced rerun")
	require.Len(t, rig.slots.releaseCalls, 1, "slot release must run even when worker abort fails")

	first, err := rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{
		Reason:        "operator rerun",
		RerunSequence: 7,
	})
	require.NoError(t, err, "the fenced retry completes idempotently")
	require.Equal(t, uint64(2), first.Epoch)

	replayed, err := rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{
		Reason:        "operator rerun",
		RerunSequence: 7,
	})
	require.NoError(t, err)
	assert.Equal(t, first.Epoch, replayed.Epoch, "a response-losing retry must not increment twice")
	assert.Equal(t, node.StatusPending, replayed.Status)

	next, err := rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{
		Reason:        "new operator rerun",
		RerunSequence: 8,
	})
	require.NoError(t, err)
	assert.Equal(t, first.Epoch+1, next.Epoch)

	legacy, err := rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{Reason: "legacy caller"})
	require.NoError(t, err)
	assert.Equal(t, next.Epoch+1, legacy.Epoch, "zero sequence keeps the legacy unconditional behavior")
	assert.Len(t, rig.workers.abortCalls, 1, "best-effort abort failure is not retried indefinitely")
}

func TestNodeActor_ResetForRerunRetainsFailedLeaseRelease(t *testing.T) {
	t.Parallel()
	rig := newTestRig(t, "run-reset-release-retry", "worker.w1")
	_, err := rig.actor.StartOrResume(context.Background(), baseStartReq("run-reset-release-retry", "worker.w1"))
	require.NoError(t, err)
	rig.slots.mu.Lock()
	rig.slots.releaseErrs = []error{
		errors.New("registry unavailable"),
		errors.New("registry unavailable"),
		errors.New("registry unavailable"),
		errors.New("registry unavailable"),
		errors.New("registry unavailable"),
		errors.New("registry unavailable"),
	}
	rig.slots.mu.Unlock()
	rig.sm.mu.Lock()
	rig.sm.failSaveAt = rig.sm.saveCount + 2
	rig.sm.mu.Unlock()

	_, err = rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{
		Reason:        "operator rerun",
		RerunSequence: 4,
	})
	require.Error(t, err, "an undurable release fallback must leave cleanup retryable")

	rig.sm.mu.Lock()
	committedRaw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	var committed map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(committedRaw, &committed))
	assert.Contains(t, committed, "pending_rerun_cleanup",
		"the reset cleanup marker must remain committed when retaining the lease key fails")

	resp, err := rig.actor.ResetForRerun(context.Background(), &node.ResetForRerunReq{
		Reason:        "operator rerun",
		RerunSequence: 4,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	state := readCommittedNodeState(t, rig)
	assert.NotEmpty(t, state.PendingReleaseKeys,
		"the retry must durably retain a lease release that the registry still rejects")
	rig.slots.mu.Lock()
	assert.Len(t, rig.slots.releaseCalls, 6, "the retry must replay all three release attempts")
	rig.slots.mu.Unlock()
	rig.sm.mu.Lock()
	finalRaw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	committed = map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(finalRaw, &committed))
	assert.NotContains(t, committed, "pending_rerun_cleanup")
}

func TestNodeActor_AdvanceForReworkExpectedEpochBehindCurrentIsNoOp(t *testing.T) {
	ctx := context.Background()
	runID := "run-rework-ahead"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{Reason: "legacy call"})
	require.NoError(t, err)
	before := readCommittedNodeState(t, rig)
	require.Equal(t, uint64(2), before.CurrentEpoch)

	resp, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		ExpectedEpoch: 1,
		BaseSHA:       sha3,
		BasedSource:   "must/not/apply",
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), resp.Epoch)
	after := readCommittedNodeState(t, rig)
	assert.Equal(t, before.CurrentEpoch, after.CurrentEpoch)
	assert.Equal(t, before.Dispatch.BaseSHA, after.Dispatch.BaseSHA)
	assert.Equal(t, before.Dispatch.BasedSource, after.Dispatch.BasedSource)
}

// qcLedgerSnapshotView decodes the persisted QC ledger JSON without importing the unexported
// session snapshot shape.
type qcLedgerSnapshotView struct {
	Criteria            map[string]string `json:"criteria"`
	NextSeq             int               `json:"next_seq"`
	History             []session.QCIssue `json:"history"`
	ArbitrationExecuted bool              `json:"arbitration_executed"`
	PendingFreshQC      bool              `json:"pending_fresh_qc"`
}

func decodeQCLedgerSnapshot(t *testing.T, raw []byte) qcLedgerSnapshotView {
	t.Helper()
	var view qcLedgerSnapshotView
	require.NoError(t, json.Unmarshal(raw, &view))
	return view
}

func arbitrationLedgerSnapshot(t *testing.T) []byte {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{"quality": "Implementation quality"})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "The empty-input path is unguarded.",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A production request with an empty payload reaches the handler.",
	}})
	require.NoError(t, err)
	ledger.MarkArbitrationExecuted(true)
	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)
	return snapshot
}

func seedCompletedCheckpoint(t *testing.T, rig *testRig, epoch uint64, runID, nodeAddr string, artifactKey string) {
	t.Helper()
	ctx := context.Background()
	seq, err := rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch:      epoch,
		Branch:     git.CheckpointBranchName(runID, nodeAddr, epoch),
		InitialSHA: sha1,
		Diary: session.DiaryInput{
			Completed: []string{"kept the prior implementation"},
			NextSteps: []string{"resume from the checkpoint"},
		},
	})
	require.NoError(t, err)
	require.False(t, seq.StaleEpoch)
	_, err = rig.actor.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{
		Epoch:    epoch,
		Seq:      seq.Seq,
		FinalSHA: sha2,
		ArtifactsSnapshot: &blob.ObjectMeta{
			Key:       artifactKey,
			SHA256:    strings.Repeat("a", 64),
			SizeBytes: 42,
		},
	})
	require.NoError(t, err)
}

func TestNodeActor_AdvanceForReworkSameBaseRefRenamePreservesCheckpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	runID := "run-same-base-ref"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	start, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, uint64(1), start.Epoch)

	artifactKey := "runs/" + runID + "/checkpoints/" + nodeAddr + "/seq-000001-e1-artifacts.zip"
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, artifactKey)
	_, err = rig.actor.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{
		Epoch:    1,
		Snapshot: arbitrationLedgerSnapshot(t),
	})
	require.NoError(t, err)

	mergeSource := "sofa/work/" + git.RunBranchSegment(runID) + "/merge_integrate"
	req := &node.AdvanceForReworkReq{
		BaseSHA:       sha1,
		BasedSource:   mergeSource,
		Reason:        "merge conflict against the managed integration branch",
		ExpectedEpoch: 2,
	}
	first, err := rig.actor.AdvanceForRework(ctx, req)
	require.NoError(t, err)
	require.Equal(t, uint64(2), first.Epoch)
	require.Equal(t, node.StatusPending, first.Status)

	assertPreservedReworkState := func(stage string) {
		t.Helper()
		committed := readCommittedNodeState(t, rig)
		require.Equal(t, uint64(2), committed.CurrentEpoch, stage)
		require.Len(t, committed.Checkpoints, 1, stage)
		assert.Equal(t, sha2, committed.Checkpoints[0].FinalSHA, stage)
		require.NotNil(t, committed.Checkpoints[0].ArtifactsSnapshot, stage)
		assert.Equal(t, artifactKey, committed.Checkpoints[0].ArtifactsSnapshot.Key, stage)
		assert.Equal(t, sha1, committed.Dispatch.BaseSHA, stage)
		assert.Equal(t, mergeSource, committed.Dispatch.BasedSource, stage)

		view := decodeQCLedgerSnapshot(t, committed.QCLedgerSnapshot)
		require.Len(t, view.History, 1, stage)
		assert.Equal(t, "QC-001", view.History[0].ID, stage)
		assert.Equal(t, 2, view.NextSeq, stage)
		assert.False(t, view.ArbitrationExecuted, stage)
		assert.False(t, view.PendingFreshQC, stage)
	}
	assertPreservedReworkState("first advance")

	retry, err := rig.actor.AdvanceForRework(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), retry.Epoch, "the pending retry must not advance the epoch again")
	assert.Equal(t, node.StatusPending, retry.Status)
	assertPreservedReworkState("idempotent pending retry")

	// A worker resumed from the persisted StateManager must still see the prior checkpoint and its
	// staged artifact snapshot, not a fresh empty workspace.
	resumed, err := rig.freshActor().StartOrResume(ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: mergeSource,
		BaseSHA:     sha1,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), resumed.Epoch)
	require.Equal(t, node.StatusRunning, resumed.Status)

	boot, err := rig.freshActor().BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: 2})
	require.NoError(t, err)
	require.True(t, boot.OK)
	require.Len(t, boot.Checkpoints, 1)
	assert.Equal(t, uint64(1), boot.RestoredCheckpointSeq)
	assert.Equal(t, sha2, boot.Checkpoints[0].FinalSHA)
	require.NotNil(t, boot.Checkpoints[0].ArtifactsSnapshot)
	assert.Equal(t, artifactKey, boot.Checkpoints[0].ArtifactsSnapshot.Key)

	require.NotEmpty(t, rig.workers.startCalls)
	lastStart := rig.workers.startCalls[len(rig.workers.startCalls)-1].Req
	assert.Equal(t, sha1, lastStart.BaseSHA)
	assert.Equal(t, mergeSource, lastStart.BasedSource)
}

func TestNodeActor_AdvanceForReworkIdempotentClearCheckpointsPersists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	runID := "run-idempotent-clear"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/keep.zip")
	_, err = rig.actor.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{
		Epoch:    1,
		Snapshot: arbitrationLedgerSnapshot(t),
	})
	require.NoError(t, err)

	first, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		Reason:        "rework without a base change",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), first.Epoch)
	require.Len(t, readCommittedNodeState(t, rig).Checkpoints, 1, "a ref-only/no-op rework must preserve checkpoints")

	savesBefore := rig.sm.SaveCount()
	retry, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		ExpectedEpoch:    2,
		ClearCheckpoints: true,
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), retry.Epoch)
	assert.Equal(t, savesBefore+1, rig.sm.SaveCount(), "the idempotent ClearCheckpoints branch must persist its change")

	committed := readCommittedNodeState(t, rig)
	assert.Empty(t, committed.Checkpoints)
	assert.Empty(t, committed.QCLedgerSnapshot)

	fresh := rig.freshActor()
	state, err := fresh.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, state.Checkpoints, "a fresh actor must observe the persisted empty checkpoint list")
	snapshot, err := fresh.LoadQCLedgerSnapshot(ctx, &node.LoadQCLedgerSnapshotReq{})
	require.NoError(t, err)
	assert.Empty(t, snapshot.Snapshot, "a fresh actor must observe the persisted empty QC snapshot")
}

func TestNodeActor_AdvanceForReworkCorruptQCSnapshotIsPreserved(t *testing.T) {
	t.Parallel()
	corruptCases := []struct {
		name     string
		snapshot []byte
	}{
		{name: "invalid json", snapshot: []byte(`{"criteria":`)},
		{name: "duplicate issue id", snapshot: []byte(`{
			"criteria": {"quality": "Implementation quality"},
			"next_seq": 3,
			"history": [
				{"id": "QC-001", "criterion": "quality", "code": "one", "message": "first", "severity": "blocker"},
				{"id": "QC-001", "criterion": "quality", "code": "two", "message": "duplicate", "severity": "blocker"}
			]
		}`)},
	}
	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			runID := "run-corrupt-qc-" + strings.ReplaceAll(tc.name, " ", "-")
			nodeAddr := "worker.feature"
			rig := newTestRig(t, runID, nodeAddr)

			_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
			require.NoError(t, err)
			seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/keep.zip")
			// Save bypasses validation deliberately so the actor sees exactly the corrupt bytes.
			_, err = rig.actor.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{
				Epoch:    1,
				Snapshot: tc.snapshot,
			})
			require.NoError(t, err)

			req := &node.AdvanceForReworkReq{
				BaseSHA:       sha1,
				BasedSource:   "sofa/work/" + git.RunBranchSegment(runID) + "/merge_integrate",
				Reason:        "same-base rework with a corrupt QC ledger",
				ExpectedEpoch: 2,
			}
			first, err := rig.actor.AdvanceForRework(ctx, req)
			require.NoError(t, err, "a corrupt QC snapshot must never fail the rework RPC")
			require.Equal(t, uint64(2), first.Epoch)
			assert.Equal(t, tc.snapshot, readCommittedNodeState(t, rig).QCLedgerSnapshot,
				"the corrupt snapshot bytes must stay untouched")
			require.Len(t, readCommittedNodeState(t, rig).Checkpoints, 1)

			retry, err := rig.actor.AdvanceForRework(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, uint64(2), retry.Epoch, "the idempotent retry must not double-increment the epoch")
			assert.Equal(t, tc.snapshot, readCommittedNodeState(t, rig).QCLedgerSnapshot,
				"the retry must not rewrite the corrupt snapshot")
		})
	}
}

func TestNodeActor_AdvanceForReworkRealBaseChangeClearsStateAndIgnoresStaleEpoch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	runID := "run-real-base-change"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	startReq := baseStartReq(runID, nodeAddr)
	startReq.BaseAnchorRef = git.BaseBranchName(runID, nodeAddr)
	_, err := rig.actor.StartOrResume(ctx, startReq)
	require.NoError(t, err)
	seedCompletedCheckpoint(t, rig, 1, runID, nodeAddr, "runs/"+runID+"/checkpoints/stale.zip")
	_, err = rig.actor.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{
		Epoch:    1,
		Snapshot: arbitrationLedgerSnapshot(t),
	})
	require.NoError(t, err)

	resp, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:       sha2,
		BasedSource:   "merge/target",
		Reason:        "the integration tip moved",
		ExpectedEpoch: 2,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), resp.Epoch)

	afterBaseChange := readCommittedNodeState(t, rig)
	assert.Empty(t, afterBaseChange.Checkpoints, "a real base change must drop stale checkpoints")
	assert.Empty(t, afterBaseChange.QCLedgerSnapshot, "a real base change must drop the stale QC ledger")
	assert.Equal(t, sha2, afterBaseChange.Dispatch.BaseSHA)
	assert.Equal(t, "merge/target", afterBaseChange.Dispatch.BasedSource)
	assert.Empty(t, afterBaseChange.Dispatch.BaseAnchorRef,
		"the cached anchor belongs to the previous base and must not survive")

	stale, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		ExpectedEpoch: 1,
		BaseSHA:       sha3,
		BasedSource:   "must/not/apply",
		Reason:        "legacy duplicate",
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), stale.Epoch)
	assert.Equal(t, node.StatusPending, stale.Status)

	afterStale := readCommittedNodeState(t, rig)
	assert.Equal(t, afterBaseChange.CurrentEpoch, afterStale.CurrentEpoch)
	assert.Equal(t, afterBaseChange.Dispatch.BaseSHA, afterStale.Dispatch.BaseSHA)
	assert.Equal(t, afterBaseChange.Dispatch.BasedSource, afterStale.Dispatch.BasedSource)
	assert.Equal(t, afterBaseChange.Dispatch.BaseAnchorRef, afterStale.Dispatch.BaseAnchorRef)
	assert.Equal(t, afterBaseChange.Checkpoints, afterStale.Checkpoints)
	assert.Equal(t, afterBaseChange.QCLedgerSnapshot, afterStale.QCLedgerSnapshot)
}

// committedNodeState is the subset of the committed node_actor_v1 document these reset tests
// assert: the pinned dispatch pair and the execution epoch.
type committedNodeState struct {
	Dispatch             *node.DispatchSpec            `json:"dispatch"`
	CurrentEpoch         uint64                        `json:"current_epoch"`
	Checkpoints          []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`
	QCLedgerSnapshot     []byte                        `json:"qc_ledger_snapshot,omitempty"`
	PendingInterjections []session.HumanInterjection   `json:"pending_interjections,omitempty"`
	PendingEventAcks     []node.NodeEventNotification  `json:"pending_event_acks,omitempty"`
	PendingReleaseKeys   []string                      `json:"pending_release_keys,omitempty"`
}

// readCommittedNodeState decodes one snapshot of the committed (not staged) node_actor_v1 JSON, so
// a reset that stages state without saving it can never satisfy an assertion.
func readCommittedNodeState(t *testing.T, rig *testRig) committedNodeState {
	t.Helper()
	rig.sm.mu.Lock()
	raw, ok := rig.sm.persisted["node_actor_v1"]
	raw = append([]byte(nil), raw...)
	staged := len(rig.sm.staged)
	rig.sm.mu.Unlock()
	require.True(t, ok, "node state must be committed")
	require.Zero(t, staged, "reset must not leave staged state uncommitted")

	var doc committedNodeState
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.NotNil(t, doc.Dispatch)
	return doc
}

// readCommittedDispatch returns just the dispatch pair from the committed document.
func readCommittedDispatch(t *testing.T, rig *testRig) *node.DispatchSpec {
	t.Helper()
	return readCommittedNodeState(t, rig).Dispatch
}

// resetForRerunAndReadCommitted runs ResetForRerun and asserts it performed exactly one state
// write before returning the committed dispatch pair.
func resetForRerunAndReadCommitted(t *testing.T, rig *testRig, req *node.ResetForRerunReq) *node.DispatchSpec {
	t.Helper()
	savesBefore := rig.sm.SaveCount()
	_, err := rig.actor.ResetForRerun(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, savesBefore+1, rig.sm.SaveCount(), "ResetForRerun must commit exactly one state write")
	return readCommittedDispatch(t, rig)
}

func TestNodeActor_ResetForRerunClearBaseSHAClearsBasedSource(t *testing.T) {
	ctx := context.Background()
	runID := "run-reset-basepair"
	nodeAddr := "worker.feature"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	mergeBranch := git.WorkBranchName(runID, nodeAddr)
	rework, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
		BaseSHA:     sha2,
		BasedSource: mergeBranch,
		Reason:      "merge conflict",
	})
	require.NoError(t, err)

	// Precondition: the rework pinned the merge-integration pair at its own epoch.
	before := readCommittedNodeState(t, rig)
	require.Equal(t, sha2, before.Dispatch.BaseSHA)
	require.Equal(t, mergeBranch, before.Dispatch.BasedSource)
	require.Equal(t, rework.Epoch, before.CurrentEpoch, "rework epoch must be persisted")

	savesBefore := rig.sm.SaveCount()
	resp, err := rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{
		ClearBaseSHA: true,
		Reason:       "upstream fallback cascade",
	})
	require.NoError(t, err)
	assert.Equal(t, node.StatusPending, resp.Status)
	assert.Equal(t, savesBefore+1, rig.sm.SaveCount(), "reset must commit exactly one state write")
	assert.Equal(t, rework.Epoch+1, resp.Epoch, "reset must bump the execution epoch by exactly one")

	after := readCommittedNodeState(t, rig)
	assert.Equal(t, resp.Epoch, after.CurrentEpoch, "persisted epoch must match the reset response")
	assert.Empty(t, after.Dispatch.BaseSHA, "ClearBaseSHA must clear the pinned base sha")
	assert.Empty(t, after.Dispatch.BasedSource, "ClearBaseSHA must clear the pinned base source")
}

func TestNodeActor_ResetForRerunBasePairPrecedence(t *testing.T) {
	ctx := context.Background()
	runID := "run-reset-basepair"
	nodeAddr := "worker.feature"
	mergeBranch := git.WorkBranchName(runID, nodeAddr)

	cases := []struct {
		name       string
		req        *node.ResetForRerunReq
		wantSHA    string
		wantSource string
	}{
		{
			name:       "clear then repin both",
			req:        &node.ResetForRerunReq{ClearBaseSHA: true, BaseSHA: sha1, BasedSource: "main"},
			wantSHA:    sha1,
			wantSource: "main",
		},
		{
			name:       "clear then repin sha only",
			req:        &node.ResetForRerunReq{ClearBaseSHA: true, BaseSHA: sha1},
			wantSHA:    sha1,
			wantSource: "",
		},
		{
			name:       "clear then repin source only",
			req:        &node.ResetForRerunReq{ClearBaseSHA: true, BasedSource: "release/v1"},
			wantSHA:    "",
			wantSource: "release/v1",
		},
		{
			name:       "clear trims padded explicit values",
			req:        &node.ResetForRerunReq{ClearBaseSHA: true, BaseSHA: "  " + sha1 + "  ", BasedSource: "\tmain "},
			wantSHA:    sha1,
			wantSource: "main",
		},
		{
			name:       "clear ignores whitespace only values",
			req:        &node.ResetForRerunReq{ClearBaseSHA: true, BaseSHA: "   ", BasedSource: "\t\n"},
			wantSHA:    "",
			wantSource: "",
		},
		{
			name:       "no clear preserves pair",
			req:        &node.ResetForRerunReq{Reason: "manual rerun"},
			wantSHA:    sha2,
			wantSource: mergeBranch,
		},
		{
			name:       "no clear explicit override both",
			req:        &node.ResetForRerunReq{BaseSHA: sha1, BasedSource: "main"},
			wantSHA:    sha1,
			wantSource: "main",
		},
		{
			name:       "no clear explicit sha only keeps source",
			req:        &node.ResetForRerunReq{BaseSHA: " " + sha1 + " "},
			wantSHA:    sha1,
			wantSource: mergeBranch,
		},
		{
			name:       "no clear explicit source only keeps sha",
			req:        &node.ResetForRerunReq{BasedSource: "\trelease/v1  "},
			wantSHA:    sha2,
			wantSource: "release/v1",
		},
		{
			name:       "no clear whitespace only values keep pair",
			req:        &node.ResetForRerunReq{BaseSHA: "  ", BasedSource: "\t"},
			wantSHA:    sha2,
			wantSource: mergeBranch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTestRig(t, runID, nodeAddr)
			_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
			require.NoError(t, err)
			_, err = rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{
				BaseSHA:     sha2,
				BasedSource: mergeBranch,
				Reason:      "merge conflict",
			})
			require.NoError(t, err)

			before := readCommittedDispatch(t, rig)
			require.Equal(t, sha2, before.BaseSHA)
			require.Equal(t, mergeBranch, before.BasedSource)

			after := resetForRerunAndReadCommitted(t, rig, tc.req)
			assert.Equal(t, tc.wantSHA, after.BaseSHA)
			assert.Equal(t, tc.wantSource, after.BasedSource)
		})
	}
}

func TestNodeActor_DispatchSpecImportsAndProviderHeadersJSONRoundTrip(t *testing.T) {
	importSources := cty.TupleVal([]cty.Value{
		cty.ObjectVal(map[string]cty.Value{
			"id":   cty.StringVal("art-1"),
			"name": cty.StringVal("design_spec"),
		}),
	})
	nestedMarkedHeaders := cty.MapVal(map[string]cty.Value{
		"X-Api-Key": cty.StringVal("hdr-secret").Mark(golden.SensitiveMark),
		"X-Trace":   cty.StringVal("trace-1"),
	})
	rootMarkedHeaders := cty.MapVal(map[string]cty.Value{
		"Authorization": cty.StringVal("Bearer root-secret"),
	}).Mark(golden.SensitiveMark)

	spec := node.DispatchSpec{
		RunID:    "run-json-codec",
		NodeAddr: "worker.impl",
		RepoURL:  "https://example.com/repo.git",
		Worker: workerPlan(t, workerspec.Config{
			Imports: map[string]workerspec.ImportArtifact{
				"design_spec": {
					Name:    "design_spec",
					Desc:    "imported spec",
					Path:    "design_spec.md",
					Sources: importSources,
				},
			},
		}),
		ModelProviders: map[string]provider.Config{
			"nested": {
				Type:     provider.TypeOpenAI,
				Endpoint: "https://api.example.com",
				Headers:  nestedMarkedHeaders,
			},
			"root": {
				Type:     provider.TypeAnthropic,
				Endpoint: "https://anthropic.example.com",
				Headers:  rootMarkedHeaders,
			},
		},
	}

	rawSpec, err := json.Marshal(spec)
	require.NoError(t, err)

	var decodedSpec node.DispatchSpec
	require.NoError(t, json.Unmarshal(rawSpec, &decodedSpec))

	// Also verify daemon.StartNodeRequest round-trip. The substrate carries the sofa-only
	// `worker` block as opaque JSON, so the test marshals it exactly as the producer does.
	workerJSON, err := json.Marshal(decodedSpec.Worker)
	require.NoError(t, err)
	startReq := daemon.StartNodeRequest{
		RunID:          spec.RunID,
		NodeAddr:       spec.NodeAddr,
		Epoch:          1,
		RepoURL:        spec.RepoURL,
		Worker:         workerJSON,
		ModelProviders: decodedSpec.ModelProviders,
	}
	rawStart, err := json.Marshal(startReq)
	require.NoError(t, err)

	var decodedStart daemon.StartNodeRequest
	require.NoError(t, json.Unmarshal(rawStart, &decodedStart))

	var decodedWorker workerspec.Config
	require.NoError(t, json.Unmarshal(decodedStart.Worker, &decodedWorker))
	gotImport := decodedWorker.Imports["design_spec"]
	require.NotEqual(t, cty.NilVal, gotImport.Sources)
	require.Equal(t, 1, gotImport.Sources.LengthInt())
	assert.Equal(t, "art-1", gotImport.Sources.Index(cty.NumberIntVal(0)).GetAttr("id").AsString())

	gotNested := decodedStart.ModelProviders["nested"]
	normNested, err := provider.NormalizeHeaders(gotNested.Headers)
	require.NoError(t, err)
	assert.True(t, provider.HeadersSensitive(normNested), "nested sensitive mark must survive JSON round-trip")
	unmarkedNested, _ := normNested.UnmarkDeep()
	assert.Equal(t, "hdr-secret", unmarkedNested.Index(cty.StringVal("X-Api-Key")).AsString())
	assert.Equal(t, "trace-1", unmarkedNested.Index(cty.StringVal("X-Trace")).AsString())
	assert.True(t, normNested.Index(cty.StringVal("X-Api-Key")).HasMark(golden.SensitiveMark))
	assert.False(t, normNested.Index(cty.StringVal("X-Trace")).HasMark(golden.SensitiveMark))

	gotRoot := decodedStart.ModelProviders["root"]
	normRoot, err := provider.NormalizeHeaders(gotRoot.Headers)
	require.NoError(t, err)
	assert.True(t, provider.HeadersSensitive(normRoot), "root sensitive mark must survive JSON round-trip")
	assert.True(t, normRoot.HasMark(golden.SensitiveMark))
	unmarkedRoot, _ := normRoot.UnmarkDeep()
	assert.Equal(t, "Bearer root-secret", unmarkedRoot.Index(cty.StringVal("Authorization")).AsString())
}

func TestNodeActor_RecordAfterStepsMirrorIsIdempotentReadModel(t *testing.T) {
	ctx := context.Background()
	runID := "run-after-mirror"
	nodeAddr := "worker.build"
	rig := newTestRig(t, runID, nodeAddr)

	empty, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, empty.AfterSteps)

	first, err := rig.actor.RecordAfterSteps(ctx, &node.RecordAfterStepsReq{AfterSteps: []node.AfterStepRecord{
		{Index: 0, Address: "action.tool.list", Kind: "action", Status: node.StatusRunning, Output: json.RawMessage(`{"files":["a"]}`)},
		{Index: 1, Address: "action.git_push.main", Kind: "action", Status: node.StatusPending},
	}})
	require.NoError(t, err)
	require.NotNil(t, first)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.AfterSteps, 2)
	assert.Equal(t, "action.tool.list", state.AfterSteps[0].Address)
	assert.Equal(t, node.StatusRunning, state.AfterSteps[0].Status)
	assert.JSONEq(t, `{"files":["a"]}`, string(state.AfterSteps[0].Output))
	assert.Equal(t, node.StatusPending, state.AfterSteps[1].Status)

	// A second write replaces the slice outright: the mirror is a read model, not a log.
	updated := []node.AfterStepRecord{
		{Index: 0, Address: "action.tool.list", Kind: "action", Status: node.StatusSucceeded, Output: json.RawMessage(`{"files":["a"]}`), UpdatedBranch: "sofa/run-after-mirror/worker.build", UpdatedSHA: "sha-after"},
	}
	_, err = rig.actor.RecordAfterSteps(ctx, &node.RecordAfterStepsReq{AfterSteps: updated})
	require.NoError(t, err)
	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.AfterSteps, 1)
	assert.Equal(t, node.StatusSucceeded, state.AfterSteps[0].Status)
	assert.Equal(t, "sha-after", state.AfterSteps[0].UpdatedSHA)

	// An empty write clears the mirror (rerun/epoch reset path).
	_, err = rig.actor.RecordAfterSteps(ctx, &node.RecordAfterStepsReq{})
	require.NoError(t, err)
	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Empty(t, state.AfterSteps)
}

// trapHumanOptions is the canonical option set for the trap-human decision tests.
func trapHumanOptions() []node.TrapOption {
	return []node.TrapOption{
		{ID: "approve", Label: "Approve"},
		{ID: "reject", Label: "Reject", RequireFeedback: true},
	}
}

func raiseTrapHumanCard(t *testing.T, rig *testRig, runID string) *node.RaiseTrapDecisionResp {
	t.Helper()
	ctx := context.Background()
	resp, err := rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:      "trap-card-run-review-0",
		Prompt:      "Ship this revision?",
		TrapType:    "human",
		TrapName:    "review",
		CommitSHA:   sha2,
		TrapOptions: trapHumanOptions(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted)
	return resp
}

func TestNodeActor_RaiseTrapHumanDecisionCard(t *testing.T) {
	ctx := context.Background()
	runID := "run-trap-card"
	nodeAddr := "worker.ship"
	rig := newTestRig(t, runID, nodeAddr)

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, uint64(1), startResp.Epoch)

	arts := []artifact.PublishedArtifact{{ID: "art-1", Name: "report", RelPath: "report.md", Type: "file"}}
	resp, err := rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:      "trap-card-run-trap-card-worker.ship-0",
		Prompt:      "Ship this revision?",
		Context:     "after chain step 0",
		TrapType:    "human",
		TrapName:    "review",
		CommitSHA:   sha2,
		Artifacts:   arts,
		TrapOptions: trapHumanOptions(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Card)

	card := resp.Card
	assert.Equal(t, node.DecisionKindTrapHuman, card.Kind)
	assert.Equal(t, node.DecisionStatusPending, card.Status)
	assert.Equal(t, "trap-card-run-trap-card-worker.ship-0", card.CardID)
	assert.Equal(t, "human", card.TrapType)
	assert.Equal(t, "review", card.TrapName)
	assert.Equal(t, "Ship this revision?", card.Question)
	assert.Equal(t, sha2, card.CommitSHA)
	assert.Equal(t, arts, card.Artifacts)
	assert.Equal(t, trapHumanOptions(), card.TrapOptions)
	assert.Empty(t, card.Options, "legacy string options must stay untouched for non-legacy kinds")
	assert.Equal(t, node.StatusWaitingHuman, resp.Status)
	assert.Equal(t, uint64(1), resp.Epoch, "raising a trap card must not bump the epoch")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusWaitingHuman, state.Status)
	assert.Equal(t, uint64(1), state.CurrentEpoch)
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, node.DecisionStatusPending, state.DecisionCards[0].Status)

	// Raising the same card id again is idempotent and keeps a single pending card.
	_, err = rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:      card.CardID,
		Prompt:      "Ship this revision?",
		TrapType:    "human",
		TrapName:    "review",
		CommitSHA:   sha2,
		TrapOptions: trapHumanOptions(),
	})
	require.NoError(t, err)
	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Len(t, state.DecisionCards, 1, "re-raising the same trap card must be idempotent")
}

func TestNodeActor_SubmitTrapHumanDecisionRequiresFeedback(t *testing.T) {
	ctx := context.Background()
	runID := "run-trap-feedback"
	nodeAddr := "worker.ship"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	raised := raiseTrapHumanCard(t, rig, runID)

	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         raised.Card.CardID,
		SelectedOption: "reject",
		AnswerText:     "   ",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, node.ErrInvalidInput)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
	assert.Contains(t, err.Error(), "required")

	state, stateErr := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, stateErr)
	assert.Equal(t, node.StatusWaitingHuman, state.Status)
	assert.Equal(t, uint64(1), state.CurrentEpoch)
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, node.DecisionStatusPending, state.DecisionCards[0].Status)

	// An unknown option is rejected without answering the card.
	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         raised.Card.CardID,
		SelectedOption: "not-an-option",
		AnswerText:     "feedback",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
}

func TestNodeActor_SubmitTrapHumanDecisionPassOnDoesNotBumpEpoch(t *testing.T) {
	ctx := context.Background()
	runID := "run-trap-pass"
	nodeAddr := "worker.ship"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	before, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	raised := raiseTrapHumanCard(t, rig, runID)
	startCallsBefore := len(rig.workers.startCalls)

	resp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         raised.Card.CardID,
		SelectedOption: "approve",
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.False(t, resp.AutoResumed, "a trap answer must never auto-resume a worker")
	assert.Equal(t, uint64(1), resp.Epoch, "a trap answer must not bump the epoch")
	require.NotNil(t, resp.Card)
	assert.Equal(t, node.DecisionStatusAnswered, resp.Card.Status)
	assert.Equal(t, "approve", resp.Card.SelectedOption)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), state.CurrentEpoch)
	assert.NotEqual(t, node.StatusQueuedSlot, state.Status, "a trap answer must not queue a worker slot")
	assert.Equal(t, before.LeaseID, state.LeaseID, "a trap answer must not clear or re-claim the lease")
	assert.Equal(t, before.LeaseKey, state.LeaseKey)
	assert.Len(t, rig.workers.startCalls, startCallsBefore, "a trap answer must not re-dispatch the worker")

	rig.runNotify.mu.Lock()
	var answers []node.NodeEventNotification
	for _, ev := range rig.runNotify.events {
		if ev.TrapAnswer != nil {
			answers = append(answers, ev)
		}
	}
	rig.runNotify.mu.Unlock()
	require.Len(t, answers, 1, "exactly one TrapAnswer event must be emitted")
	answer := answers[0].TrapAnswer
	assert.Equal(t, raised.Card.CardID, answers[0].TrapAnswer.CardID)
	assert.Equal(t, "human", answer.TrapType)
	assert.Equal(t, "review", answer.TrapName)
	assert.Equal(t, "approve", answer.SelectedOption)
	assert.Equal(t, "approve", answer.Outcome)
	assert.Equal(t, uint64(1), answer.Epoch)
}

func presignDispatchReq(runID, nodeAddr string) *node.StartOrResumeReq {
	req := baseStartReq(runID, nodeAddr)
	req.PlanBlobKey = "runs/" + runID + "/plan/plan.sofaplan"
	req.PlanSHA256 = strings.Repeat("a", 64)
	req.Imports = []artifact.ImportRequest{{
		Name:    "upstream",
		RelPath: "upstream",
		Sources: []artifact.ImportSource{{Artifact: artifact.PublishedArtifact{
			ID:        "art_up",
			Name:      "upstream",
			BlobKey:   "runs/upstream-run/artifacts/art_up.zip",
			SHA256:    strings.Repeat("b", 64),
			SizeBytes: 12,
		}}},
	}}
	return req
}

func TestNodeActor_DispatchPopulatesPresignedGetURLs(t *testing.T) {
	ctx := context.Background()
	runID := "run-presign-dispatch"
	nodeAddr := "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	req := presignDispatchReq(runID, nodeAddr)
	resp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, resp.Status)

	require.Len(t, rig.workers.startCalls, 1)
	urls := rig.workers.startCalls[0].Req.PresignedGetURLs
	require.Len(t, urls, 2, "plan plus every import artifact must be presigned")
	assert.Contains(t, urls[req.PlanBlobKey], req.PlanBlobKey)
	assert.Contains(t, urls["runs/upstream-run/artifacts/art_up.zip"], "art_up.zip")
}

func TestNodeActor_DispatchWithoutPresignerKeepsURLMapEmpty(t *testing.T) {
	ctx := context.Background()
	runID := "run-local-dispatch"
	nodeAddr := "worker.impl"
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	resp, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, resp.Status)
	require.Len(t, rig.workers.startCalls, 1)
	assert.Empty(t, rig.workers.startCalls[0].Req.PresignedGetURLs,
		"a non-Presigner store must leave the map empty instead of failing dispatch")
}

func TestNodeActor_MintScopedBlobURLAllowList(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint"
	nodeAddr := "worker.impl"
	rig := newTestRigWithStore(t, runID, nodeAddr, &fakePresigner{})

	req := presignDispatchReq(runID, nodeAddr)
	startResp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	require.Equal(t, uint64(1), startResp.Epoch)
	remote, err := node.NewRemoteNodeControlPlane(rig.stub, startResp.Epoch)
	require.NoError(t, err)

	sum := strings.Repeat("a", 64)
	nodeKey := checkpointNodeKeyForTest(nodeAddr)
	otherNodeKey := checkpointNodeKeyForTest("worker.other")

	allowed := []node.MintScopedBlobURLReq{
		{Epoch: startResp.Epoch, Method: http.MethodPut, Key: daemon.NodeLogBlobKey(runID, nodeAddr, startResp.Epoch), SHA256: sum, SizeBytes: 42},
		{Epoch: startResp.Epoch, Method: http.MethodPut, Key: "runs/" + runID + "/artifacts/art_new.zip", SHA256: sum, SizeBytes: 42},
		{Epoch: startResp.Epoch, Method: http.MethodPut, Key: fmt.Sprintf("runs/%s/checkpoints/%s/seq-000001-e%d-artifacts.zip", runID, nodeKey, startResp.Epoch), SHA256: sum, SizeBytes: 42},
		{Epoch: startResp.Epoch, Method: http.MethodGet, Key: req.PlanBlobKey},
		{Epoch: startResp.Epoch, Method: http.MethodHead, Key: req.PlanBlobKey},
		{Epoch: startResp.Epoch, Method: http.MethodGet, Key: "runs/upstream-run/artifacts/art_up.zip"},
		{Epoch: startResp.Epoch, Method: http.MethodGet, Key: fmt.Sprintf("runs/%s/checkpoints/%s/seq-000002-e1-artifacts.zip", runID, nodeKey)},
	}
	for _, r := range allowed {
		got, mintErr := remote.MintScopedBlobURL(ctx, r)
		require.NoErrorf(t, mintErr, "method=%s key=%s", r.Method, r.Key)
		require.NotEmptyf(t, got.URL, "method=%s key=%s", r.Method, r.Key)
		assert.Equalf(t, r.Method, got.Method, "method=%s key=%s", r.Method, r.Key)
	}

	denied := []struct {
		name string
		req  node.MintScopedBlobURLReq
	}{
		{"zero epoch", node.MintScopedBlobURLReq{Epoch: 0, Method: http.MethodGet, Key: req.PlanBlobKey}},
		{"stale epoch", node.MintScopedBlobURLReq{Epoch: startResp.Epoch + 1, Method: http.MethodGet, Key: req.PlanBlobKey}},
		{"other run artifact", node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: http.MethodPut, Key: "runs/other-run/artifacts/art_new.zip", SHA256: sum, SizeBytes: 1}},
		{"other node log", node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: http.MethodPut, Key: daemon.NodeLogBlobKey(runID, "worker.other", startResp.Epoch), SHA256: sum, SizeBytes: 1}},
		{"other node checkpoint", node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: http.MethodPut, Key: fmt.Sprintf("runs/%s/checkpoints/%s/seq-000001-e1-artifacts.zip", runID, otherNodeKey), SHA256: sum, SizeBytes: 1}},
		{"put plan", node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: http.MethodPut, Key: req.PlanBlobKey, SHA256: sum, SizeBytes: 1}},
		{"path traversal", node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: http.MethodGet, Key: "runs/../secret"}},
	}
	for _, tc := range denied {
		_, mintErr := remote.MintScopedBlobURL(ctx, tc.req)
		require.Errorf(t, mintErr, "case %q must be denied", tc.name)
		if tc.req.Epoch != startResp.Epoch || tc.req.Epoch == 0 {
			require.ErrorIsf(t, mintErr, checkpoint.ErrStaleEpoch, "case %q", tc.name)
			continue
		}
		require.ErrorIsf(t, mintErr, blob.ErrInvalidKey, "case %q", tc.name)
	}
}

func TestNodeActor_MintScopedBlobURLPresignUnavailable(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint-local"
	nodeAddr := "worker.impl"
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	req := presignDispatchReq(runID, nodeAddr)
	startResp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)

	got, err := rig.actor.MintScopedBlobURL(ctx, &node.MintScopedBlobURLReq{
		Epoch:  startResp.Epoch,
		Method: http.MethodGet,
		Key:    req.PlanBlobKey,
	})
	require.NoError(t, err)
	assert.False(t, got.OK)
	assert.Equal(t, "PRESIGN_UNAVAILABLE", got.ErrorCode)
	assert.Empty(t, got.URL)
}

func TestNodeActor_MintScopedBlobURLMethodValidation(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint-method"
	nodeAddr := "worker.impl"
	rig := newTestRigWithStore(t, runID, nodeAddr, &fakePresigner{})

	req := presignDispatchReq(runID, nodeAddr)
	startResp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	remote, err := node.NewRemoteNodeControlPlane(rig.stub, startResp.Epoch)
	require.NoError(t, err)

	sum := strings.Repeat("a", 64)
	logKey := daemon.NodeLogBlobKey(runID, nodeAddr, startResp.Epoch)

	// Accepted verbs are case-insensitive.
	for _, method := range []string{"get", "Get", "HEAD", "head", "PUT", "Put"} {
		mintReq := node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: method, Key: req.PlanBlobKey}
		if strings.EqualFold(method, http.MethodPut) {
			mintReq = node.MintScopedBlobURLReq{Epoch: startResp.Epoch, Method: method, Key: logKey, SHA256: sum, SizeBytes: 1}
		}
		got, mintErr := remote.MintScopedBlobURL(ctx, mintReq)
		require.NoErrorf(t, mintErr, "method=%q", method)
		assert.Equal(t, strings.ToUpper(method), got.Method, "method=%q", method)
	}

	// Empty and unsupported verbs are denied with the invalid-key sentinel, never defaulted.
	for _, method := range []string{"", "  ", "DELETE", "PATCH", "POST", "OPTIONS", "getty"} {
		_, mintErr := remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
			Epoch:     startResp.Epoch,
			Method:    method,
			Key:       logKey,
			SHA256:    sum,
			SizeBytes: 1,
		})
		require.Errorf(t, mintErr, "method=%q must be denied", method)
		require.ErrorIsf(t, mintErr, blob.ErrInvalidKey, "method=%q", method)
	}

	// The raw actor response must carry BLOB_INVALID_KEY, not INVALID_INPUT.
	raw, err := rig.actor.MintScopedBlobURL(ctx, &node.MintScopedBlobURLReq{
		Epoch:  startResp.Epoch,
		Method: http.MethodDelete,
		Key:    logKey,
	})
	require.NoError(t, err)
	assert.False(t, raw.OK)
	assert.Equal(t, "BLOB_INVALID_KEY", raw.ErrorCode)
}

func TestNodeActor_MintScopedBlobURLCheckpointKeyRequiresCanonicalSequence(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint-seq"
	nodeAddr := "worker.impl"
	rig := newTestRigWithStore(t, runID, nodeAddr, &fakePresigner{})

	req := presignDispatchReq(runID, nodeAddr)
	startResp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	remote, err := node.NewRemoteNodeControlPlane(rig.stub, startResp.Epoch)
	require.NoError(t, err)

	sum := strings.Repeat("a", 64)
	nodeKey := checkpointNodeKeyForTest(nodeAddr)
	checkpointKey := func(seq string) string {
		return fmt.Sprintf("runs/%s/checkpoints/%s/seq-%s-e%d-artifacts.zip", runID, nodeKey, seq, startResp.Epoch)
	}

	// Canonical six-digit sequence is allowed for PUT (and for historical GET).
	got, err := remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
		Epoch:     startResp.Epoch,
		Method:    http.MethodPut,
		Key:       checkpointKey("000001"),
		SHA256:    sum,
		SizeBytes: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPut, got.Method)

	for _, seq := range []string{"1", "01", "00001", "0000001", "00000001", "abc123", "-00001", "000000 "} {
		key := checkpointKey(seq)
		_, putErr := remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
			Epoch:     startResp.Epoch,
			Method:    http.MethodPut,
			Key:       key,
			SHA256:    sum,
			SizeBytes: 1,
		})
		require.Errorf(t, putErr, "PUT seq=%q must be denied", seq)
		require.ErrorIsf(t, putErr, blob.ErrInvalidKey, "PUT seq=%q", seq)

		_, getErr := remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
			Epoch:  startResp.Epoch,
			Method: http.MethodGet,
			Key:    key,
		})
		require.Errorf(t, getErr, "GET seq=%q must be denied", seq)
		require.ErrorIsf(t, getErr, blob.ErrInvalidKey, "GET seq=%q", seq)
	}
}

// TestNodeActor_MintScopedBlobURLRequiresActiveExecution covers QC-004 and part of
// QC-007: leaving active execution fences minting even when the epoch is unchanged.
func TestNodeActor_MintScopedBlobURLRequiresActiveExecution(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		outcome  runner.OutcomeStatus
		expected node.NodeStatus
	}{
		{"failed", runner.StatusFailed, node.StatusFailed},
		{"waiting human", runner.StatusWaitingHuman, node.StatusWaitingHuman},
		{"succeeded", runner.StatusSucceeded, node.StatusSucceeded},
		{"fallback triggered", runner.StatusFallbackTriggered, node.StatusFallbackTriggered},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := "run-mint-inactive-" + strings.ReplaceAll(tc.name, " ", "-")
			nodeAddr := "worker.impl"
			store := &fakePresigner{}
			rig := newTestRigWithStore(t, runID, nodeAddr, store)

			start, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
			require.NoError(t, err)
			require.Equal(t, node.StatusRunning, start.Status)

			out, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
				RunID:    runID,
				NodeAddr: nodeAddr,
				Epoch:    start.Epoch,
				Outcome:  runner.NodeOutcome{Status: tc.outcome, FailureReason: "left active execution"},
			})
			require.NoError(t, err)
			require.True(t, out.Accepted)
			require.Equal(t, tc.expected, out.Status)
			require.Equal(t, start.Epoch, out.CurrentEpoch,
				"the epoch is unchanged, so only the active-execution fence can deny minting")

			store.reset()
			got, err := rig.actor.MintScopedBlobURL(ctx, &node.MintScopedBlobURLReq{
				Epoch:     start.Epoch,
				Method:    http.MethodPut,
				Key:       daemon.NodeLogBlobKey(runID, nodeAddr, start.Epoch),
				SHA256:    strings.Repeat("a", 64),
				SizeBytes: 1,
			})
			require.NoError(t, err)
			assert.False(t, got.OK)
			assert.True(t, got.StaleEpoch)
			assert.Equal(t, "STALE_EPOCH", got.ErrorCode)
			assert.Zero(t, store.callCount(), "a fenced request must never reach the presigner")
		})
	}
}

// TestNodeActor_MintScopedBlobURLDeniedWhileManuallyPaused covers the manual-pause
// half of QC-007's denial matrix.
func TestNodeActor_MintScopedBlobURLDeniedWhileManuallyPaused(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint-paused"
	nodeAddr := "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	start, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
	require.NoError(t, err)
	pauseResp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "maintenance"})
	require.NoError(t, err)
	require.True(t, pauseResp.AbortedWorker)

	store.reset()
	got, err := rig.actor.MintScopedBlobURL(ctx, &node.MintScopedBlobURLReq{
		Epoch:     pauseResp.Epoch,
		Method:    http.MethodPut,
		Key:       daemon.NodeLogBlobKey(runID, nodeAddr, pauseResp.Epoch),
		SHA256:    strings.Repeat("a", 64),
		SizeBytes: 1,
	})
	require.NoError(t, err)
	assert.False(t, got.OK)
	assert.True(t, got.StaleEpoch)
	assert.Equal(t, "STALE_EPOCH", got.ErrorCode)
	assert.Zero(t, store.callCount(), "a paused node must never receive a scoped URL")
	assert.Greater(t, pauseResp.Epoch, start.Epoch, "sanity: immediate pause bumps the epoch")
}

// TestNodeActor_MintScopedBlobURLRejectsInvalidPutThroughRPC covers QC-007's
// digest/size validation precedence at the remote-client boundary.
func TestNodeActor_MintScopedBlobURLRejectsInvalidPutThroughRPC(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint-invalid-put"
	nodeAddr := "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	start, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
	require.NoError(t, err)
	remote, err := node.NewRemoteNodeControlPlane(rig.stub, start.Epoch)
	require.NoError(t, err)
	logKey := daemon.NodeLogBlobKey(runID, nodeAddr, start.Epoch)

	store.reset()
	_, err = remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
		Epoch:     start.Epoch,
		Method:    http.MethodPut,
		Key:       logKey,
		SHA256:    "not-a-sha256",
		SizeBytes: 1,
	})
	require.ErrorIs(t, err, blob.ErrDigestMismatch)

	_, err = remote.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
		Epoch:     start.Epoch,
		Method:    http.MethodPut,
		Key:       logKey,
		SHA256:    strings.Repeat("a", 64),
		SizeBytes: -1,
	})
	require.ErrorIs(t, err, blob.ErrDigestMismatch)

	assert.Zero(t, store.callCount(), "invalid PUT requests must never be signed")
}

// TestNodeActor_MintScopedBlobURLRejectsUnownedObjectsAtCurrentEpoch covers QC-007:
// a current-epoch request still cannot name another node's log or another epoch's
// checkpoint staging object.
func TestNodeActor_MintScopedBlobURLRejectsUnownedObjectsAtCurrentEpoch(t *testing.T) {
	ctx := context.Background()
	runID := "run-mint-unowned"
	nodeAddr := "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	start, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
	require.NoError(t, err)
	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "promote epoch"})
	require.NoError(t, err)
	resume, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Greater(t, resume.Epoch, start.Epoch)
	currentEpoch := resume.Epoch

	remote, err := node.NewRemoteNodeControlPlane(rig.stub, currentEpoch)
	require.NoError(t, err)
	nodeKey := checkpointNodeKeyForTest(nodeAddr)
	otherNodeKey := checkpointNodeKeyForTest("worker.other")
	sum := strings.Repeat("a", 64)

	denied := []node.MintScopedBlobURLReq{
		{
			Epoch:     currentEpoch,
			Method:    http.MethodPut,
			Key:       daemon.NodeLogBlobKey(runID, "worker.other", currentEpoch),
			SHA256:    sum,
			SizeBytes: 1,
		},
		{
			Epoch:     currentEpoch,
			Method:    http.MethodPut,
			Key:       fmt.Sprintf("runs/%s/checkpoints/%s/seq-000001-e%d-artifacts.zip", runID, nodeKey, start.Epoch),
			SHA256:    sum,
			SizeBytes: 1,
		},
		{
			Epoch:  currentEpoch,
			Method: http.MethodGet,
			Key:    fmt.Sprintf("runs/%s/checkpoints/%s/seq-000001-e%d-artifacts.zip", runID, otherNodeKey, currentEpoch),
		},
	}
	store.reset()
	for i, req := range denied {
		_, mintErr := remote.MintScopedBlobURL(ctx, req)
		require.ErrorIs(t, mintErr, blob.ErrInvalidKey, "case %d: %s", i, req.Key)
	}
	assert.Zero(t, store.callCount(), "unowned objects must never be signed")
}

// TestNodeActor_MintScopedBlobURLClampsTTL covers QC-005: TTLSeconds must be bounded
// in seconds before conversion so huge positives cannot wrap into a negative duration.
func TestNodeActor_MintScopedBlobURLClampsTTL(t *testing.T) {
	ctx := context.Background()
	const sigV4MaxTTL = 7 * 24 * time.Hour
	cases := []struct {
		name       string
		ttlSeconds int64
		want       time.Duration
	}{
		{"default", 0, blob.DefaultPresignTTL},
		{"explicit", 300, 5 * time.Minute},
		{"max int64", math.MaxInt64, sigV4MaxTTL},
		{"beyond sigv4 cap", int64(8 * 24 * 3600), sigV4MaxTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := "run-mint-ttl-" + strings.ReplaceAll(tc.name, " ", "-")
			nodeAddr := "worker.impl"
			store := &fakePresigner{}
			rig := newTestRigWithStore(t, runID, nodeAddr, store)

			start, err := rig.actor.StartOrResume(ctx, presignDispatchReq(runID, nodeAddr))
			require.NoError(t, err)

			before := time.Now()
			got, err := rig.actor.MintScopedBlobURL(ctx, &node.MintScopedBlobURLReq{
				Epoch:      start.Epoch,
				Method:     http.MethodPut,
				Key:        daemon.NodeLogBlobKey(runID, nodeAddr, start.Epoch),
				SHA256:     strings.Repeat("a", 64),
				SizeBytes:  1,
				TTLSeconds: tc.ttlSeconds,
			})
			require.NoError(t, err)
			require.True(t, got.OK)
			assert.Equal(t, tc.want, store.lastTTL(), "the TTL handed to the presigner must be clamped in seconds")
			assert.WithinDuration(t, before.Add(tc.want), got.ExpiresAt, 30*time.Second)
		})
	}
}

// TestNodeActor_DispatchPresignsHistoricalCheckpointSnapshots covers QC-006.
func TestNodeActor_DispatchPresignsHistoricalCheckpointSnapshots(t *testing.T) {
	ctx := context.Background()
	runID := "run-presign-ckpt"
	nodeAddr := "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	req := presignDispatchReq(runID, nodeAddr)
	start, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	require.Len(t, rig.workers.startCalls, 1)

	remote, err := node.NewRemoteNodeControlPlane(rig.stub, start.Epoch)
	require.NoError(t, err)
	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, start.Epoch)
	seq, err := remote.BeginCheckpoint(ctx, start.Epoch, ckptBranch, sha1, session.DiaryInput{
		Completed: []string{"step"},
		NextSteps: []string{"next"},
	})
	require.NoError(t, err)
	snapshotKey := fmt.Sprintf("runs/%s/checkpoints/%s/seq-%06d-e%d-artifacts.zip",
		runID, checkpointNodeKeyForTest(nodeAddr), seq, start.Epoch)
	err = remote.CompleteCheckpoint(ctx, start.Epoch, seq, sha3, &blob.ObjectMeta{
		Key:       snapshotKey,
		SHA256:    strings.Repeat("c", 64),
		SizeBytes: 12,
	})
	require.NoError(t, err)

	deadResp, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID:   start.LeaseID,
		ProcessID: start.WorkerProcessID,
		AppID:     start.WorkerAppID,
		Reason:    "force redispatch",
	})
	require.NoError(t, err)
	require.True(t, deadResp.Handled)
	require.Len(t, rig.workers.startCalls, 2)

	urls := rig.workers.startCalls[1].Req.PresignedGetURLs
	assert.Contains(t, urls, snapshotKey, "redispatch must pre-sign historical checkpoint snapshots")
	assert.Contains(t, urls, req.PlanBlobKey)
	assert.Contains(t, urls, "runs/upstream-run/artifacts/art_up.zip")
}

// TestNodeActor_DispatchPresignedGetURLsToleratePartialSigningFailure covers QC-007's
// partial-failure half: a failing key is omitted while the rest still dispatch.
func TestNodeActor_DispatchPresignedGetURLsToleratePartialSigningFailure(t *testing.T) {
	ctx := context.Background()
	runID := "run-presign-partial"
	nodeAddr := "worker.impl"
	importKey := "runs/upstream-run/artifacts/art_up.zip"
	store := &fakePresigner{getFailKeys: map[string]error{}}

	req := presignDispatchReq(runID, nodeAddr)
	store.getFailKeys[req.PlanBlobKey] = errors.New("presign backend unavailable")
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	resp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, resp.Status, "a presign failure must not fail dispatch")
	require.Len(t, rig.workers.startCalls, 1)

	urls := rig.workers.startCalls[0].Req.PresignedGetURLs
	require.Len(t, urls, 1)
	assert.Contains(t, urls, importKey)
	assert.NotContains(t, urls, req.PlanBlobKey)
}

// TestNodeActor_DispatchPresignedGetURLsDeduplicatesRepeatedKeys covers QC-007's
// deduplication half: one key is signed exactly once.
func TestNodeActor_DispatchPresignedGetURLsDeduplicatesRepeatedKeys(t *testing.T) {
	ctx := context.Background()
	runID := "run-presign-dedup"
	nodeAddr := "worker.impl"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)

	req := presignDispatchReq(runID, nodeAddr)
	req.Imports[0].Sources = append(req.Imports[0].Sources, artifact.ImportSource{Artifact: artifact.PublishedArtifact{
		ID:        "art_dup",
		Name:      "duplicate",
		BlobKey:   req.PlanBlobKey,
		SHA256:    strings.Repeat("d", 64),
		SizeBytes: 3,
	}})

	resp, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, resp.Status)

	urls := rig.workers.startCalls[0].Req.PresignedGetURLs
	require.Len(t, urls, 2, "duplicate keys must collapse into a single map entry")
	occurrences := 0
	for _, key := range store.getKeys {
		if key == req.PlanBlobKey {
			occurrences++
		}
	}
	assert.Equal(t, 1, occurrences, "a duplicated key must be presigned exactly once")
}

// --- Slice 060c: node conversation, timeline and wake-up recovery -------------------------

// startRunningNode drives a fresh rig to StatusRunning and returns its active epoch and lease.
func startRunningNode(t *testing.T, rig *testRig, runID, nodeAddr string) (uint64, string) {
	t.Helper()
	startResp, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	return startResp.Epoch, startResp.LeaseID
}

// failNode reports a failed outcome so the node enters StatusFailed.
func failNode(t *testing.T, rig *testRig, runID, nodeAddr string, epoch uint64) {
	t.Helper()
	resp, err := rig.actor.ReportNodeOutcome(context.Background(), &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
		Outcome: runner.NodeOutcome{
			Status:        runner.StatusFailed,
			FailureReason: "worker crashed",
		},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusFailed, resp.Status)
}

func TestNodeActor_TimelineSeqIsMonotonicAcrossCheckpointsAndConversation(t *testing.T) {
	ctx := context.Background()
	runID := "run-timeline-mono"
	nodeAddr := "worker.timeline"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "first human message"})
	require.NoError(t, err)

	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, epoch)
	_, err = rig.actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: epoch, RepoURL: "https://example.com/repo.git", Branch: ckptBranch, BaseSHA: sha1,
	})
	require.NoError(t, err)
	_, err = rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch: epoch, Branch: ckptBranch, InitialSHA: sha1,
		Diary: session.DiaryInput{Completed: []string{"step1"}},
	})
	require.NoError(t, err)

	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "second human message"})
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Checkpoints, 1)
	require.Len(t, state.Conversation, 2)

	assert.NotZero(t, state.Checkpoints[0].TimelineSeq, "a checkpoint must be stamped with a TimelineSeq")
	all := []uint64{state.Conversation[0].TimelineSeq, state.Checkpoints[0].TimelineSeq, state.Conversation[1].TimelineSeq}
	for i := 1; i < len(all); i++ {
		assert.Greater(t, all[i], all[i-1], "timeline positions must strictly increase in creation order")
	}
	assert.Equal(t, all[len(all)-1]+1, stateConversationNextSeq(t, rig, epoch))
}

// TestNodeActor_CheckpointTimelineSeqSurvivesStateRoundTrip pins the property recovery depends on:
// the checkpoint's TimelineSeq is a persisted field, so it must survive the node-state JSON round-trip
// (and a brand-new actor rehydrated from the same state) rather than degrade to zero on reload.
func TestNodeActor_CheckpointTimelineSeqSurvivesStateRoundTrip(t *testing.T) {
	ctx := context.Background()
	runID := "run-timeline-roundtrip"
	nodeAddr := "worker.timeline"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "message before the checkpoint"})
	require.NoError(t, err)
	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, epoch)
	_, err = rig.actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: epoch, RepoURL: "https://example.com/repo.git", Branch: ckptBranch, BaseSHA: sha1,
	})
	require.NoError(t, err)
	_, err = rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch: epoch, Branch: ckptBranch, InitialSHA: sha1,
		Diary: session.DiaryInput{Completed: []string{"step1"}},
	})
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Checkpoints, 1)
	stamped := state.Checkpoints[0]
	require.NotZero(t, stamped.TimelineSeq)

	raw, err := json.Marshal(stamped)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"timeline_seq":`+strconv.FormatUint(stamped.TimelineSeq, 10),
		"the timeline position must be a serialized field, otherwise recovery loses the interleaved order")

	var decoded checkpoint.CheckpointRecord
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, stamped.TimelineSeq, decoded.TimelineSeq)

	legacy, err := json.Marshal(checkpoint.CheckpointRecord{Seq: 1, Diary: stamped.Diary})
	require.NoError(t, err)
	assert.NotContains(t, string(legacy), "timeline_seq",
		"a pre-060c record has no timeline position and must not claim one")

	// A brand-new actor rehydrated from the same persisted state must still see the position: this is
	// exactly the standalone/Dapr restart path that rebuilds the replay.
	reloaded := node.NewNodeActor(node.Options{Hooks: sofahooks.New(), Domain: sofahooks.New()})
	reloaded.SetID(rig.actorID)
	reloaded.SetStateManager(rig.sm)
	reloadedState, err := reloaded.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, reloadedState.Checkpoints, 1)
	assert.Equal(t, stamped.TimelineSeq, reloadedState.Checkpoints[0].TimelineSeq,
		"a persisted checkpoint must keep its timeline position across a restart")
}

// stateConversationNextSeq reads NextTimelineSeq through the bootstrap RPC.
func stateConversationNextSeq(t *testing.T, rig *testRig, epoch uint64) uint64 {
	t.Helper()
	boot, err := rig.actor.BootstrapSessionContext(context.Background(), &node.BootstrapSessionContextReq{Epoch: epoch})
	require.NoError(t, err)
	require.True(t, boot.OK)
	return boot.NextTimelineSeq
}

func TestNodeActor_PostBoardMessagePersistsEntryAndIncrementsCounter(t *testing.T) {
	ctx := context.Background()
	runID := "run-board-post"
	nodeAddr := "worker.board"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "please switch to REST"})
	require.NoError(t, err)
	listed, err := rig.actor.ListConversation(ctx, &node.ListConversationReq{})
	require.NoError(t, err)
	require.Equal(t, 1, listed.PendingUnrepliedHumanCount, "a human message stays unreplied until the agent answers")

	resp, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{
		Epoch: epoch,
		Text:  "  switched to REST  ",
	})
	require.NoError(t, err)
	require.True(t, resp.OK)
	assert.NotZero(t, resp.Seq)
	assert.Equal(t, "switched to REST", resp.Reply)

	listed, err = rig.actor.ListConversation(ctx, &node.ListConversationReq{})
	require.NoError(t, err)
	conversation := listed.Entries
	require.Len(t, conversation, 2)
	assert.Equal(t, session.ConversationKindAgentReply, conversation[1].Kind,
		"a board post by the agent is an agent reply, not a human message")
	assert.Equal(t, "switched to REST", conversation[1].Text, "text must be trimmed")
	assert.Equal(t, epoch, conversation[1].Epoch)
	assert.Equal(t, resp.Seq, conversation[1].TimelineSeq)
	assert.Equal(t, 0, listed.PendingUnrepliedHumanCount, "an agent reply settles every pending human message")

	// A stale epoch, a blank message and a terminal node must all mutate nothing.
	stale, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epoch - 1, Text: "zombie"})
	require.NoError(t, err)
	assert.False(t, stale.OK)
	assert.True(t, stale.StaleEpoch)

	blank, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epoch, Text: "   "})
	require.NoError(t, err)
	assert.False(t, blank.OK)
	assert.Equal(t, "INVALID_INPUT", blank.ErrorCode)

	listed, err = rig.actor.ListConversation(ctx, &node.ListConversationReq{})
	require.NoError(t, err)
	assert.Len(t, listed.Entries, 2, "rejected posts must not persist an entry")
	assert.Equal(t, 0, listed.PendingUnrepliedHumanCount, "rejected posts must not touch the counter")

	// Terminal nodes reject board messages outright.
	_, err = rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	terminal, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epoch, Text: "too late"})
	require.NoError(t, err)
	assert.False(t, terminal.OK)
	assert.Equal(t, "INVALID_STATE", terminal.ErrorCode)
}

func TestNodeActor_ListConversationHonoursAfterSeqCursor(t *testing.T) {
	ctx := context.Background()
	runID := "run-board-cursor"
	nodeAddr := "worker.cursor"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	for _, text := range []string{"one", "two", "three"} {
		_, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epoch, Text: text})
		require.NoError(t, err)
	}

	all, err := rig.actor.ListConversation(ctx, &node.ListConversationReq{})
	require.NoError(t, err)
	require.Len(t, all.Entries, 3)
	for i := 1; i < len(all.Entries); i++ {
		assert.Less(t, all.Entries[i-1].TimelineSeq, all.Entries[i].TimelineSeq)
	}
	assert.Equal(t, "one", all.Entries[0].Text)
	assert.Equal(t, "three", all.Entries[2].Text)

	tail, err := rig.actor.ListConversation(ctx, &node.ListConversationReq{AfterSeq: all.Entries[0].TimelineSeq})
	require.NoError(t, err)
	require.Len(t, tail.Entries, 2)
	assert.Equal(t, "two", tail.Entries[0].Text)
	assert.Equal(t, "three", tail.Entries[1].Text)

	none, err := rig.actor.ListConversation(ctx, &node.ListConversationReq{AfterSeq: all.Entries[2].TimelineSeq})
	require.NoError(t, err)
	assert.Empty(t, none.Entries)
	assert.Equal(t, all.CurrentEpoch, none.CurrentEpoch)
}

func TestNodeActor_BootstrapSessionContextDrainsPendingInterjectionsOnce(t *testing.T) {
	ctx := context.Background()
	runID := "run-bootstrap"
	nodeAddr := "worker.bootstrap"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, epoch)
	_, err := rig.actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: epoch, RepoURL: "https://example.com/repo.git", Branch: ckptBranch, BaseSHA: sha1,
	})
	require.NoError(t, err)
	seq, err := rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch: epoch, Branch: ckptBranch, InitialSHA: sha1,
		Diary: session.DiaryInput{Completed: []string{"step1"}},
	})
	require.NoError(t, err)
	_, err = rig.actor.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{Epoch: epoch, Seq: seq.Seq, FinalSHA: sha3})
	require.NoError(t, err)
	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "human asks"})
	require.NoError(t, err)
	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "mid-flight note"})
	require.NoError(t, err)

	boot, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch})
	require.NoError(t, err)
	require.True(t, boot.OK)
	assert.False(t, boot.StaleEpoch)
	assert.Equal(t, epoch, boot.CurrentEpoch)
	require.Len(t, boot.Checkpoints, 1)
	require.Len(t, boot.Conversation, 2, "both human messages land on the timeline")
	assert.Equal(t, "mid-flight note", boot.Conversation[1].Text)
	require.Len(t, boot.PendingInterjections, 2, "neither message has been delivered yet")
	assert.Equal(t, "mid-flight note", boot.PendingInterjections[1].Message)
	assert.Equal(t, 2, boot.UnrepliedHumanCount, "both human messages are still unanswered")
	assert.Equal(t, uint64(1), boot.RestoredCheckpointSeq, "only completed checkpoints count as restored")
	assert.Greater(t, boot.NextTimelineSeq, boot.Conversation[0].TimelineSeq)

	// The drain is single-shot: a second bootstrap can never re-deliver the same message.
	again, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch})
	require.NoError(t, err)
	assert.Empty(t, again.PendingInterjections, "a drained interjection must never be delivered twice")
	assert.Len(t, again.Conversation, 2)

	stale, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch + 1})
	require.NoError(t, err)
	assert.True(t, stale.StaleEpoch)
	assert.Empty(t, stale.Checkpoints)
}

func TestNodeActor_EnqueueInterjectionFailedNodeWakesNewEpoch(t *testing.T) {
	ctx := context.Background()
	runID := "run-wake-failed"
	nodeAddr := "worker.wake"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)
	_, err := rig.actor.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{
		Epoch: epoch, Snapshot: []byte(`{"ledger":1}`),
	})
	require.NoError(t, err)
	failNode(t, rig, runID, nodeAddr, epoch)
	startCallsBefore := len(rig.workers.startCalls)

	wakeResp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "retry please"})
	require.NoError(t, err)
	assert.True(t, wakeResp.AutoResumed, "recovering a failed node is this request's wake outcome")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, epoch+1, state.CurrentEpoch, "waking a failed node must open a fresh epoch")
	// The actor parks the node in QUEUED_SLOT and the immediate dispatch may already claim the
	// slot, so both stable states prove the recovery happened through the queue.
	assert.Contains(t, []node.NodeStatus{node.StatusQueuedSlot, node.StatusRunning}, state.Status)
	assert.Empty(t, state.LastError)
	assert.Greater(t, len(rig.workers.startCalls), startCallsBefore, "the wake must dispatch a new worker")
	assert.Len(t, state.Conversation, 1)
	assert.Equal(t, session.ConversationKindHumanMessage, state.Conversation[0].Kind)
	assert.Equal(t, 1, state.PendingUnrepliedHumanCount)

	ledger, err := rig.actor.LoadQCLedgerSnapshot(ctx, &node.LoadQCLedgerSnapshotReq{})
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"ledger":1}`), ledger.Snapshot, "field recovery must retain the QC ledger snapshot")
}

func TestNodeActor_EnqueueInterjectionWaitingHumanAutoResumes(t *testing.T) {
	ctx := context.Background()
	runID := "run-wake-wh"
	nodeAddr := "worker.wake-wh"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &session.DecisionRequest{Question: "REST or gRPC?"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusWaitingHuman, outResp.Status)
	require.NotNil(t, outResp.DecisionCard)
	cardID := outResp.DecisionCard.CardID

	wakeResp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "use REST, no card needed"})
	require.NoError(t, err)
	assert.True(t, wakeResp.AutoResumed, "a WAITING_HUMAN chat reply resumes the node in this request")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, epoch+1, state.CurrentEpoch, "a chat reply must resume the node in a new epoch")
	assert.Contains(t, []node.NodeStatus{node.StatusQueuedSlot, node.StatusRunning}, state.Status)
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, cardID, state.DecisionCards[0].CardID)
	assert.Equal(t, node.DecisionStatusAnswered, state.DecisionCards[0].Status,
		"the chat reply settles the pending card directly")
	assert.Equal(t, "use REST, no card needed", state.DecisionCards[0].AnswerText,
		"the human text is recorded as the card answer")
	require.NotNil(t, state.DecisionCards[0].AnsweredAt)
	require.Len(t, state.Conversation, 2)
	assert.Equal(t, session.ConversationKindDecisionRequest, state.Conversation[0].Kind)
	assert.Equal(t, session.ConversationKindHumanMessage, state.Conversation[1].Kind)
	assert.Equal(t, epoch, state.Conversation[1].Epoch, "the human message belongs to the epoch it was written in")

	// The settled card can no longer be submitted.
	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{CardID: cardID, AnswerText: "REST"})
	require.ErrorIs(t, err, node.ErrInvalidDecision)
}

func TestNodeActor_EnqueueInterjectionRejectsTrapHumanAndTerminalNodes(t *testing.T) {
	ctx := context.Background()
	runID := "run-wake-reject"
	nodeAddr := "worker.wake-reject"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:      "trap-card-worker.ship-0",
		Prompt:      "Ship this revision?",
		TrapType:    "human",
		TrapName:    "review",
		CommitSHA:   sha2,
		TrapOptions: trapHumanOptions(),
	})
	require.NoError(t, err)

	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "just ship it"})
	require.ErrorIs(t, err, node.ErrInvalidDecision, "a trap must be resolved with SubmitDecision, never bypassed by chat")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, epoch, state.CurrentEpoch, "a rejected trap wake must not change the epoch")
	assert.Equal(t, node.StatusWaitingHuman, state.Status)
	assert.Empty(t, state.Conversation, "a rejected wake must not append a conversation entry")
	assert.Equal(t, 0, state.PendingUnrepliedHumanCount)

	// Answering the trap is still the only way forward.
	_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID: "trap-card-worker.ship-0", SelectedOption: "approve",
	})
	require.NoError(t, err)

	// A terminal node can never be woken by chat.
	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusSucceeded, outResp.Status)
	startCallsBefore := len(rig.workers.startCalls)

	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "one more thing"})
	require.ErrorIs(t, err, node.ErrInvalidState)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusSucceeded, state.Status)
	assert.Equal(t, len(rig.workers.startCalls), startCallsBefore)
	assert.Empty(t, state.PendingInterjections)
}

func TestNodeActor_EnqueueInterjectionRunPausedRecordsOnly(t *testing.T) {
	ctx := context.Background()
	runID := "run-wake-paused"
	nodeAddr := "worker.wake-paused"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)
	startCallsBefore := len(rig.workers.startCalls)

	resp, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "when you wake up", RunPaused: true})
	require.NoError(t, err)
	assert.False(t, resp.AutoResumed, "a paused run only records the message")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, epoch, state.CurrentEpoch, "a paused run must never bump the epoch")
	assert.NotEqual(t, node.StatusQueuedSlot, state.Status)
	assert.Len(t, state.Conversation, 1)
	assert.Equal(t, session.ConversationKindHumanMessage, state.Conversation[0].Kind)
	require.Len(t, state.PendingInterjections, 1, "a paused run records the message for later delivery")
	assert.Equal(t, len(rig.workers.startCalls), startCallsBefore)
}

// AutoResumed must report the per-request wake outcome: a message queued on a node that is already
// queueable changes nothing, so it is not a resume.
func TestNodeActor_EnqueueInterjectionAlreadyQueuedIsNotAWake(t *testing.T) {
	ctx := context.Background()
	runID := "run-wake-queued"
	nodeAddr := "worker.wake-queued"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)
	failNode(t, rig, runID, nodeAddr, epoch)

	// The recovery below parks the node in QUEUED_SLOT with a fresh epoch.
	first, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "first"})
	require.NoError(t, err)
	require.True(t, first.AutoResumed)
	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	epochAfterWake := state.CurrentEpoch

	second, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "second"})
	require.NoError(t, err)
	assert.False(t, second.AutoResumed, "a node that is already queueable is not woken again")
	assert.NotEqual(t, node.StatusFailed, second.Status)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, epochAfterWake, state.CurrentEpoch, "an extra message must not open another epoch")
}

func TestNodeActor_ResetForRerunConversationModes(t *testing.T) {
	ctx := context.Background()
	runID := "run-reset-conv"
	nodeAddr := "worker.reset"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)
	_, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epoch, Text: "old conversation"})
	require.NoError(t, err)

	resetResp, err := rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{
		Reason:            "operator restarted with a clean slate",
		ClearConversation: true,
	})
	require.NoError(t, err)
	assert.Greater(t, resetResp.Epoch, epoch)

	visible, err := rig.actor.ListConversation(ctx, &node.ListConversationReq{})
	require.NoError(t, err)
	assert.Equal(t, 1, visible.PendingUnrepliedHumanCount, "only the rerun reason stays unreplied")
	require.Len(t, visible.Entries, 2)
	assert.True(t, visible.Entries[0].Archived, "the old entry must be archived, never rewritten")
	assert.Equal(t, session.ConversationKindHumanMessage, visible.Entries[1].Kind)
	assert.Equal(t, "operator restarted with a clean slate", visible.Entries[1].Text,
		"the operator reason must be preserved as a fresh human message")
	assert.False(t, visible.Entries[1].Archived)

	// Without ClearConversation the history survives behind a rerun divider.
	epoch2 := resetResp.Epoch
	_, err = rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{Reason: "keep the context but note this"})
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Greater(t, state.CurrentEpoch, epoch2)
	assert.Equal(t, 2, state.PendingUnrepliedHumanCount)
	require.GreaterOrEqual(t, len(state.Conversation), 3)
	divider := state.Conversation[len(state.Conversation)-2]
	assert.Equal(t, session.ConversationKindRerunDivider, divider.Kind,
		"a retained conversation is delimited by a rerun divider")
	assert.False(t, divider.Archived)
	last := state.Conversation[len(state.Conversation)-1]
	assert.Equal(t, session.ConversationKindHumanMessage, last.Kind)
	assert.Equal(t, "keep the context but note this", last.Text)
	assert.False(t, last.Archived)
	retained := state.Conversation[len(state.Conversation)-3]
	assert.False(t, retained.Archived, "the retained history must stay visible after a plain rerun")
}

// A rejected board operation must be a strict no-op: the FIFO, the conversation, the counter and the
// epoch all stay byte-identical. A pause flag must never be able to re-open a terminal node, and an
// agent reply must never slip past a pending trap gate.
func TestNodeActor_RejectedBoardOperationsNeverMutate(t *testing.T) {
	ctx := context.Background()
	runID := "run-reject-noop"
	nodeAddr := "worker.reject"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "queued before the trap"})
	require.NoError(t, err)

	_, err = rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:      "trap-card-worker.reject-0",
		Prompt:      "Ship this revision?",
		TrapType:    "human",
		TrapName:    "review",
		CommitSHA:   sha2,
		TrapOptions: trapHumanOptions(),
	})
	require.NoError(t, err)

	before, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	epochBefore := before.CurrentEpoch
	conversationBefore := append([]session.ConversationEntry(nil), before.Conversation...)
	countBefore := before.PendingUnrepliedHumanCount
	pendingBefore := before.PendingInterjections

	// The agent must not be able to answer round the trap gate with a board reply.
	reply, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epochBefore, Text: "ignoring the trap"})
	require.NoError(t, err)
	assert.False(t, reply.OK)
	assert.Equal(t, "INVALID_STATE", reply.ErrorCode, "a pending trap card rejects agent replies")

	after, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, epochBefore, after.CurrentEpoch)
	assert.Equal(t, conversationBefore, after.Conversation, "a rejected reply must not touch the board")
	assert.Equal(t, countBefore, after.PendingUnrepliedHumanCount)
	assert.Equal(t, pendingBefore, after.PendingInterjections, "a rejected reply must not consume the FIFO")

	// A paused terminal node is still terminal: RunPaused may not bypass the completed-node guard.
	_, err = rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	terminal, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, node.StatusSucceeded, terminal.Status)
	startCallsBefore := len(rig.workers.startCalls)

	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "one more thing", RunPaused: true})
	require.ErrorIs(t, err, node.ErrInvalidState, "a paused terminal node must still reject the message")

	paused, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, terminal.CurrentEpoch, paused.CurrentEpoch)
	assert.Equal(t, terminal.Conversation, paused.Conversation, "the terminal rejection must not append an entry")
	assert.Equal(t, terminal.PendingUnrepliedHumanCount, paused.PendingUnrepliedHumanCount)
	assert.Equal(t, terminal.PendingInterjections, paused.PendingInterjections)
	assert.Equal(t, len(rig.workers.startCalls), startCallsBefore)
}

// BootstrapSessionContext is the only RPC that reads and mutates at once, so the epoch fence is
// mandatory on every path: an unspecified (zero) epoch must never drain a live queue.
func TestNodeActor_BootstrapSessionContextRequiresExactEpochFence(t *testing.T) {
	ctx := context.Background()
	runID := "run-bootstrap-fence"
	nodeAddr := "worker.bootstrap-fence"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "keep me"})
	require.NoError(t, err)

	zero, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{})
	require.NoError(t, err)
	assert.True(t, zero.StaleEpoch, "an unspecified epoch must never be treated as the current one")
	assert.Empty(t, zero.Conversation, "a fenced bootstrap returns no snapshot at all")
	assert.Empty(t, zero.PendingInterjections)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.PendingInterjections, 1, "a fenced bootstrap must not drain the queue")
	assert.Equal(t, "keep me", state.PendingInterjections[0].Message)

	stale, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch + 7})
	require.NoError(t, err)
	assert.True(t, stale.StaleEpoch)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.PendingInterjections, 1, "a stale bootstrap must not drain the queue")

	// Concurrent bootstraps of the same epoch still deliver the message exactly once.
	var wg sync.WaitGroup
	var mu sync.Mutex
	delivered := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, bootErr := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch})
			if bootErr != nil || resp == nil || len(resp.PendingInterjections) == 0 {
				return
			}
			mu.Lock()
			delivered++
			mu.Unlock()
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, delivered, "exactly one concurrent bootstrap may win the drain")
}

// QC-003: a node that was never started sits at epoch 0, so an unspecified epoch (0) must still be
// rejected before the drain. Otherwise `0 == 0` would let an ownerless caller empty the queue.
func TestNodeActor_BootstrapSessionContextRejectsZeroEpochOnUnstartedNode(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, "run-bootstrap-zero", "worker.bootstrap-zero")

	pre, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.NotZero(t, pre.CurrentEpoch, "an unstarted node is normalised to a real epoch, never 0")

	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "keep me"})
	require.NoError(t, err)

	zero, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{})
	require.NoError(t, err)
	assert.True(t, zero.StaleEpoch, "epoch 0 is never a valid owner")
	assert.Empty(t, zero.PendingInterjections, "a fenced bootstrap returns no snapshot at all")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.PendingInterjections, 1, "a zero-epoch bootstrap must not drain the queue")
}

// QC-002/QC-009: a queued interjection and its timeline mirror must share one stable identity, so a
// later drain can be matched against the authoritative entry instead of guessing by text.
func TestNodeActor_BoardMessageMirrorCarriesTheInterjectionIdentity(t *testing.T) {
	ctx := context.Background()
	runID := "run-mirror-identity"
	nodeAddr := "worker.mirror"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	enq, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "please use REST"})
	require.NoError(t, err)
	require.NotEmpty(t, enq.ID)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.PendingInterjections, 1)
	require.Equal(t, enq.ID, state.PendingInterjections[0].ID)

	var mirror *session.ConversationEntry
	for i := range state.Conversation {
		if state.Conversation[i].Text == "please use REST" {
			mirror = &state.Conversation[i]
		}
	}
	require.NotNil(t, mirror, "a queued message is always mirrored on the timeline")
	assert.Contains(t, mirror.ID, "#int="+enq.ID,
		"the mirror must carry the interjection identity, not merely its text")
	assert.Equal(t, epoch, mirror.Epoch)
}

// QC-009: answering a DecisionCard both records the authoritative decision_response and queues a
// compatibility interjection; both must carry the card identity so the runner renders the answer once.
func TestNodeActor_DecisionAnswerIsQueuedWithItsTimelineIdentity(t *testing.T) {
	ctx := context.Background()
	runID := "run-decision-identity"
	nodeAddr := "worker.decision"
	rig := newTestRig(t, runID, nodeAddr)
	_, _ = startRunningNode(t, rig, runID, nodeAddr)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	paused, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: state.CurrentEpoch,
		LeaseID: state.LeaseID, ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &session.DecisionRequest{Question: "REST or gRPC?"},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, paused.DecisionCard)
	cardID := paused.DecisionCard.CardID

	sub, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{CardID: cardID, AnswerText: "REST"})
	require.NoError(t, err)
	require.True(t, sub.Accepted)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.PendingInterjections, 1, "the answered card queues one compatibility interjection")
	queued := state.PendingInterjections[0]
	assert.Equal(t, "decision:"+cardID, queued.ID,
		"the queued compatibility item must be keyed on the card, not on a random uuid")

	var answer *session.ConversationEntry
	for i := range state.Conversation {
		if state.Conversation[i].Kind == session.ConversationKindDecisionResponse {
			answer = &state.Conversation[i]
		}
	}
	require.NotNil(t, answer, "SubmitDecision records the authoritative decision_response entry")
	assert.Equal(t, "REST", answer.Text)
	assert.Contains(t, answer.ID, "#int=decision:"+cardID,
		"the decision_response must carry the same identity as the queued interjection")
}

// QC-015: a rework directive is queued on the FIFO and mirrored on the timeline, exactly like a
// board message. The mirror must carry the queue identity of the record it stands for, otherwise the
// bootstrap cannot associate the two and renders the same instruction twice in the next epoch.
func TestNodeActor_ReworkInstructionMirrorCarriesTheInterjectionIdentity(t *testing.T) {
	ctx := context.Background()
	runID := "run-rework-identity"
	nodeAddr := "worker.rework"
	rig := newTestRig(t, runID, nodeAddr)
	_, _ = startRunningNode(t, rig, runID, nodeAddr)

	const instruction = "[Rework Required] the flaky test is fixed, retry the node"
	adv, err := rig.actor.AdvanceForRework(ctx, &node.AdvanceForReworkReq{Reason: "the flaky test is fixed, retry the node"})
	require.NoError(t, err)
	require.Equal(t, node.StatusPending, adv.Status)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.PendingInterjections, 1, "the rework directive is queued for the live session")
	queued := state.PendingInterjections[0]
	require.NotEmpty(t, queued.ID)
	assert.Equal(t, instruction, queued.Message)

	var mirrors []session.ConversationEntry
	for i := range state.Conversation {
		if state.Conversation[i].Text == instruction {
			mirrors = append(mirrors, state.Conversation[i])
		}
	}
	require.Len(t, mirrors, 1, "the rework directive is mirrored on the timeline exactly once")
	assert.Contains(t, mirrors[0].ID, "#int="+queued.ID,
		"the mirror must carry the queue identity of the record it stands for, not merely its text")
	assert.Equal(t, 0, state.PendingUnrepliedHumanCount,
		"a host-originated rework directive must never arm the human reply gate")
}

// TestNodeActor_CrossCrashTimelineReplayDeliversEveryMessageOnce drives the binding 060c crash
// scenario end to end on the real actor: epoch 1 answers a human, checkpoints, and pauses on a
// decision; epoch 2 drains a fresh-but-unanswered human message and then dies; epoch 3 must replay
// the whole interleaved timeline in TimelineSeq order, keep the message unreplied, and never deliver
// it a second time through DrainInterjections.
func TestNodeActor_CrossCrashTimelineReplayDeliversEveryMessageOnce(t *testing.T) {
	ctx := context.Background()
	runID := "run-cross-crash"
	nodeAddr := "worker.cross-crash"
	rig := newTestRig(t, runID, nodeAddr)
	epoch1, _ := startRunningNode(t, rig, runID, nodeAddr)

	// Epoch 1: human message -> agent reply -> checkpoint #1 -> waiting on a decision.
	_, err := rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "please use REST"})
	require.NoError(t, err)
	posted, err := rig.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{Epoch: epoch1, Text: "switched to REST"})
	require.NoError(t, err)
	require.True(t, posted.OK)

	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, epoch1)
	_, err = rig.actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: epoch1, RepoURL: "https://example.com/repo.git", Branch: ckptBranch, BaseSHA: sha1,
	})
	require.NoError(t, err)
	ckptSeq, err := rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch: epoch1, Branch: ckptBranch, InitialSHA: sha1,
		Diary: session.DiaryInput{Completed: []string{"switched to REST"}},
	})
	require.NoError(t, err)
	_, err = rig.actor.AppendFinalSHA(ctx, &node.AppendFinalSHAReq{Epoch: epoch1, Seq: ckptSeq.Seq, FinalSHA: sha2})
	require.NoError(t, err)
	_, err = rig.actor.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{Epoch: epoch1, Seq: ckptSeq.Seq, FinalSHA: sha2})
	require.NoError(t, err)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, epoch1, state.CurrentEpoch)
	assert.Equal(t, 0, state.PendingUnrepliedHumanCount, "the agent reply settled the first message")

	paused, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch1, LeaseID: state.LeaseID, ProcessID: state.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &session.DecisionRequest{Question: "REST or gRPC?"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusWaitingHuman, paused.Status)
	require.NotNil(t, paused.DecisionCard)

	// The human answers the card, which resumes the node in epoch 2.
	sub, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:     paused.DecisionCard.CardID,
		AnswerText: "REST",
	})
	require.NoError(t, err)
	require.True(t, sub.Accepted)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, epoch1+1, state.CurrentEpoch, "answering the card must open a new epoch")

	// Epoch 2: a further human message is drained by the bootstrap but never answered, then the
	// worker dies before it can reply.
	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "also return UTC timestamps"})
	require.NoError(t, err)
	boot2, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: state.CurrentEpoch})
	require.NoError(t, err)
	require.True(t, boot2.OK)
	var epoch2Deliveries int
	for _, interjection := range boot2.PendingInterjections {
		if strings.Contains(interjection.Message, "also return UTC timestamps") {
			epoch2Deliveries++
		}
	}
	require.Equal(t, 1, epoch2Deliveries, "the epoch-2 message must be drained exactly once")
	require.Equal(t, 1, boot2.UnrepliedHumanCount)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, epoch1+1, state.CurrentEpoch)
	dead, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID:   state.LeaseID,
		ProcessID: state.WorkerProcessID,
		AppID:     state.WorkerAppID,
		Reason:    "worker crashed after draining the message",
	})
	require.NoError(t, err)
	require.True(t, dead.Handled)
	require.Equal(t, epoch1+2, dead.Epoch, "the crash must open epoch 3")

	// Epoch 3: the whole timeline replays in TimelineSeq order and the drained message is delivered
	// by the timeline alone, so the live queue must stay empty.
	boot3, err := rig.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch1 + 2})
	require.NoError(t, err)
	require.True(t, boot3.OK)
	assert.Empty(t, boot3.PendingInterjections, "a replayed message must never be queued a second time")
	assert.Equal(t, 1, boot3.UnrepliedHumanCount, "the epoch-2 message is still unreplied")

	type timelineItem struct {
		seq  uint64
		kind session.ConversationKind
		text string
	}
	items := make([]timelineItem, 0, len(boot3.Conversation)+len(boot3.Checkpoints))
	for _, entry := range boot3.Conversation {
		items = append(items, timelineItem{seq: entry.TimelineSeq, kind: entry.Kind, text: entry.Text})
	}
	for _, ckpt := range boot3.Checkpoints {
		items = append(items, timelineItem{seq: ckpt.TimelineSeq})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].seq < items[j].seq })
	require.NotEmpty(t, items)
	for i := 1; i < len(items); i++ {
		assert.Greater(t, items[i].seq, items[i-1].seq, "the replayed timeline must be strictly monotonic")
	}

	kinds := make([]session.ConversationKind, 0, len(boot3.Conversation))
	texts := make([]string, 0, len(boot3.Conversation))
	for _, entry := range boot3.Conversation {
		kinds = append(kinds, entry.Kind)
		texts = append(texts, entry.Text)
	}
	assert.Contains(t, texts, "please use REST")
	assert.Contains(t, texts, "switched to REST")
	assert.Contains(t, texts, "also return UTC timestamps")
	assert.Contains(t, kinds, session.ConversationKindHumanMessage)
	assert.Contains(t, kinds, session.ConversationKindAgentReply)
	assert.Contains(t, kinds, session.ConversationKindDecisionRequest)
	require.Len(t, boot3.Checkpoints, 1, "the completed checkpoint must replay")
	assert.NotZero(t, boot3.Checkpoints[0].TimelineSeq)
	assert.NotEmpty(t, boot3.Checkpoints[0].FinalSHA)

	// The replay is only correct if the prompt built from it shows each human input exactly once:
	// the answered card must not appear a second time as its synthetic compatibility message, and
	// the drained-but-unreplied message must not be lost.
	promptCheckpoints := make([]session.TimelineCheckpoint, 0, len(boot3.Checkpoints))
	for _, ckpt := range boot3.Checkpoints {
		promptCheckpoints = append(promptCheckpoints, session.TimelineCheckpoint{
			Seq:         ckpt.Seq,
			TimelineSeq: ckpt.TimelineSeq,
			Epoch:       ckpt.Epoch,
			FinalSHA:    ckpt.FinalSHA,
			Diary:       ckpt.Diary,
		})
	}
	prompt := session.FormatInterleavedTimeline(promptCheckpoints, boot3.Conversation, 0)
	assert.Equal(t, 1, strings.Count(prompt, "Answer: REST"), "the submitted card answer must render exactly once")
	assert.NotContains(t, prompt, "Human response (", "the card answer must never be replayed as a synthetic human message")
	assert.Equal(t, 1, strings.Count(prompt, "also return UTC timestamps"), "the unreplied message must replay exactly once")
	assert.Equal(t, 1, strings.Count(prompt, "please use REST"), "the settled message must replay exactly once")

	remote, err := node.NewRemoteNodeControlPlane(rig.stub, epoch1+2)
	require.NoError(t, err)
	drained, err := remote.DrainInterjections(ctx)
	require.NoError(t, err)
	assert.Empty(t, drained, "the crash must not leave a duplicate delivery behind")
}

func TestNodeActor_SeedReusedNodeIdempotent(t *testing.T) {
	ctx := context.Background()
	runID := "run-2"
	nodeAddr := "worker.plan"
	rig := newTestRig(t, runID, nodeAddr)

	result := `{"slices":3}`
	req := &node.SeedReusedNodeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		BasedSource: "main",
		BaseSHA:     sha1,
		CommitSHA:   sha2,
		Result:      &result,
		Artifacts: []artifact.PublishedArtifact{{
			ID:      "art-1",
			Name:    "plan",
			RelPath: "plan.json",
			SHA256:  "deadbeef",
		}},
		ReusedFrom: node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 3},
	}

	before := rig.sm.SaveCount()
	resp, err := rig.actor.SeedReusedNode(ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Seeded)
	assert.False(t, resp.AlreadySeeded)
	assert.Equal(t, uint64(1), resp.Epoch)
	assert.Equal(t, node.StatusSucceeded, resp.Status)
	afterFirst := rig.sm.SaveCount()
	assert.Equal(t, before+1, afterFirst, "a successful seed persists exactly once")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusSucceeded, state.Status)
	assert.Equal(t, uint64(1), state.CurrentEpoch)
	require.NotNil(t, state.Outcome)
	assert.Equal(t, runner.StatusSucceeded, state.Outcome.Status)
	assert.Equal(t, git.WorkBranchName(runID, nodeAddr), state.Outcome.WorkBranch)
	assert.Equal(t, sha2, state.Outcome.CommitSHA)
	assert.JSONEq(t, result, string(state.Outcome.ResultJSON))
	require.Len(t, state.Outcome.Artifacts, 1)
	assert.Equal(t, "art-1", state.Outcome.Artifacts[0].ID)
	require.NotNil(t, state.ReusedFrom)
	assert.Equal(t, node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 3}, *state.ReusedFrom)

	repeated, err := rig.actor.SeedReusedNode(ctx, req)
	require.NoError(t, err)
	assert.False(t, repeated.Seeded)
	assert.True(t, repeated.AlreadySeeded)
	assert.Equal(t, uint64(1), repeated.Epoch)
	assert.Equal(t, node.StatusSucceeded, repeated.Status)
	assert.Equal(t, afterFirst, rig.sm.SaveCount(), "a repeated seed must not write state again")
}

func TestNodeActor_SeedReusedNodeRejectsExecutedNode(t *testing.T) {
	ctx := context.Background()
	runID := "run-3"
	nodeAddr := "worker.impl"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	resp, err := rig.actor.SeedReusedNode(ctx, &node.SeedReusedNodeReq{
		RunID:      runID,
		NodeAddr:   nodeAddr,
		CommitSHA:  sha2,
		ReusedFrom: node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
	})
	require.NoError(t, err)
	assert.False(t, resp.Seeded)
	assert.Equal(t, node.StatusRunning, resp.Status)

	otherRig := newTestRig(t, runID, nodeAddr)
	_, err = otherRig.actor.SeedReusedNode(ctx, &node.SeedReusedNodeReq{
		RunID:      "run-other",
		NodeAddr:   nodeAddr,
		CommitSHA:  sha2,
		ReusedFrom: node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
	})
	require.Error(t, err, "seeding another run's node identity must fail")
}

func TestNodeActor_SeedReusedNodeResetForRerun(t *testing.T) {
	ctx := context.Background()
	runID := "run-2"
	nodeAddr := "worker.plan"
	rig := newTestRig(t, runID, nodeAddr)

	_, err := rig.actor.SeedReusedNode(ctx, &node.SeedReusedNodeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		BasedSource: "main",
		BaseSHA:     sha1,
		CommitSHA:   sha2,
		ReusedFrom:  node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 3},
	})
	require.NoError(t, err)

	reset, err := rig.actor.ResetForRerun(ctx, &node.ResetForRerunReq{BaseSHA: sha3, BasedSource: "main"})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), reset.Epoch)
	assert.Equal(t, node.StatusPending, reset.Status)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), state.CurrentEpoch)
	assert.Equal(t, node.StatusPending, state.Status)
	assert.Nil(t, state.Outcome)
	assert.Nil(t, state.ReusedFrom, "a rerun must clear the reuse provenance")

	// A delayed retry of the original seed must not resurrect the reused snapshot and turn the
	// pending rerun into a SUCCEEDED node before its worker ever dispatches.
	late, err := rig.actor.SeedReusedNode(ctx, &node.SeedReusedNodeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		BasedSource: "main",
		BaseSHA:     sha1,
		CommitSHA:   sha2,
		ReusedFrom:  node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 3},
	})
	require.NoError(t, err)
	assert.False(t, late.Seeded, "seeding must be fenced to the initialization epoch")
	assert.False(t, late.AlreadySeeded)
	assert.Equal(t, uint64(2), late.Epoch)

	state, err = rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), state.CurrentEpoch, "a fenced seed must not advance the epoch")
	assert.Equal(t, node.StatusPending, state.Status, "a fenced seed must leave the rerun pending")
	assert.Nil(t, state.Outcome, "a fenced seed must not install the reused outcome")
	assert.Nil(t, state.ReusedFrom)
}

// TestNodeActor_ClaimRequestsHostCapabilityForHostSandbox pins the claim wire contract: a node
// whose selected sandbox runs on the host must ask the registry for a host-capable worker AND
// drop the container platform arch restriction, because the serving worker's own GOOS/GOARCH is
// what matters. Container sandboxes keep both behaviors unchanged.
func TestNodeActor_ClaimRequestsHostCapabilityForHostSandbox(t *testing.T) {
	cases := []struct {
		name             string
		runtime          string
		requiredArch     string
		wantHost         bool
		wantRequiredArch string
	}{
		{
			name:             "host sandbox claims host capability and drops the container arch",
			runtime:          sandboxspec.HostRuntime,
			requiredArch:     "linux/arm64",
			wantHost:         true,
			wantRequiredArch: "",
		},
		{
			name:             "container sandbox keeps the container arch",
			runtime:          "podman",
			requiredArch:     "linux/arm64",
			wantHost:         false,
			wantRequiredArch: "linux/arm64",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			runID := "run-host-claim"
			nodeAddr := "worker.impl"
			rig := newTestRig(t, runID, nodeAddr)

			req := baseStartReq(runID, nodeAddr)
			req.RequiredArch = tc.requiredArch
			req.Sandboxes = map[string]sandboxspec.SandboxConfig{
				"sandbox.pool": {Runtime: tc.runtime},
			}
			req.Worker = workerPlan(t, workerspec.Config{
				Sandbox: cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("sandbox.pool"),
					"kind":    cty.StringVal("sandbox"),
					"name":    cty.StringVal("pool"),
				}),
			})

			resp, err := rig.actor.StartOrResume(ctx, req)
			require.NoError(t, err)
			require.True(t, resp.Accepted)
			require.Len(t, rig.slots.claimCalls, 1)

			claim := rig.slots.claimCalls[0]
			assert.Equal(t, tc.wantHost, claim.RequireHostSandbox)
			assert.Equal(t, tc.wantRequiredArch, claim.RequiredArch)
		})
	}
}

// capturingBlobStore records every Put so the decision-widget offload can be asserted end to end.
type capturingBlobStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	digests map[string]string
	puts    []string
	failPut error
}

func newCapturingBlobStore() *capturingBlobStore {
	return &capturingBlobStore{objects: map[string][]byte{}, digests: map[string]string{}}
}

func (s *capturingBlobStore) Put(_ context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPut != nil {
		return blob.ObjectMeta{}, s.failPut
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && expectedSHA256 != digest {
		return blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	s.objects[key] = raw
	s.digests[key] = digest
	s.puts = append(s.puts, key)
	return blob.ObjectMeta{Key: key, SHA256: digest, SizeBytes: int64(len(raw))}, nil
}

func (s *capturingBlobStore) Get(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.objects[key]
	if !ok {
		return nil, blob.ObjectMeta{}, blob.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(string(raw))), blob.ObjectMeta{
		Key: key, SHA256: s.digests[key], SizeBytes: int64(len(raw)),
	}, nil
}

func (s *capturingBlobStore) Stat(_ context.Context, key string) (blob.ObjectMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.objects[key]
	if !ok {
		return blob.ObjectMeta{}, blob.ErrNotFound
	}
	return blob.ObjectMeta{Key: key, SHA256: s.digests[key], SizeBytes: int64(len(raw))}, nil
}

func (s *capturingBlobStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *capturingBlobStore) DeletePrefix(_ context.Context, prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			delete(s.objects, key)
		}
	}
	return nil
}

func (s *capturingBlobStore) putKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.puts...)
}

const bigWidgetHTML = "<html><body><h1>layout a</h1><p>presigned, zero-credential, no static key</p></body></html>"

func TestReportNodeOutcomeOffloadsWidgetToBlobStore(t *testing.T) {
	ctx := context.Background()

	t.Run("widget is uploaded and cleared from persisted state", func(t *testing.T) {
		runID := "run-widget-offload"
		nodeAddr := "worker.widget"
		store := newCapturingBlobStore()
		rig := newTestRigWithStore(t, runID, nodeAddr, store)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

		outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			Outcome: runner.NodeOutcome{
				Status: runner.StatusWaitingHuman,
				DecisionRequest: &session.DecisionRequest{
					Question:   "Which layout wins?",
					Context:    "Two candidate layout mockups are attached as widget HTML documents.",
					Category:   session.DecisionCategoryProductUX,
					WidgetHTML: bigWidgetHTML,
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, outResp.DecisionCard)
		card := outResp.DecisionCard

		sum := sha256.Sum256([]byte(bigWidgetHTML))
		wantSHA := hex.EncodeToString(sum[:])
		wantKey := "runs/" + runID + "/decisions/" + card.CardID + "/widget.html"

		assert.True(t, card.HasWidget)
		assert.Equal(t, wantKey, card.WidgetBlobKey)
		assert.Equal(t, wantSHA, card.WidgetSHA256)
		assert.Empty(t, card.WidgetHTML, "the persisted card must never carry the widget bytes")
		assert.Equal(t, []string{wantKey}, store.putKeys())

		rc, meta, err := store.Get(ctx, wantKey, wantSHA)
		require.NoError(t, err)
		raw, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		assert.Equal(t, bigWidgetHTML, string(raw))
		assert.Equal(t, wantSHA, meta.SHA256)

		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		require.Len(t, state.DecisionCards, 1)
		persisted := state.DecisionCards[0]
		assert.True(t, persisted.HasWidget)
		assert.Equal(t, wantKey, persisted.WidgetBlobKey)
		assert.Equal(t, wantSHA, persisted.WidgetSHA256)
		assert.Empty(t, persisted.WidgetHTML)

		// A fresh actor loading the same state manager must see identical fields (JSON round-trip).
		reloaded, err := rig.newDaprModeActor().GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		require.Len(t, reloaded.DecisionCards, 1)
		assert.Equal(t, wantKey, reloaded.DecisionCards[0].WidgetBlobKey)
		assert.Equal(t, wantSHA, reloaded.DecisionCards[0].WidgetSHA256)
		assert.True(t, reloaded.DecisionCards[0].HasWidget)
		assert.Empty(t, reloaded.DecisionCards[0].WidgetHTML)
	})

	t.Run("nil blob store keeps the inline widget as the documented fallback", func(t *testing.T) {
		runID := "run-widget-inline"
		nodeAddr := "worker.widget-inline"
		rig := newTestRig(t, runID, nodeAddr)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

		outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			Outcome: runner.NodeOutcome{
				Status: runner.StatusWaitingHuman,
				DecisionRequest: &session.DecisionRequest{
					Question:   "Which layout wins?",
					Context:    "Two candidate layout mockups are attached as widget HTML documents.",
					WidgetHTML: bigWidgetHTML,
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, outResp.DecisionCard)
		assert.Equal(t, bigWidgetHTML, outResp.DecisionCard.WidgetHTML)
		assert.Empty(t, outResp.DecisionCard.WidgetBlobKey)
		assert.Empty(t, outResp.DecisionCard.WidgetSHA256)
	})

	t.Run("a failed upload never loses the decision", func(t *testing.T) {
		runID := "run-widget-fail"
		nodeAddr := "worker.widget-fail"
		store := newCapturingBlobStore()
		store.failPut = errors.New("bucket unavailable")
		rig := newTestRigWithStore(t, runID, nodeAddr, store)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

		outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			Outcome: runner.NodeOutcome{
				Status: runner.StatusWaitingHuman,
				DecisionRequest: &session.DecisionRequest{
					Question:   "Which layout wins?",
					Context:    "Two candidate layout mockups are attached as widget HTML documents.",
					WidgetHTML: bigWidgetHTML,
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, outResp.DecisionCard, "a blob failure must not drop the decision card")
		assert.Equal(t, node.StatusWaitingHuman, outResp.Status)
		assert.Equal(t, bigWidgetHTML, outResp.DecisionCard.WidgetHTML)
		assert.False(t, outResp.DecisionCard.HasWidget)
		assert.Empty(t, outResp.DecisionCard.WidgetBlobKey)

		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		assert.Contains(t, state.LastError, "widget upload failed")
	})
}

const (
	promptMarker      = "PROMPT_MARKER_SECRET_9f13"
	systemMarker      = "SYSTEM_MARKER_SECRET_5a02"
	qcMarker          = "QC_MARKER_SECRET_77bd"
	sensitiveMarker   = "SENSITIVE_VAR_SECRET_3c41"
	recentHumanMarker = "please keep the zero-credential isolation"
)

func TestDecisionContextSnapshotExcludesPromptSecrets(t *testing.T) {
	ctx := context.Background()
	runID := "run-snapshot"
	nodeAddr := "worker.snapshot"
	rig := newTestRig(t, runID, nodeAddr)

	startReq := baseStartReq(runID, nodeAddr)
	startReq.SystemPrompt = "system says " + systemMarker
	startReq.Prompt = "prompt says " + promptMarker
	startReq.QCPrompt = "qc says " + qcMarker
	startReq.SensitiveVarValues = []string{sensitiveMarker}
	startResp, err := rig.actor.StartOrResume(ctx, startReq)
	require.NoError(t, err)
	epoch := startResp.Epoch

	workBranch := git.WorkBranchName(runID, nodeAddr)
	cp, err := node.NewRemoteNodeControlPlane(rig.stub, epoch)
	require.NoError(t, err)
	require.NoError(t, cp.RegisterWorkBranch(ctx, epoch, "https://example.com/repo.git", workBranch, sha1))

	longCompleted := []string{
		strings.Repeat("a", 260),
		"second completed item",
		"third completed item",
		"fourth completed item",
		strings.Repeat("b", 260),
	}
	seq, err := rig.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch:      epoch,
		Branch:     git.CheckpointBranchName(runID, nodeAddr, epoch),
		InitialSHA: sha1,
		Diary: session.DiaryInput{
			Completed:    longCompleted,
			TestEvidence: []string{strings.Repeat("t", 260), "second evidence", strings.Repeat("u", 260)},
			NextSteps:    []string{"ask the operator"},
		},
	})
	require.NoError(t, err)
	_, err = rig.actor.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{Epoch: epoch, Seq: seq.Seq, FinalSHA: sha3})
	require.NoError(t, err)

	_, err = rig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{
		Message: recentHumanMarker + " — " + strings.Repeat("z", 260),
	})
	require.NoError(t, err)

	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{
			Status: runner.StatusWaitingHuman,
			DecisionRequest: &session.DecisionRequest{
				Question: "Which storage backend ships?",
				Context:  "The migration needs one backend choice before the artifact upload path lands.",
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, outResp.DecisionCard)
	card := outResp.DecisionCard
	require.NotNil(t, card.Snapshot, "every decision card carries an objective context snapshot")

	snapshot := card.Snapshot
	assert.Equal(t, "worker", snapshot.NodeKind)
	assert.Equal(t, workBranch, snapshot.WorkBranch)
	assert.Equal(t, sha3, snapshot.CommitSHA, "the newest complete checkpoint FinalSHA wins")
	assert.Equal(t, seq.Seq, snapshot.LastCheckpointSeq)
	require.LessOrEqual(t, len(snapshot.Completed), 3)
	assert.LessOrEqual(t, len(snapshot.TestEvidence), 2)
	assert.Equal(t, []string{"third completed item", "fourth completed item", strings.Repeat("b", 200)},
		snapshot.Completed, "only the newest three diary entries survive, byte-truncated")
	for _, item := range append(slices.Clone(snapshot.Completed), snapshot.TestEvidence...) {
		assert.LessOrEqual(t, len(item), 200, "snapshot entries are truncated to 200 bytes")
	}
	require.NotEmpty(t, snapshot.RecentHumanContext)
	assert.Contains(t, snapshot.RecentHumanContext, recentHumanMarker)
	assert.LessOrEqual(t, len(snapshot.RecentHumanContext), 200)

	raw, err := json.Marshal(card)
	require.NoError(t, err)
	for _, marker := range []string{promptMarker, systemMarker, qcMarker, sensitiveMarker} {
		assert.NotContains(t, string(raw), marker,
			"snapshot provenance must never read prompts, QC prompts, or sensitive variable values")
	}
}

func TestRaiseTrapDecisionSetsReleaseGateCategory(t *testing.T) {
	ctx := context.Background()
	runID := "run-trap-category"
	nodeAddr := "worker.trap-category"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	resp, err := rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		CardID:      "trap-card-release-gate",
		Prompt:      "Ship this revision?",
		Context:     "QC is green but the artifact has not been signed by a human yet.",
		TrapType:    "human",
		TrapName:    "release",
		CommitSHA:   sha2,
		TrapOptions: trapHumanOptions(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Card)
	assert.Equal(t, session.DecisionCategoryReleaseGate, resp.Card.Category,
		"a human trap is always a release gate, and only the host may declare it")

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, state.DecisionCards, 1)
	assert.Equal(t, session.DecisionCategoryReleaseGate, state.DecisionCards[0].Category)
	assert.Equal(t, epoch, state.CurrentEpoch)
}

// multiQuestionRequest builds the two-question card used by the validation matrix.
func multiQuestionRequest() *session.DecisionRequest {
	return &session.DecisionRequest{
		Question: "Two decisions are needed before the migration can continue.",
		Context:  "The migration touches both the storage backend and the cache invalidation guards.",
		Category: session.DecisionCategorySchemaAPI,
		Tags:     []string{"#Migration", "storage"},
		Options:  []string{"proceed", "hold"},
		OptionHints: map[string]string{
			"proceed": "keeps the schedule",
		},
		Recommended:       "proceed",
		RecommendedReason: "Both open questions are reversible.",
		Questions: []session.DecisionQuestion{
			{
				ID:          "storage",
				Question:    "Where do artifacts live?",
				Options:     []string{"s3", "local"},
				OptionHints: map[string]string{"s3": "zero-credential presigned URLs"},
				MultiSelect: false,
			},
			{
				ID:          "guards",
				Question:    "Which guards do we enable?",
				Options:     []string{"csp", "ticket", "origin-cluster"},
				OptionHints: map[string]string{"ticket": "requires the fiddly handshake"},
				MultiSelect: true,
			},
		},
	}
}

func TestSubmitDecisionValidatesMultiQuestionAnswers(t *testing.T) {
	ctx := context.Background()

	raiseMultiQuestionNode := func(t *testing.T, runID, nodeAddr string) *testRig {
		t.Helper()
		rig := newTestRig(t, runID, nodeAddr)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)
		outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			Outcome: runner.NodeOutcome{
				Status:          runner.StatusWaitingHuman,
				DecisionRequest: multiQuestionRequest(),
			},
		})
		require.NoError(t, err)
		require.NotNil(t, outResp.DecisionCard)
		require.Len(t, outResp.DecisionCard.Questions, 2)
		assert.Equal(t, []string{"migration", "storage"}, outResp.DecisionCard.Tags,
			"the card carries normalized tags")
		return rig
	}

	cardID := func(t *testing.T, rig *testRig) string {
		t.Helper()
		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		require.NotEmpty(t, state.DecisionCards)
		return state.DecisionCards[0].CardID
	}

	t.Run("unknown question id is rejected", func(t *testing.T) {
		rig := raiseMultiQuestionNode(t, "run-mq-unknown", "worker.mq-unknown")
		_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID: cardID(t, rig),
			Answers: map[string]node.DecisionAnswer{
				"nope": {Text: "hello"},
			},
		})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "unknown question ID")
		assert.Contains(t, err.Error(), "nope")
	})

	t.Run("oversized note is rejected", func(t *testing.T) {
		rig := raiseMultiQuestionNode(t, "run-mq-note", "worker.mq-note")
		_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID: cardID(t, rig),
			Answers: map[string]node.DecisionAnswer{
				"storage": {SelectedOptions: []string{"s3"}, Text: strings.Repeat("n", 4097)},
			},
		})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "4096")
	})

	t.Run("undeclared selected option is rejected", func(t *testing.T) {
		rig := raiseMultiQuestionNode(t, "run-mq-option", "worker.mq-option")
		_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID: cardID(t, rig),
			Answers: map[string]node.DecisionAnswer{
				"storage": {SelectedOptions: []string{"gcs"}},
			},
		})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "not declared for question")
	})

	t.Run("two selections on a single-select question are rejected", func(t *testing.T) {
		rig := raiseMultiQuestionNode(t, "run-mq-single", "worker.mq-single")
		_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID: cardID(t, rig),
			Answers: map[string]node.DecisionAnswer{
				"storage": {SelectedOptions: []string{"s3", "local"}},
			},
		})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "single-select")
	})

	t.Run("all-empty answers are rejected", func(t *testing.T) {
		rig := raiseMultiQuestionNode(t, "run-mq-empty", "worker.mq-empty")
		_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID: cardID(t, rig),
			Answers: map[string]node.DecisionAnswer{
				"storage": {Text: "   "},
				"guards":  {},
			},
		})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "at least one answer")
		assert.Contains(t, err.Error(), "storage")
		assert.Contains(t, err.Error(), "guards")
	})

	t.Run("valid mixed answers wake the node with exactly one fenced block", func(t *testing.T) {
		runID := "run-mq-valid"
		nodeAddr := "worker.mq-valid"
		rig := raiseMultiQuestionNode(t, runID, nodeAddr)
		deckID := cardID(t, rig)

		resp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID: deckID,
			Answers: map[string]node.DecisionAnswer{
				"storage": {SelectedOptions: []string{"s3"}},
				"guards":  {SelectedOptions: []string{"csp", "ticket"}, Text: "also keep no-referrer"},
			},
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.NotNil(t, resp.Card)
		assert.Equal(t, node.DecisionStatusAnswered, resp.Card.Status)
		require.Len(t, resp.Card.Answers, 2)
		assert.Equal(t, []string{"s3"}, resp.Card.Answers["storage"].SelectedOptions)
		assert.Equal(t, "also keep no-referrer", resp.Card.Answers["guards"].Text)

		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		var messages []string
		for _, item := range state.PendingInterjections {
			messages = append(messages, item.Message)
		}
		require.NotEmpty(t, messages, "the answered card must wake the node with a decision interjection")

		fenced := strings.Join(messages, "\n")
		assert.Equal(t, 1, strings.Count(fenced, "<human_decision_response card_id=\""+deckID+"\">"),
			"multi-question answers must emit exactly one fence")
		assert.Equal(t, 1, strings.Count(fenced, "</human_decision_response>"))
		assert.NotContains(t, fenced, "Human decision (")
		assert.NotContains(t, fenced, "Human response (")

		storageIdx := strings.Index(fenced, "question_id: storage")
		guardsIdx := strings.Index(fenced, "question_id: guards")
		require.GreaterOrEqual(t, storageIdx, 0)
		require.GreaterOrEqual(t, guardsIdx, 0)
		assert.Less(t, storageIdx, guardsIdx, "answers keep the declared question order")
		assert.Contains(t, fenced, "question: Where do artifacts live?")
		assert.Contains(t, fenced, "answer: s3")
		assert.Contains(t, fenced, "question: Which guards do we enable?")
		assert.Contains(t, fenced, "answer: csp, ticket — also keep no-referrer")

		// The answered card can never be raised or answered twice.
		_, err = rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID:  deckID,
			Answers: map[string]node.DecisionAnswer{"storage": {Text: "again"}},
		})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
	})
}

// Issue #28: a card may declare top-level `options` AND structured `questions` at the same time.
// Submitting the legacy top-level answer together with the structured answers map must be accepted,
// persisted, and rendered back into both the wake-up fence and the authoritative diary entry.
func TestSubmitDecisionAcceptsMixedTopLevelAndStructuredAnswers(t *testing.T) {
	ctx := context.Background()
	runID := "run-mixed-answers"
	nodeAddr := "worker.mixed-answers"
	rig := newTestRig(t, runID, nodeAddr)
	epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

	raised, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: multiQuestionRequest(),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, raised.DecisionCard)
	require.NotEmpty(t, raised.DecisionCard.Options, "the fixture declares top-level options")
	require.NotEmpty(t, raised.DecisionCard.Questions, "the fixture also declares structured questions")
	deckID := raised.DecisionCard.CardID

	resp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         deckID,
		SelectedOption: "proceed",
		AnswerText:     "ship it after the migration window",
		Answers: map[string]node.DecisionAnswer{
			"storage": {SelectedOptions: []string{"s3"}},
			"guards":  {SelectedOptions: []string{"csp", "ticket"}, Text: "keep no-referrer"},
		},
	})
	require.NoError(t, err, "a top-level answer plus a structured answers map must be accepted")
	require.True(t, resp.Accepted)
	require.NotNil(t, resp.Card)
	assert.Equal(t, node.DecisionStatusAnswered, resp.Card.Status)
	assert.Equal(t, "proceed", resp.Card.SelectedOption)
	assert.Equal(t, "ship it after the migration window", resp.Card.AnswerText)
	require.Len(t, resp.Card.Answers, 2)

	state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	// 1) The wake-up fence keeps its single-fence contract while rendering both surfaces.
	require.Len(t, state.PendingInterjections, 1)
	fenced := state.PendingInterjections[0].Message
	assert.Equal(t, 1, strings.Count(fenced, "<human_decision_response card_id=\""+deckID+"\">"))
	assert.Equal(t, 1, strings.Count(fenced, "</human_decision_response>"))
	assert.NotContains(t, fenced, "Human decision (")
	assert.Contains(t, fenced, "top_level_question: Two decisions are needed before the migration can continue.")
	assert.Contains(t, fenced, "selected_option: proceed")
	assert.Contains(t, fenced, "answer: ship it after the migration window")
	for _, want := range []string{
		"question_id: storage",
		"answer: s3",
		"question_id: guards",
		"answer: csp, ticket — keep no-referrer",
	} {
		assert.Contains(t, fenced, want)
	}
	topLevelIdx := strings.Index(fenced, "top_level_question:")
	storageIdx := strings.Index(fenced, "question_id: storage")
	require.GreaterOrEqual(t, topLevelIdx, 0)
	require.GreaterOrEqual(t, storageIdx, 0)
	assert.Less(t, topLevelIdx, storageIdx,
		"the top-level answer must precede the structured question blocks")

	// 2) The authoritative diary entry keeps the structured answers instead of dropping them.
	var entry *session.ConversationEntry
	for i := range state.Conversation {
		if state.Conversation[i].Kind == session.ConversationKindDecisionResponse {
			entry = &state.Conversation[i]
		}
	}
	require.NotNil(t, entry, "SubmitDecision records the authoritative decision_response entry")
	assert.Equal(t, "proceed", entry.SelectedOption)
	assert.Contains(t, entry.Text, "ship it after the migration window")
	assert.Contains(t, entry.Text, "storage: s3")
	assert.Contains(t, entry.Text, "guards: csp, ticket — keep no-referrer")
}

// QC-001: the legacy top-level answer text is the operator's free-form reply and carries the
// declared 16 KiB quota, so an oversized answer must never be persisted or re-injected.
func TestSubmitDecisionRejectsOversizedAnswerText(t *testing.T) {
	ctx := context.Background()

	raiseLegacyCard := func(t *testing.T, runID, nodeAddr string) (*testRig, string) {
		t.Helper()
		rig := newTestRig(t, runID, nodeAddr)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)
		outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
			Outcome: runner.NodeOutcome{
				Status: runner.StatusWaitingHuman,
				DecisionRequest: &session.DecisionRequest{
					Question: "REST or gRPC?",
					Context:  "Both transports pass the frozen contract tests today.",
					Options:  []string{"REST", "gRPC"},
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, outResp.DecisionCard)
		require.Empty(t, outResp.DecisionCard.Questions, "this exercises the legacy single-question path")
		return rig, outResp.DecisionCard.CardID
	}

	t.Run("an answer of exactly the quota is accepted", func(t *testing.T) {
		rig, cardID := raiseLegacyCard(t, "run-answer-limit-ok", "worker.answer-limit-ok")
		atLimit := strings.Repeat("a", session.MaxDecisionAnswerTextBytes)
		resp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{CardID: cardID, AnswerText: atLimit})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.NotNil(t, resp.Card)
		assert.Equal(t, atLimit, resp.Card.AnswerText)
		assert.Equal(t, node.DecisionStatusAnswered, resp.Card.Status)
	})

	t.Run("one byte over the quota is rejected before anything is persisted", func(t *testing.T) {
		rig, cardID := raiseLegacyCard(t, "run-answer-limit-over", "worker.answer-limit-over")
		oversized := strings.Repeat("a", session.MaxDecisionAnswerTextBytes+1)
		_, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{CardID: cardID, AnswerText: oversized})
		require.ErrorIs(t, err, node.ErrInvalidDecision)
		assert.Contains(t, err.Error(), "answer_text")
		assert.Contains(t, err.Error(), strconv.Itoa(session.MaxDecisionAnswerTextBytes))

		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		require.Len(t, state.DecisionCards, 1)
		assert.Equal(t, node.DecisionStatusPending, state.DecisionCards[0].Status,
			"a rejected answer must leave the card pending")
		assert.Empty(t, state.DecisionCards[0].AnswerText)
		assert.Empty(t, state.PendingInterjections,
			"a rejected answer must not be re-injected into the node diary")
	})
}

// QC-002: blob writes are durable side effects, so a report that outcome handling is about to
// reject must never reach the blob store.
func TestReportNodeOutcomeSkipsWidgetUploadForRejectedReports(t *testing.T) {
	ctx := context.Background()
	widgetReq := func() *session.DecisionRequest {
		return &session.DecisionRequest{
			Question:   "Which layout wins?",
			Context:    "Two candidate layout mockups are attached as widget HTML documents.",
			WidgetHTML: bigWidgetHTML,
		}
	}

	t.Run("an aborted report writes no blob", func(t *testing.T) {
		runID := "run-widget-aborted"
		nodeAddr := "worker.widget-aborted"
		store := newCapturingBlobStore()
		rig := newTestRigWithStore(t, runID, nodeAddr, store)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

		resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch, Aborted: true,
			Outcome: runner.NodeOutcome{
				Status:          runner.StatusWaitingHuman,
				DecisionRequest: widgetReq(),
			},
		})
		require.NoError(t, err)
		require.True(t, resp.IgnoredAborted)

		assert.Empty(t, store.putKeys(), "an ignored abort must not leave an orphaned widget blob")
		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		assert.Empty(t, state.DecisionCards, "an ignored abort must not create a decision card")
	})

	t.Run("a stale-epoch report writes no blob", func(t *testing.T) {
		runID := "run-widget-stale"
		nodeAddr := "worker.widget-stale"
		store := newCapturingBlobStore()
		rig := newTestRigWithStore(t, runID, nodeAddr, store)
		epoch, _ := startRunningNode(t, rig, runID, nodeAddr)

		resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch + 1,
			Outcome: runner.NodeOutcome{
				Status:          runner.StatusWaitingHuman,
				DecisionRequest: widgetReq(),
			},
		})
		require.NoError(t, err)
		require.True(t, resp.StaleEpoch)

		assert.Empty(t, store.putKeys(), "a fenced-out epoch must not leave an orphaned widget blob")
		state, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
		require.NoError(t, err)
		assert.Empty(t, state.DecisionCards, "a stale-epoch report must not create a decision card")
	})
}

// blockingNotifier keeps every node event durably pending by answering every delivery with a
// retryable verdict, which is exactly the state the P0-2 trap-answer loss needs.
func blockEventDelivery(rig *testRig, attempts int) {
	rig.runNotify.mu.Lock()
	defer rig.runNotify.mu.Unlock()
	for range attempts {
		rig.runNotify.eventErrs = append(rig.runNotify.eventErrs, errors.New("run actor unavailable"))
	}
}

// TestNodeActor_TrapAnswerPreservedBehindUnackedSucceededInDirectMode guards the unconditional half
// of slice 108: no plain status event may ever drop, overwrite, or prune a TrapAnswer, in every mode.
func TestNodeActor_TrapAnswerPreservedBehindUnackedSucceededInDirectMode(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-trap-direct"
	nodeAddr := "worker.trap.direct"
	rig := newTestRig(t, runID, nodeAddr)
	blockEventDelivery(rig, 8)

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, startResp.Status)

	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    startResp.Epoch,
		LeaseID:  startResp.LeaseID,
		Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	require.True(t, outResp.Accepted)

	committed := readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1)
	require.Equal(t, node.StatusSucceeded, committed.PendingEventAcks[0].Status)

	for _, cardID := range []string{"card-trap-a", "card-trap-b"} {
		raiseResp, raiseErr := rig.actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
			RunID:       runID,
			NodeAddr:    nodeAddr,
			CardID:      cardID,
			Prompt:      "release " + cardID,
			TrapType:    "human",
			TrapName:    "release_gate",
			TrapOptions: []node.TrapOption{{ID: "approve", Label: "Approve"}},
		})
		require.NoError(t, raiseErr)
		require.True(t, raiseResp.Accepted)

		decResp, decErr := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
			CardID:         cardID,
			SelectedOption: "approve",
			AnswerText:     "approved " + cardID,
		})
		require.NoError(t, decErr)
		require.True(t, decResp.Accepted)
	}

	committed = readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 3,
		"both trap answers must survive behind the unacked SUCCEEDED event")
	assert.Equal(t, node.StatusSucceeded, committed.PendingEventAcks[0].Status)
	require.NotNil(t, committed.PendingEventAcks[1].TrapAnswer)
	require.NotNil(t, committed.PendingEventAcks[2].TrapAnswer)
	assert.Equal(t, "card-trap-a", committed.PendingEventAcks[1].TrapAnswer.CardID)
	assert.Equal(t, "card-trap-b", committed.PendingEventAcks[2].TrapAnswer.CardID)
	assert.NotEqual(t, committed.PendingEventAcks[1].TrapAnswer.CardID,
		committed.PendingEventAcks[2].TrapAnswer.CardID, "two answers must never collapse into one row")

	// Clearing the injected failures drains the outbox in FIFO order: SUCCEEDED, then trap a, then
	// trap b, each delivered exactly once.
	rig.runNotify.mu.Lock()
	rig.runNotify.eventErrs = nil
	rig.runNotify.mu.Unlock()
	rig.actor.ReminderCall(node.DefaultEventAckReminderName, nil, "", "")

	committed = readCommittedNodeState(t, rig)
	assert.Empty(t, committed.PendingEventAcks)

	rig.runNotify.mu.Lock()
	delivered := slices.Clone(rig.runNotify.events)
	rig.runNotify.mu.Unlock()
	require.GreaterOrEqual(t, len(delivered), 3)
	tail := delivered[len(delivered)-3:]
	assert.Equal(t, node.StatusSucceeded, tail[0].Status)
	require.NotNil(t, tail[1].TrapAnswer)
	require.NotNil(t, tail[2].TrapAnswer)
	assert.Equal(t, "card-trap-a", tail[1].TrapAnswer.CardID)
	assert.Equal(t, "card-trap-b", tail[2].TrapAnswer.CardID)
}

// recordingRelayPublisher records every publish without delivering it, so a test can prove the
// head-of-line outbox discipline while the pending rows stay exactly where they were.
type recordingRelayPublisher struct {
	mu     sync.Mutex
	outbox []protocol.OutboxEnvelope
	wakes  []protocol.WakeEnvelope
	pubErr error
}

func (p *recordingRelayPublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pubErr != nil {
		return p.pubErr
	}
	p.outbox = append(p.outbox, env)
	return nil
}

func (p *recordingRelayPublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pubErr != nil {
		return p.pubErr
	}
	p.wakes = append(p.wakes, wake)
	return nil
}

func (p *recordingRelayPublisher) outboxIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.outbox))
	for _, env := range p.outbox {
		ids = append(ids, env.MessageID)
	}
	return ids
}

func (p *recordingRelayPublisher) lastOutboxID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.outbox) == 0 {
		return ""
	}
	return p.outbox[len(p.outbox)-1].MessageID
}

// newRelayModeActor builds a NodeActor wired to an async relay publisher, which is the only switch
// that enables the slice-108 outbox and fast-intake behaviour.
func (r *testRig) newRelayModeActor(pub relay.Publisher) *node.NodeActor {
	a := node.NewNodeActor(node.Options{
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
		ConfigResolver:    r.cfg,
		SlotManager:       r.slots,
		WorkerDispatcher:  r.workers,
		RunNotifier:       r.runNotify,
		ReminderScheduler: r.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
		BlobStore:         r.store,
		RelayPublisher:    pub,
	})
	a.SetID(r.actorID)
	a.SetStateManager(r.sm)
	return a
}

// outboxIDsOf returns the deterministic outbox identities of the committed rows, in FIFO order.
func outboxIDsOf(state committedNodeState) []string {
	ids := make([]string, 0, len(state.PendingEventAcks))
	for _, ev := range state.PendingEventAcks {
		ids = append(ids, node.NodeOutboxMessageID(ev))
	}
	return ids
}

func indexOfString(values []string, want string) int {
	for i, value := range values {
		if value == want {
			return i
		}
	}
	return -1
}

// raiseAndAnswerTrap raises one `trap "human"` card and answers it, which is the exact 060c/081a
// operator flow that must never lose an answer.
func raiseAndAnswerTrap(t *testing.T, actor *node.NodeActor, runID, nodeAddr, cardID string) {
	t.Helper()
	ctx := context.Background()
	raiseResp, err := actor.RaiseTrapDecision(ctx, &node.RaiseTrapDecisionReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		CardID:      cardID,
		Prompt:      "release " + cardID,
		TrapType:    "human",
		TrapName:    "release_gate",
		TrapOptions: []node.TrapOption{{ID: "approve", Label: "Approve"}},
	})
	require.NoError(t, err)
	require.True(t, raiseResp.Accepted)

	decResp, err := actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         cardID,
		SelectedOption: "approve",
		AnswerText:     "approved " + cardID,
	})
	require.NoError(t, err)
	require.True(t, decResp.Accepted)
}

func TestNodeActor_TrapAnswerNotDroppedWhenPriorSucceededStillPendingInOutbox(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-trap-outbox"
	nodeAddr := "worker.trap.outbox"
	rig := newTestRig(t, runID, nodeAddr)
	pub := &recordingRelayPublisher{}
	actor := rig.newRelayModeActor(pub)

	startResp, err := actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.True(t, startResp.Accepted)
	require.Equal(t, node.StatusQueuedSlot, startResp.Status,
		"the async path must park in QUEUED_SLOT and wake TryDispatch instead of dispatching inline")

	dispResp, err := actor.TryDispatch(ctx, &node.TryDispatchReq{})
	require.NoError(t, err)
	require.True(t, dispResp.Dispatched)

	live, err := actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, live.Status)
	epoch := live.CurrentEpoch
	runningID := node.NodeOutboxMessageID(node.NodeEventNotification{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch, Status: node.StatusRunning,
	})
	require.Equal(t, []string{runningID}, pub.outboxIDs(),
		"the RUNNING event must be the one and only outbox head and it stays unacked")

	outResp, err := actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
		LeaseID:  live.LeaseID,
		Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	require.True(t, outResp.Accepted)

	committed := readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1)
	require.Equal(t, node.StatusSucceeded, committed.PendingEventAcks[0].Status)
	succeededID := node.NodeOutboxMessageID(committed.PendingEventAcks[0])
	assert.NotEqual(t, runningID, succeededID, "the terminal event must publish under its own MessageID")

	raiseAndAnswerTrap(t, actor, runID, nodeAddr, "card-trap-1")
	raiseAndAnswerTrap(t, actor, runID, nodeAddr, "card-trap-2")

	committed = readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 3,
		"zero trap answers may be dropped, overwritten, or pruned while SUCCEEDED is unacked")
	assert.Equal(t, node.StatusSucceeded, committed.PendingEventAcks[0].Status)
	require.NotNil(t, committed.PendingEventAcks[1].TrapAnswer)
	require.NotNil(t, committed.PendingEventAcks[2].TrapAnswer)
	assert.Equal(t, "card-trap-1", committed.PendingEventAcks[1].TrapAnswer.CardID)
	assert.Equal(t, "card-trap-2", committed.PendingEventAcks[2].TrapAnswer.CardID)

	ids := outboxIDsOf(committed)
	assert.Len(t, map[string]struct{}{ids[0]: {}, ids[1]: {}, ids[2]: {}}, 3,
		"every row must own a distinct deterministic MessageID")
	assert.Equal(t, succeededID, ids[0])
	assert.Contains(t, ids[1], "|TRAP|card-trap-1")
	assert.Contains(t, ids[2], "|TRAP|card-trap-2")

	for _, id := range pub.outboxIDs() {
		assert.NotContains(t, id, "|TRAP|", "a trap answer must never jump the unacked outbox head")
	}
	assert.Empty(t, rig.runNotify.events, "async mode must never call RunActor inline")

	// Clearing the head relays the next head, strictly in FIFO order.
	ackResp, err := actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: ids[0], Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, ackResp.Cleared)
	assert.False(t, ackResp.Empty)
	assert.Equal(t, ids[1], pub.lastOutboxID(), "clearing the head must relay trap answer #1 next")

	// A duplicate acknowledgement of the cleared head must never remove a trap answer.
	dupResp, err := actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: ids[0], Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.False(t, dupResp.Cleared)
	assert.False(t, dupResp.Empty)
	committed = readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 2, "a duplicate ack may never remove another row")

	ackResp, err = actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: ids[1], Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, ackResp.Cleared)
	assert.False(t, ackResp.Empty)
	assert.Equal(t, ids[2], pub.lastOutboxID(), "clearing trap answer #1 must relay trap answer #2")

	finalResp, err := actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: ids[2], Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, finalResp.Cleared)
	assert.True(t, finalResp.Empty)
	assert.GreaterOrEqual(t, rig.reminders.unregisteredCount(node.DefaultEventAckReminderName), 1,
		"an empty outbox must retire the acknowledgement reminder")

	committed = readCommittedNodeState(t, rig)
	assert.Empty(t, committed.PendingEventAcks)

	published := pub.outboxIDs()
	assert.Less(t, indexOfString(published, ids[0]), indexOfString(published, ids[1]),
		"SUCCEEDED must be relayed before trap answer #1")
	assert.Less(t, indexOfString(published, ids[1]), indexOfString(published, ids[2]),
		"trap answer #1 must be relayed before trap answer #2")
}

func TestNodeActor_AsyncOutboxHeadOfLineRelayAndExactMessageID(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-outbox-head"
	nodeAddr := "worker.outbox.head"
	rig := newTestRig(t, runID, nodeAddr)
	pub := &recordingRelayPublisher{}
	actor := rig.newRelayModeActor(pub)

	startResp, err := actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusQueuedSlot, startResp.Status)
	dispResp, err := actor.TryDispatch(ctx, &node.TryDispatchReq{})
	require.NoError(t, err)
	require.True(t, dispResp.Dispatched)

	live, err := actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, live.Status)
	echo := node.NodeEventNotification{
		RunID: runID, NodeAddr: nodeAddr, Epoch: live.CurrentEpoch, Status: node.StatusRunning,
	}
	runningID := node.NodeOutboxMessageID(echo)
	assert.Equal(t, runningID, node.NodeOutboxMessageID(echo), "the MessageID must be deterministic")
	assert.Equal(t, runningID, pub.lastOutboxID(), "the RUNNING event must be relayed as the head")

	// Race the RUNNING acknowledgement against the terminal report: the exact-MessageID fence must
	// keep the terminal event regardless of which side wins.
	var wg sync.WaitGroup
	var reportErr, ackErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, reportErr = actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
			RunID:    runID,
			NodeAddr: nodeAddr,
			Epoch:    live.CurrentEpoch,
			LeaseID:  live.LeaseID,
			Outcome:  runner.NodeOutcome{Status: runner.StatusSucceeded},
		})
	}()
	go func() {
		defer wg.Done()
		_, ackErr = actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: runningID, Verdict: protocol.AckAccepted})
	}()
	wg.Wait()
	require.NoError(t, reportErr)
	require.NoError(t, ackErr)

	committed := readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1, "exactly the terminal event must survive the race")
	assert.Equal(t, node.StatusSucceeded, committed.PendingEventAcks[0].Status)
	succeededID := node.NodeOutboxMessageID(committed.PendingEventAcks[0])
	assert.NotEqual(t, runningID, succeededID)

	// A duplicate acknowledgement of the RUNNING row can never clear the SUCCEEDED row.
	dupResp, err := actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: runningID, Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.False(t, dupResp.Cleared)
	assert.False(t, dupResp.Empty)
	committed = readCommittedNodeState(t, rig)
	require.Len(t, committed.PendingEventAcks, 1, "a stale duplicate ack must not touch another row")
	assert.Equal(t, succeededID, node.NodeOutboxMessageID(committed.PendingEventAcks[0]))

	published := pub.outboxIDs()
	require.NotEmpty(t, published)
	assert.Equal(t, runningID, published[0], "the RUNNING event must be relayed first")
	assert.Contains(t, published, succeededID, "the surviving head must be relayed")

	finalResp, err := actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: succeededID, Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.True(t, finalResp.Cleared)
	assert.True(t, finalResp.Empty)
	committed = readCommittedNodeState(t, rig)
	assert.Empty(t, committed.PendingEventAcks)
	assert.Empty(t, rig.runNotify.events, "async mode must never call RunActor inline")
}

// slowWorkerDispatcher blocks StartNode so a wake path that dispatches inline cannot hide.
type slowWorkerDispatcher struct {
	*fakeWorkerDispatcher
	delay time.Duration
}

func (s *slowWorkerDispatcher) StartNode(ctx context.Context, appID string, req daemon.StartNodeRequest) (daemon.StartNodeResponse, error) {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return daemon.StartNodeResponse{}, ctx.Err()
		}
	}
	return s.fakeWorkerDispatcher.StartNode(ctx, appID, req)
}

// relayNodeInvoker routes in-memory relay traffic back into the actor under test, mirroring the Dapr
// actor invocation table: RunActor.OnNodeEvent acks, NodeActor.AckOutbox settles, and
// NodeActor.TryDispatch runs the queued epoch.
type relayNodeInvoker struct {
	mu        sync.Mutex
	actor     *node.NodeActor
	actorID   string
	runID     string
	runEvents []node.NodeEventNotification
}

func (i *relayNodeInvoker) setActor(a *node.NodeActor) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.actor = a
}

func (i *relayNodeInvoker) nodeActor() *node.NodeActor {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.actor
}

func (i *relayNodeInvoker) recordedRunEvents() []node.NodeEventNotification {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.Clone(i.runEvents)
}

func (i *relayNodeInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	switch {
	case actorType == "RunActor" && actorID == i.runID && method == "OnNodeEvent":
		var ev node.NodeEventNotification
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil, err
		}
		i.mu.Lock()
		i.runEvents = append(i.runEvents, ev)
		i.mu.Unlock()
		return json.Marshal(map[string]any{"accepted": true})
	case actorType == node.ActorType && actorID == i.actorID && method == "AckOutbox":
		var req protocol.AckOutboxReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, err
		}
		resp, err := i.nodeActor().AckOutbox(ctx, &req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(resp)
	case actorType == node.ActorType && actorID == i.actorID && method == "TryDispatch":
		resp, err := i.nodeActor().TryDispatch(ctx, &node.TryDispatchReq{})
		if err != nil {
			return nil, err
		}
		return json.Marshal(resp)
	default:
		return nil, fmt.Errorf("unexpected actor invocation %s/%s/%s", actorType, actorID, method)
	}
}

// waitBusIdle drives the relay to quiescence with a bounded wait instead of a sleep loop.
func waitBusIdle(t *testing.T, bus *relay.InMemoryBus) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, bus.WaitIdle(waitCtx))
}

func readLiveNodeState(t *testing.T, actor *node.NodeActor) *node.GetNodeStateResp {
	t.Helper()
	state, err := actor.GetState(context.Background(), &node.GetNodeStateReq{})
	require.NoError(t, err)
	return state
}

func TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-fast-intake"
	nodeAddr := "worker.fast.intake"
	rig := newTestRig(t, runID, nodeAddr)

	invoker := &relayNodeInvoker{actorID: rig.actorID, runID: runID}
	bus, err := relay.NewInMemoryBus(relay.NewTurnLockedInvoker(invoker))
	require.NoError(t, err)
	defer bus.Close()

	// Every dispatch in this test takes 300 ms, so any inline dispatch path is unmissable.
	slow := &slowWorkerDispatcher{fakeWorkerDispatcher: rig.workers, delay: 300 * time.Millisecond}
	actor := node.NewNodeActor(node.Options{
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
		ConfigResolver:    rig.cfg,
		SlotManager:       rig.slots,
		WorkerDispatcher:  slow,
		RunNotifier:       rig.runNotify,
		ReminderScheduler: rig.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
		RelayPublisher:    bus,
	})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)
	invoker.setActor(actor)

	const wakeBudget = 15 * time.Millisecond

	// 1. StartOrResume parks in QUEUED_SLOT and hands the dispatch to a wake.
	startedAt := time.Now()
	startResp, err := actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	startElapsed := time.Since(startedAt)
	require.NoError(t, err)
	require.True(t, startResp.Accepted)
	assert.Equal(t, node.StatusQueuedSlot, startResp.Status)
	assert.Less(t, startElapsed, wakeBudget, "StartOrResume must not block on the 300 ms dispatcher")

	waitBusIdle(t, bus)
	live := readLiveNodeState(t, actor)
	require.Equal(t, node.StatusRunning, live.Status, "the async TryDispatch wake must dispatch the node")
	require.Len(t, rig.workers.startCalls, 1)
	require.NotEmpty(t, invoker.recordedRunEvents(), "the RUNNING event must reach the RunActor stub")

	// 2. OnWorkerDead persists the requeue, wakes, and must return a nil error so the registry outbox
	// settles exactly once.
	deadStartedAt := time.Now()
	deadResp, err := actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID:   live.LeaseID,
		ProcessID: live.WorkerProcessID,
		AppID:     live.WorkerAppID,
		Reason:    "ping timeout",
	})
	deadElapsed := time.Since(deadStartedAt)
	require.NoError(t, err, "OnWorkerDead must return nil so the registry outbox settles once")
	require.True(t, deadResp.Handled)
	assert.Equal(t, node.StatusQueuedSlot, deadResp.Status)
	assert.Less(t, deadElapsed, wakeBudget, "OnWorkerDead must not dispatch inline")

	waitBusIdle(t, bus)
	live = readLiveNodeState(t, actor)
	require.Equal(t, node.StatusRunning, live.Status)
	assert.Len(t, rig.workers.startCalls, 2)

	// 3. SubmitDecision on a paused card bumps the epoch, wakes, and returns immediately.
	pauseResp, err := actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    live.CurrentEpoch,
		LeaseID:  live.LeaseID,
		Outcome:  runner.NodeOutcome{Status: runner.StatusWaitingHuman, PauseReason: "operator gate"},
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Accepted)
	live = readLiveNodeState(t, actor)
	require.Equal(t, node.StatusWaitingHuman, live.Status)
	require.Len(t, live.DecisionCards, 1)
	cardID := live.DecisionCards[0].CardID

	decidedAt := time.Now()
	decResp, err := actor.SubmitDecision(ctx, &node.SubmitDecisionReq{CardID: cardID, AnswerText: "go ahead"})
	decideElapsed := time.Since(decidedAt)
	require.NoError(t, err)
	require.True(t, decResp.Accepted)
	assert.True(t, decResp.AutoResumed)
	assert.Equal(t, node.StatusQueuedSlot, decResp.Status)
	assert.Less(t, decideElapsed, wakeBudget, "SubmitDecision must not dispatch inline")

	waitBusIdle(t, bus)
	live = readLiveNodeState(t, actor)
	require.Equal(t, node.StatusRunning, live.Status)
	assert.Len(t, rig.workers.startCalls, 3)

	// 4. EnqueueInterjection on a waiting node answers the card, wakes, and returns immediately.
	pauseResp, err = actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    live.CurrentEpoch,
		LeaseID:  live.LeaseID,
		Outcome:  runner.NodeOutcome{Status: runner.StatusWaitingHuman, PauseReason: "second gate"},
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Accepted)
	live = readLiveNodeState(t, actor)
	require.Equal(t, node.StatusWaitingHuman, live.Status)

	injectedAt := time.Now()
	intResp, err := actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "continue with option B"})
	injectElapsed := time.Since(injectedAt)
	require.NoError(t, err)
	assert.True(t, intResp.AutoResumed)
	assert.Greater(t, intResp.Epoch, uint64(0))
	assert.Less(t, injectElapsed, wakeBudget, "EnqueueInterjection must not dispatch inline")

	waitBusIdle(t, bus)
	live = readLiveNodeState(t, actor)
	require.Equal(t, node.StatusRunning, live.Status)
	assert.Len(t, rig.workers.startCalls, 4, "each wake must dispatch the node exactly once")
	assert.Empty(t, rig.runNotify.events, "async mode must never call RunActor inline")
}

// readPersistedAcks returns the durable outbox rows without requiring a dispatch spec, so the
// retry path can be asserted on a node that has never claimed a slot.
func readPersistedAcks(t *testing.T, rig *testRig) []node.NodeEventNotification {
	t.Helper()
	rig.sm.mu.Lock()
	raw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	require.NotEmpty(t, raw, "node state must be committed")
	var doc committedNodeState
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc.PendingEventAcks
}

// TestNodeActor_AckRetryReminderSurvivesStateLoadFailure pins the QC-001 invariant: a transient
// state read failure must never be mistaken for an empty outbox. In async mode the ack reminder is
// the only thing that republishes a durable PendingEventAcks head, so disarming it on a failed read
// strands the message until some unrelated event happens to deliver it.
func TestNodeActor_AckRetryReminderSurvivesStateLoadFailure(t *testing.T) {
	ctx := context.Background()
	runID := "run-node-ack-load-failure"
	nodeAddr := "worker.ack.load"
	rig := newTestRig(t, runID, nodeAddr)
	pub := &recordingRelayPublisher{}
	actor := rig.newRelayModeActor(pub)

	// Stage one durable outbox row through the real 060c/081a operator flow.
	raiseAndAnswerTrap(t, actor, runID, nodeAddr, "card-load")
	require.Len(t, pub.outboxIDs(), 1, "the trap answer must be relayed as the outbox head")
	require.Len(t, readPersistedAcks(t, rig), 1)

	// The retry tick now hits a transient state-store failure.
	rig.sm.setFailReads(true)
	actor.ReminderCall(node.DefaultEventAckReminderName, nil, "", "")
	rig.sm.setFailReads(false)

	assert.NotContains(t, rig.reminders.unregisteredNames(), node.DefaultEventAckReminderName,
		"a failed state read must never disarm the ack retry reminder")
	require.Len(t, readPersistedAcks(t, rig), 1,
		"the outbox row must stay durable across the failed read")

	// Once the store recovers the retry republishes the identical head, so nothing is stranded.
	actor.ReminderCall(node.DefaultEventAckReminderName, nil, "", "")
	ids := pub.outboxIDs()
	require.Len(t, ids, 2, "the retry must republish the head after the store recovers")
	assert.Equal(t, ids[0], ids[1], "the retry must republish the identical MessageID")

	// Positive control: a successful read of an empty outbox still unregisters the reminder.
	ackResp, err := actor.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: ids[0], Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	require.True(t, ackResp.Cleared)
	require.True(t, ackResp.Empty)
	actor.ReminderCall(node.DefaultEventAckReminderName, nil, "", "")
	assert.Contains(t, rig.reminders.unregisteredNames(), node.DefaultEventAckReminderName,
		"a confirmed-empty outbox must unregister the reminder")
}

func TestNodeActor_SubmitDecisionAutoResumesWhenRunResumedDespiteStaleManualPaused(t *testing.T) {
	ctx := context.Background()
	runID := "run-stale-manual-paused"
	nodeAddr := "worker.stale-pause"
	rig := newTestRig(t, runID, nodeAddr)

	startResp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	// Slice 162: a non-forced pause of a RUNNING node records a pending cooperative pause and keeps
	// ManualPaused=false, so only a genuinely stale ManualPaused is exercised below.
	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "planned pause"})
	require.NoError(t, err)

	// Before the pause drains, the worker parks in WAITING_HUMAN via sofa_pause_for_human.
	outResp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     1,
		LeaseID:   startResp.LeaseID,
		ProcessID: startResp.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:      runner.StatusWaitingHuman,
			PauseReason: "Paused for operator",
		},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusWaitingHuman, outResp.Status)
	require.NotNil(t, outResp.DecisionCard)

	// Later the Run is resumed (RunPaused=false) and the operator answers the decision card.
	// A stale ManualPaused on a WAITING_HUMAN node must NOT block auto-resume when RunPaused=false.
	subResp, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:     outResp.DecisionCard.CardID,
		AnswerText: "Continue work",
		RunPaused:  false,
	})
	require.NoError(t, err)
	assert.True(t, subResp.Accepted)
	assert.True(t, subResp.AutoResumed, "answering a WAITING_HUMAN card on an unpaused run must auto-resume")
	assert.Equal(t, uint64(2), subResp.Epoch)
	assert.Equal(t, node.StatusRunning, subResp.Status)

	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.False(t, st.ManualPaused, "auto-resume must clear stale ManualPaused")
}
