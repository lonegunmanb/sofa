package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	daprclient "github.com/dapr/go-sdk/client"
	runpkg "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/blob/presigned"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

const (
	envTaskBlobServerAddr = "SOFA_SERVER_ADDR"
	envTaskBlobAPIToken   = "SOFA_API_TOKEN"
)

var (
	checkpointObjectRe     = regexp.MustCompile(`^seq-([0-9]{6})-e([0-9]+)-artifacts\.zip$`)
	productionCheckpointRe = regexp.MustCompile(`^seq-[0-9]{6}\.json$`)
	attemptScopeRe         = regexp.MustCompile(`^g([0-9]+)-a([0-9]+)$`)
)

// presignBlobClient is the control-plane boundary that mints short-lived object
// capabilities for a single task shard.
type presignBlobClient interface {
	PresignBlob(ctx context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error)
}

// assignmentEpochFence tracks the newest observed epoch for every (run, node)
// assignment in this worker process so a retained store from an older epoch
// fails closed even before reaching the control plane.
type assignmentEpochFence struct {
	mu     sync.Mutex
	latest map[string]uint64
}

func (f *assignmentEpochFence) observe(runID, nodeAddr string, epoch uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.latest == nil {
		f.latest = map[string]uint64{}
	}
	key := runID + "\x00" + nodeAddr
	if epoch > f.latest[key] {
		f.latest[key] = epoch
	}
}

func (f *assignmentEpochFence) check(runID, nodeAddr string, epoch uint64) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if current := f.latest[runID+"\x00"+nodeAddr]; current > 0 && epoch < current {
		return fmt.Errorf("%w: task epoch %d is stale (current %d)", checkpoint.ErrStaleEpoch, epoch, current)
	}
	return nil
}

// newEnvTaskBlobStoreResolver builds a per-task blob store resolver from the
// control-plane API environment, falling back to the worker's Dapr control
// plane when no HTTP endpoint is configured.
func newEnvTaskBlobStoreResolver(lookup func(string) (string, bool)) func(context.Context, string, string, uint64) (blob.Store, error) {
	return newEnvTaskBlobStoreResolverWithProvider(lookup, nil)
}

func newEnvTaskBlobStoreResolverWithProvider(
	lookup func(string) (string, bool),
	cpProvider func() daprclient.Client,
) func(context.Context, string, string, uint64) (blob.Store, error) {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	fence := &assignmentEpochFence{}
	return func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
		fence.observe(runID, nodeAddr, epoch)
		if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" || epoch == 0 {
			return nil, errors.New("task blob scope requires run_id, node_addr and a non-zero epoch")
		}
		addr := strings.TrimSpace(envOrDefault(lookup, envTaskBlobServerAddr, ""))
		if addr == "" {
			return newDaprTaskScopedStore(cpProvider, fence, runID, nodeAddr, epoch)
		}
		client := nibclient.New(addr, strings.TrimSpace(envOrDefault(lookup, envTaskBlobAPIToken, "")))
		return newTaskScopedPresignedStoreWithProviderCtx(ctx, client, cpProvider, fence, runID, nodeAddr, epoch)
	}
}

func newTaskBlobStoreResolverWithProvider(
	client presignBlobClient,
	cpProvider func() daprclient.Client,
) func(context.Context, string, string, uint64) (blob.Store, error) {
	fence := &assignmentEpochFence{}
	return func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
		fence.observe(runID, nodeAddr, epoch)
		if client == nil {
			return nil, nil
		}
		return newTaskScopedPresignedStoreWithProviderCtx(ctx, client, cpProvider, fence, runID, nodeAddr, epoch)
	}
}

func newTaskScopedPresignedStoreWithProvider(
	client presignBlobClient,
	cpProvider func() daprclient.Client,
	fence *assignmentEpochFence,
	runID, nodeAddr string,
	epoch uint64,
) (blob.Store, error) {
	return newTaskScopedPresignedStoreWithProviderCtx(
		context.Background(), client, cpProvider, fence, runID, nodeAddr, epoch,
	)
}

func newTaskScopedPresignedStoreWithProviderCtx(
	ctx context.Context,
	client presignBlobClient,
	cpProvider func() daprclient.Client,
	fence *assignmentEpochFence,
	runID, nodeAddr string,
	epoch uint64,
) (blob.Store, error) {
	if client == nil {
		return nil, nil
	}
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" || epoch == 0 {
		return nil, errors.New("task blob scope requires run_id, node_addr and a non-zero epoch")
	}
	generation, attempt := uint64(1), uint64(1)
	if scope, ok := nibworker.TaskAssignmentScopeFromContext(ctx); ok {
		if scope.Generation > 0 {
			generation = scope.Generation
		}
		if scope.Attempt > 0 {
			attempt = scope.Attempt
		}
	}
	minter := &taskScopedBlobMinter{
		client:     client,
		cpProvider: cpProvider,
		fence:      fence,
		runID:      runID,
		nodeAddr:   nodeAddr,
		epoch:      epoch,
		generation: generation,
		attempt:    attempt,
		nodeLogKey: runner.NodeLogBlobKey(runID, nodeAddr, epoch),
		runSeg:     sanitizeRunSegment(runID),
		nodeSeg:    sanitizeNodeSegment(nodeAddr),
		nodeAlias:  sofaSanitizeSegment(nodeAddr, "worker"),
	}
	return presigned.New(presigned.Options{Minter: minter, PutMinter: minter})
}

func newDaprTaskScopedStore(
	cpProvider func() daprclient.Client,
	fence *assignmentEpochFence,
	runID, nodeAddr string,
	epoch uint64,
) (blob.Store, error) {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" || epoch == 0 {
		return nil, errors.New("task blob scope requires run_id, node_addr and a non-zero epoch")
	}
	minter := &daprTaskBlobMinter{
		cpProvider: cpProvider,
		fence:      fence,
		runID:      runID,
		nodeAddr:   nodeAddr,
		epoch:      epoch,
	}
	return presigned.New(presigned.Options{Minter: minter, PutMinter: minter})
}

type taskScopedBlobMinter struct {
	client     presignBlobClient
	cpProvider func() daprclient.Client
	fence      *assignmentEpochFence
	runID      string
	nodeAddr   string
	epoch      uint64
	generation uint64
	attempt    uint64
	nodeLogKey string
	runSeg     string
	nodeSeg    string
	nodeAlias  string
}

func (m *taskScopedBlobMinter) MintGetURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.presign(ctx, key, http.MethodGet, "", 0)
}

func (m *taskScopedBlobMinter) MintHeadURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.presign(ctx, key, http.MethodHead, "", 0)
}

func (m *taskScopedBlobMinter) MintPutURL(ctx context.Context, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	return m.presign(ctx, key, http.MethodPut, sha256Hex, sizeBytes)
}

func (m *taskScopedBlobMinter) presign(ctx context.Context, key, method, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if err := validateTaskBlobRequest(key, method, sha256Hex, sizeBytes); err != nil {
		return blob.PresignedURL{}, err
	}
	if err := m.fence.check(m.runID, m.nodeAddr, m.epoch); err != nil {
		return blob.PresignedURL{}, err
	}
	localAllowed, hardDenied := m.localAllow(key, method)
	if hardDenied {
		return blob.PresignedURL{}, fmt.Errorf("%w: task blob key %q is not authorized for (%s, %s, epoch %d)", blob.ErrInvalidKey, key, m.runID, m.nodeAddr, m.epoch)
	}
	approved, unavailable, err := m.authorizeWithControlPlane(ctx, key, method, sha256Hex, sizeBytes)
	if err != nil {
		return blob.PresignedURL{}, err
	}
	if !approved && (!localAllowed || !unavailable) {
		return blob.PresignedURL{}, fmt.Errorf("%w: task blob key %q is not authorized for (%s, %s, epoch %d)", blob.ErrInvalidKey, key, m.runID, m.nodeAddr, m.epoch)
	}
	resp, err := m.client.PresignBlob(ctx, nibclient.PresignBlobRequest{
		Key:       key,
		Method:    method,
		SHA256:    sha256Hex,
		SizeBytes: sizeBytes,
	})
	if err != nil {
		return blob.PresignedURL{}, err
	}
	if resp == nil || strings.TrimSpace(resp.URL) == "" {
		return blob.PresignedURL{}, fmt.Errorf("control plane returned an empty presigned URL for %q", key)
	}
	return blob.PresignedURL{
		URL:       resp.URL,
		Method:    resp.Method,
		ExpiresAt: resp.ExpiresAt,
		Headers:   resp.Headers,
	}, nil
}

func validateTaskBlobRequest(key, method, sha256Hex string, sizeBytes int64) error {
	if err := blob.ValidateKey(key); err != nil {
		return err
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		return nil
	case http.MethodPut:
		if !blob.IsValidSHA256Hex(sha256Hex) || sizeBytes < 0 {
			return fmt.Errorf("%w: PUT requires a valid sha256 and non-negative size", blob.ErrInvalidKey)
		}
		return nil
	default:
		return fmt.Errorf("%w: method %q is not supported", blob.ErrInvalidKey, method)
	}
}

func (m *taskScopedBlobMinter) authorizeWithControlPlane(ctx context.Context, key, method, sha256Hex string, sizeBytes int64) (bool, bool, error) {
	if m.cpProvider == nil {
		return false, true, nil
	}
	approved, unavailable, err := invokeScopedMintCheck(ctx, m.cpProvider, m.runID, m.nodeAddr, m.epoch, key, method, sha256Hex, sizeBytes)
	if err != nil {
		return false, unavailable, err
	}
	return approved, unavailable, nil
}

var errScopedMintMethodUnavailable = errors.New("scoped mint method unavailable")

func invokeScopedMintCheck(
	ctx context.Context,
	provider func() daprclient.Client,
	runID, nodeAddr string,
	epoch uint64,
	key, method, sha256Hex string,
	sizeBytes int64,
) (approved bool, unavailable bool, err error) {
	defer func() {
		if recover() != nil {
			approved = false
			unavailable = true
			err = nil
		}
	}()
	client := provider()
	if client == nil {
		return false, true, nil
	}
	approved, mintErr := callScopedMint(ctx, client, runID, nodeAddr, epoch, key, method, sha256Hex, sizeBytes)
	if mintErr == nil {
		return approved, false, nil
	}
	if !isControlPlaneMethodUnavailable(mintErr) {
		return false, false, mintErr
	}
	approved, checked, stateErr := callGetStateMint(ctx, client, runID, nodeAddr, epoch, key, method)
	if !checked {
		return false, true, nil
	}
	if stateErr != nil {
		return false, false, stateErr
	}
	return approved, false, nil
}

func callScopedMint(
	ctx context.Context,
	client daprclient.Client,
	runID, nodeAddr string,
	epoch uint64,
	key, method, sha256Hex string,
	sizeBytes int64,
) (approved bool, err error) {
	defer func() {
		if recover() != nil {
			approved = false
			err = errScopedMintMethodUnavailable
		}
	}()
	cp, cpErr := runpkg.NewRemoteNodeControlPlaneForNode(client, runID, nodeAddr, epoch)
	if cpErr != nil {
		return false, cpErr
	}
	_, mintErr := cp.MintScopedBlobURL(ctx, runpkg.MintScopedBlobURLReq{
		Epoch:     epoch,
		Method:    method,
		Key:       key,
		SHA256:    sha256Hex,
		SizeBytes: sizeBytes,
	})
	if mintErr != nil {
		return false, mintErr
	}
	return true, nil
}

func callGetStateMint(
	ctx context.Context,
	client daprclient.Client,
	runID, nodeAddr string,
	epoch uint64,
	key, method string,
) (approved bool, checked bool, err error) {
	defer func() {
		if recover() != nil {
			approved = false
			checked = false
			err = nil
		}
	}()
	stub, stubErr := runpkg.NewClientStubForNode(runID, nodeAddr, client)
	if stubErr != nil {
		return false, false, stubErr
	}
	if stub.GetState == nil {
		return false, false, nil
	}
	state, stateErr := stub.GetState(ctx, &runpkg.GetNodeStateReq{})
	if stateErr != nil {
		return false, true, stateErr
	}
	if state == nil || state.CurrentEpoch != epoch || state.ManualPaused || state.Status != runpkg.StatusRunning {
		return false, true, fmt.Errorf("%w: task epoch %d is not active for %s", checkpoint.ErrStaleEpoch, epoch, nodeAddr)
	}
	return stateDispatchAllowsKey(state, runID, nodeAddr, epoch, key, method), true, nil
}

func stateDispatchAllowsKey(
	state *runpkg.GetNodeStateResp,
	runID, nodeAddr string,
	epoch uint64,
	key, method string,
) bool {
	rest, scopeOK := stripAttemptScopeKey(key)
	if !scopeOK {
		return false
	}
	if method != http.MethodPut && stateDispatchExactKey(state, key, rest) {
		return true
	}
	if rest == runner.NodeLogBlobKey(runID, nodeAddr, epoch) {
		return true
	}
	runSeg := sanitizeRunSegment(runID)
	if strings.HasPrefix(rest, "runs/"+runSeg+"/checkpoints/") {
		suffix := strings.TrimPrefix(rest, "runs/"+runSeg+"/checkpoints/")
		slash := strings.IndexByte(suffix, '/')
		if slash > 0 && checkpointNodeSegmentMatches(suffix[:slash], nodeAddr) {
			return checkpointObjectAllows(suffix[slash+1:], method, epoch, true)
		}
		return false
	}
	if strings.HasPrefix(rest, "runs/"+runSeg+"/artifacts/") {
		name := strings.TrimPrefix(rest, "runs/"+runSeg+"/artifacts/")
		return method == http.MethodPut && isArtifactObjectName(name)
	}
	if method != http.MethodPut && strings.HasPrefix(rest, "runs/"+runSeg+"/plan/") {
		suffix := strings.TrimPrefix(rest, "runs/"+runSeg+"/plan/")
		if suffix != "" && !strings.Contains(suffix, "/") {
			return true
		}
	}
	return false
}

func stateDispatchExactKey(state *runpkg.GetNodeStateResp, key, rest string) bool {
	if state == nil || state.Dispatch == nil {
		return false
	}
	if state.Dispatch.PlanBlobKey != "" && (key == state.Dispatch.PlanBlobKey || rest == state.Dispatch.PlanBlobKey) {
		return true
	}
	for _, imp := range state.Dispatch.Imports {
		for _, src := range imp.Sources {
			blobKey := src.Artifact.BlobKey
			if blobKey != "" && (key == blobKey || rest == blobKey) {
				return true
			}
		}
	}
	return false
}

func stripAttemptScopeKey(key string) (string, bool) {
	slash := strings.IndexByte(key, '/')
	if slash <= 0 {
		return key, true
	}
	first := key[:slash]
	if !strings.HasPrefix(first, "g") || !strings.Contains(first, "-a") {
		return key, true
	}
	if attemptScopeRe.FindStringSubmatch(first) == nil {
		return "", false
	}
	return key[slash+1:], true
}

func checkpointNodeSegmentMatches(segment, nodeAddr string) bool {
	return segment == sanitizeNodeSegment(nodeAddr) || segment == sofaSanitizeSegment(nodeAddr, "worker")
}

func checkpointObjectAllows(name, method string, epoch uint64, hasAttemptScope bool) bool {
	if objectEpoch, ok := checkpointObjectEpoch(name); ok {
		return method != http.MethodPut || objectEpoch == epoch
	}
	if productionCheckpointRe.MatchString(name) {
		if method == http.MethodPut {
			return hasAttemptScope
		}
		return true
	}
	return false
}

func sofaSanitizeSegment(raw, fallback string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func isControlPlaneMethodUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errScopedMintMethodUnavailable) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "method") && (strings.Contains(msg, "not found") || strings.Contains(msg, "unknown") || strings.Contains(msg, "not implemented"))
}

func (m *taskScopedBlobMinter) localAllow(key, method string) (allowed bool, hardDenied bool) {
	rest, hasScope, scopeOK := m.stripAttemptScope(key, method)
	if !scopeOK || rest == "" {
		return false, true
	}
	if rest == m.nodeLogKey {
		return true, false
	}
	ownLogPrefix := "runs/" + m.runSeg + "/logs/"
	if strings.HasPrefix(rest, ownLogPrefix) {
		return false, true
	}
	ownCheckpointPrefix := "runs/" + m.runSeg + "/checkpoints/"
	if strings.HasPrefix(rest, ownCheckpointPrefix) {
		suffix := strings.TrimPrefix(rest, ownCheckpointPrefix)
		slash := strings.IndexByte(suffix, '/')
		if slash <= 0 {
			return false, true
		}
		segment := suffix[:slash]
		name := suffix[slash+1:]
		if segment != m.nodeSeg && segment != m.nodeAlias {
			return false, true
		}
		if !checkpointObjectAllows(name, method, m.epoch, hasScope) {
			return false, true
		}
		return true, false
	}
	ownArtifactPrefix := "runs/" + m.runSeg + "/artifacts/"
	if strings.HasPrefix(rest, ownArtifactPrefix) {
		name := strings.TrimPrefix(rest, ownArtifactPrefix)
		if method == http.MethodPut {
			if isArtifactObjectName(name) {
				return true, false
			}
			return false, true
		}
		return false, false
	}
	if method == http.MethodPut {
		return false, true
	}
	if strings.HasPrefix(rest, "runs/"+m.runSeg+"/plan/") {
		suffix := strings.TrimPrefix(rest, "runs/"+m.runSeg+"/plan/")
		if suffix != "" && !strings.Contains(suffix, "/") {
			return true, false
		}
		return false, true
	}
	return false, false
}

func (m *taskScopedBlobMinter) stripAttemptScope(key, method string) (rest string, hasScope bool, ok bool) {
	slash := strings.IndexByte(key, '/')
	if slash <= 0 {
		return key, false, true
	}
	first := key[:slash]
	if !strings.HasPrefix(first, "g") || !strings.Contains(first, "-a") {
		return key, false, true
	}
	match := attemptScopeRe.FindStringSubmatch(first)
	if match == nil {
		return "", false, false
	}
	gen, genErr := strconv.ParseUint(match[1], 10, 64)
	attempt, attemptErr := strconv.ParseUint(match[2], 10, 64)
	if genErr != nil || attemptErr != nil || gen == 0 || attempt == 0 {
		return "", false, false
	}
	if strings.EqualFold(strings.TrimSpace(method), http.MethodPut) {
		boundGen := m.generation
		if boundGen == 0 {
			boundGen = 1
		}
		boundAttempt := m.attempt
		if boundAttempt == 0 {
			boundAttempt = 1
		}
		if gen != boundGen || attempt != boundAttempt {
			return "", false, false
		}
	}
	return key[slash+1:], true, true
}

type daprTaskBlobMinter struct {
	cpProvider func() daprclient.Client
	fence      *assignmentEpochFence
	runID      string
	nodeAddr   string
	epoch      uint64
}

func (m *daprTaskBlobMinter) MintGetURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.mint(ctx, key, http.MethodGet, "", 0)
}

func (m *daprTaskBlobMinter) MintHeadURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.mint(ctx, key, http.MethodHead, "", 0)
}

func (m *daprTaskBlobMinter) MintPutURL(ctx context.Context, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	return m.mint(ctx, key, http.MethodPut, sha256Hex, sizeBytes)
}

func (m *daprTaskBlobMinter) mint(ctx context.Context, key, method, sha256Hex string, sizeBytes int64) (got blob.PresignedURL, err error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if err := validateTaskBlobRequest(key, method, sha256Hex, sizeBytes); err != nil {
		return blob.PresignedURL{}, err
	}
	if err := m.fence.check(m.runID, m.nodeAddr, m.epoch); err != nil {
		return blob.PresignedURL{}, err
	}
	if m.cpProvider == nil {
		return blob.PresignedURL{}, errors.New("no control plane configured for task blob minting")
	}
	defer func() {
		if recover() != nil {
			got = blob.PresignedURL{}
			err = errors.New("control plane unavailable for task blob minting")
		}
	}()
	client := m.cpProvider()
	if client == nil {
		return blob.PresignedURL{}, errors.New("control plane unavailable for task blob minting")
	}
	cp, cpErr := runpkg.NewRemoteNodeControlPlaneForNode(client, m.runID, m.nodeAddr, m.epoch)
	if cpErr != nil {
		return blob.PresignedURL{}, cpErr
	}
	return cp.MintScopedBlobURL(ctx, runpkg.MintScopedBlobURLReq{
		Epoch:     m.epoch,
		Method:    method,
		Key:       key,
		SHA256:    sha256Hex,
		SizeBytes: sizeBytes,
	})
}

func checkpointObjectEpoch(name string) (uint64, bool) {
	match := checkpointObjectRe.FindStringSubmatch(name)
	if len(match) != 3 {
		return 0, false
	}
	epoch, err := strconv.ParseUint(match[2], 10, 64)
	if err != nil || epoch == 0 {
		return 0, false
	}
	return epoch, true
}

func isArtifactObjectName(name string) bool {
	return name != "" && !strings.Contains(name, "/") && strings.HasSuffix(name, ".zip")
}

func sanitizeRunSegment(runID string) string {
	var b strings.Builder
	for _, r := range runID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

func sanitizeNodeSegment(nodeAddr string) string {
	var b strings.Builder
	for _, r := range nodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
			b.WriteByte('_')
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	sum := sha256.Sum256([]byte(nodeAddr))
	return prefix + "_" + hex.EncodeToString(sum[:4])
}
