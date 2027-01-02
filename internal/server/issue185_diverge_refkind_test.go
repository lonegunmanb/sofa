package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/require"
)

const issue185DivergeReport = "force-accepted upstream report\n"

// Probe 1: DeleteRun follows HTTP diverge in the same repository and blob store.
// Probe 2: source and child use the same artifact ID and branch node names.
// Probe 3: inspect StartRun seeds and independently read the remote refs and stored ZIP.
// Probe 4: N/A (the regression is about ownership after successful diverge).
// Probe 5: production HTTP handler, production RunActor deletion, and local blob I/O.
func TestIssue185DivergeFromForceAcceptedUpstreamAdversarial(t *testing.T) {
	ctx := context.Background()
	remote := &issue185DivergeRemote{refs: make(map[git.BranchTarget]string)}
	backend := &issue185DivergeBackend{}
	srv, memory, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		backend.memBackend = cfg.Backend.(*memBackend)
		cfg.Backend, cfg.BranchAnchorer = backend, remote
	})
	planKey, source := seedIssue185Diverge(t, memory, store, remote, backend)
	url := "/api/v1/runs/" + divergeSourceRunID
	response := issue185DivergeHTTP(srv, http.MethodPost, url+"/nodes/worker.impl/diverge", `{"base_mode":"base"}`)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	var child run.DivergeRunResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &child))
	require.Equal(t, divergeSourceRunID, child.ParentRunID)
	require.NotEmpty(t, child.RunID)
	require.NotEqual(t, divergeSourceRunID, child.RunID)
	require.Len(t, memory.startCalls, 1)
	start := memory.startCalls[0]
	require.Equal(t, child.RunID, start.RunID)
	require.Contains(t, start.SeededNodes, "worker.plan")
	issue185CheckDivergeAnchors(t, child.RunID, start.SeededLedgerEntries, remote)

	deleted := issue185DivergeHTTP(srv, http.MethodDelete, url+"?no_wait=false", "")
	require.Equal(t, http.StatusOK, deleted.Code, deleted.Body.String())
	var deletion run.DeleteRunResp
	require.NoError(t, json.Unmarshal(deleted.Body.Bytes(), &deletion))
	require.True(t, deletion.Deleted, deletion.ErrorMessage)
	_, err := store.Stat(ctx, planKey)
	require.ErrorIs(t, err, blob.ErrNotFound)
	require.Empty(t, remote.tip(git.BaseBranchName(divergeSourceRunID, "worker.impl")))
	require.Empty(t, remote.tip(git.WorkBranchName(divergeSourceRunID, "worker.plan")))
	issue185CheckDivergeAnchors(t, child.RunID, start.SeededLedgerEntries, remote)
	_, err = store.Stat(ctx, source.BlobKey)
	require.ErrorIs(t, err, blob.ErrNotFound, "DeleteRun must reclaim the source attempt-scoped artifact")

	t.Run("scoped_artifact_survives_delete", func(t *testing.T) {
		issue185CheckDivergeArtifact(t, store, start, source)
	})
	childKey := start.SeededArtifacts[source.ID].BlobKey
	require.NotEmpty(t, childKey)
	_, err = store.Stat(ctx, childKey)
	require.NoError(t, err)
	issue185DeleteChildRun(t, store, remote, start)
	_, err = store.Stat(ctx, childKey)
	require.ErrorIs(t, err, blob.ErrNotFound, "deleting the child must reclaim its copied scoped ZIP")
}

func issue185DeleteChildRun(t *testing.T, store blob.Store, remote *issue185DivergeRemote, start run.StartRunReq) *run.DeleteRunResp {
	t.Helper()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	require.NoError(t, sm.Set(ctx, "run_actor_v1", map[string]any{
		"run_id": start.RunID, "namespace": start.Namespace, "status": run.RunStatusRunning,
		"plan_blob_key": start.PlanBlobKey, "plan_sha256": start.PlanSHA256,
		"ledger":              git.LedgerSnapshot{Entries: start.SeededLedgerEntries},
		"published_artifacts": start.SeededArtifacts,
	}))
	require.NoError(t, sm.Save(ctx))
	actor := run.NewRunActor(run.RunOptions{BlobStore: store, GitAdapter: remote, BundleCacheRoot: t.TempDir()})
	actor.SetID(start.RunID)
	actor.SetStateManager(sm)
	resp, err := actor.DeleteRun(ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Deleted, resp.ErrorMessage)
	return resp
}

func issue185CheckDivergeAnchors(t *testing.T, childID string, ledger []git.BranchEntry, remote *issue185DivergeRemote) {
	t.Helper()
	for _, want := range []struct {
		branch, owner, sha string
		kind               run.RefKind
	}{
		{git.BaseBranchName(childID, "worker.impl"), "worker.impl", divergePlanSHA, run.RefKindBase},
		{git.WorkBranchName(childID, "worker.impl"), "worker.impl", divergePlanSHA, run.RefKindWork},
		{git.WorkBranchName(childID, "worker.plan"), "worker.plan", divergeImplSHA, run.RefKindWork},
	} {
		require.Contains(t, ledger, git.BranchEntry{
			RepoURL: divergeRepoURL, Branch: want.branch, BaseSHA: want.sha,
			Kind: want.kind, OwnerNode: want.owner, Epoch: 1, Registered: true,
		})
		require.Equal(t, want.sha, remote.tip(want.branch), "anchor %s", want.branch)
	}
}

func issue185CheckDivergeArtifact(t *testing.T, store blob.Store, start run.StartRunReq, source artifact.PublishedArtifact) {
	t.Helper()
	seeded := start.SeededNodes["worker.plan"].Artifacts
	require.Len(t, seeded, 1)
	if _, copied := start.SeededArtifacts[source.ID]; !copied {
		require.Equal(t, source.BlobKey, seeded[0].BlobKey, "current clone silently leaves a source-owned reference in its seed")
	}
	wantKey := fmt.Sprintf("g2-a3/runs/%s/artifacts/%s.zip", start.RunID, source.ID)
	copied, ok := start.SeededArtifacts[source.ID]
	require.True(t, ok, "the cloned run requires its own artifact index entry")
	require.Equal(t, wantKey, copied.BlobKey)
	require.Equal(t, copied, seeded[0])
	require.Equal(t, source.SHA256, copied.SHA256)
	imports := t.TempDir()
	require.NoError(t, artifact.NewService(store, artifact.ServiceOptions{}).StageImports(context.Background(), imports, []artifact.ImportRequest{{
		Name: "report", RelPath: "report.txt", Sources: []artifact.ImportSource{{Artifact: copied}},
	}}))
	contents, err := os.ReadFile(filepath.Join(imports, "report.txt"))
	require.NoError(t, err)
	require.Equal(t, issue185DivergeReport, string(contents))
}

func issue185DivergeHTTP(s *server.Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.PublicHandler().ServeHTTP(response, req)
	return response
}

func seedIssue185Diverge(t *testing.T, memory *memBackend, store *countingBlobStore, remote *issue185DivergeRemote, backend *issue185DivergeBackend) (string, artifact.PublishedArtifact) {
	t.Helper()
	ctx := context.Background()
	planKey := seedDivergeSourceRun(t, store, memory, buildTestSofaplanBytes(t, divergeServerPlan))
	staging := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(staging, "report.txt"), []byte(issue185DivergeReport), 0o600))
	published, err := artifact.NewService(store, artifact.ServiceOptions{}).Publish(ctx, divergeSourceRunID, staging, []artifact.Artifact{{
		Name: "report", Type: "file", Path: "report.txt",
	}})
	require.NoError(t, err)
	require.Len(t, published, 1)
	source := published[0]
	raw, _, err := store.Get(ctx, source.BlobKey, source.SHA256)
	require.NoError(t, err)
	scoped := "g2-a3/" + source.BlobKey
	_, putErr := store.Put(ctx, scoped, raw, source.SHA256)
	closeErr := raw.Close()
	require.NoError(t, putErr)
	require.NoError(t, closeErr)
	require.NoError(t, store.Delete(ctx, source.BlobKey))
	source.BlobKey = scoped

	memory.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{Value: "fixture"}
	memory.envs[cfgKey(config.ScopeNamespace, "default", "", "GEMINI_API_KEY")] = config.EnvEntry{Value: "fixture"}
	state := memory.runs[divergeSourceRunID]
	state.Nodes[0].ForceAccepted = true
	state.Nodes[0].ForceAcceptCheckpointSeq = 4
	state.Nodes[0].ForceAcceptCheckpointSHA = divergeImplSHA
	state.Nodes[0].CurrentEpoch = 2
	state.Nodes[0].Artifacts = []artifact.PublishedArtifact{source}
	state.Nodes[1].BaseSHA = divergePlanSHA
	state.Ledger = git.LedgerSnapshot{Entries: []git.BranchEntry{
		{RepoURL: divergeRepoURL, Branch: git.WorkBranchName(divergeSourceRunID, "worker.plan"),
			Kind: run.RefKindWork, OwnerNode: "worker.plan", Epoch: 2, BaseSHA: divergeImplSHA, Registered: true},
		{RepoURL: divergeRepoURL, Branch: git.BaseBranchName(divergeSourceRunID, "worker.impl"),
			Kind: run.RefKindBase, OwnerNode: "worker.impl", Epoch: 1, BaseSHA: divergePlanSHA, Registered: true},
	}}
	for _, entry := range state.Ledger.Entries {
		require.NoError(t, remote.AnchorBranchesAtCommits(ctx, entry.RepoURL, []git.BranchAnchorSpec{{TargetBranch: entry.Branch, CommitSHA: entry.BaseSHA}}, git.AuthConfig{}))
	}

	sm := actorrt.NewMemStateManager()
	require.NoError(t, sm.Set(ctx, "run_actor_v1", map[string]any{
		"run_id": divergeSourceRunID, "namespace": "default", "status": run.RunStatusFailed,
		"plan_blob_key": planKey, "plan_sha256": state.PlanSHA256, "ledger": state.Ledger,
	}))
	require.NoError(t, sm.Save(ctx))
	backend.parent = run.NewRunActor(run.RunOptions{BlobStore: store, GitAdapter: remote, BundleCacheRoot: t.TempDir()})
	backend.parent.SetID(divergeSourceRunID)
	backend.parent.SetStateManager(sm)
	return planKey, source
}

type issue185DivergeBackend struct {
	*memBackend
	parent *run.RunActor
}

func (b *issue185DivergeBackend) DeleteRun(ctx context.Context, id string, noWait bool) (*run.DeleteRunResp, error) {
	if id != b.parent.ID() {
		return nil, run.ErrRunNotFound
	}
	return b.parent.DeleteRun(ctx, &run.DeleteRunReq{NoWait: noWait})
}

type issue185DivergeRemote struct {
	git.GitAdapter
	mu   sync.Mutex
	refs map[git.BranchTarget]string
}

func (r *issue185DivergeRemote) AnchorBranchesAtCommits(_ context.Context, repo string, specs []git.BranchAnchorSpec, _ git.AuthConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, spec := range specs {
		r.refs[git.BranchTarget{RepoURL: repo, Branch: spec.TargetBranch}] = spec.CommitSHA
	}
	return nil
}

func (r *issue185DivergeRemote) DeleteRemoteBranch(_ context.Context, repo, branch string, _ git.AuthConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.refs, git.BranchTarget{RepoURL: repo, Branch: branch})
	return nil
}

func (r *issue185DivergeRemote) ListRemoteBranchesWithPrefix(_ context.Context, repo string, prefixes []string, _ git.AuthConfig) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []string
	for ref := range r.refs {
		if ref.RepoURL != repo {
			continue
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(ref.Branch, prefix) {
				result = append(result, ref.Branch)
				break
			}
		}
	}
	return result, nil
}

func (r *issue185DivergeRemote) tip(branch string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refs[git.BranchTarget{RepoURL: divergeRepoURL, Branch: branch}]
}

// QC-002: a diverge rejected by the late global-pause gate must remove every staged
// child-owned attempt-scoped ZIP while leaving the source report readable.
func TestIssue185DivergePauseRejectionReclaimsScopedArtifact(t *testing.T) {
	ctx := context.Background()
	remote := &issue185DivergeRemote{refs: make(map[git.BranchTarget]string)}
	backend := &issue185DivergeBackend{}
	var memory *memBackend
	var pauseStore *issue185PauseOnScopedArtifactStore
	srv, _, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		memory = cfg.Backend.(*memBackend)
		backend.memBackend = memory
		cfg.Backend, cfg.BranchAnchorer = backend, remote
		pauseStore = &issue185PauseOnScopedArtifactStore{Store: cfg.BlobStore}
		cfg.BlobStore = pauseStore
	})
	_, source := seedIssue185Diverge(t, memory, store, remote, backend)
	var pauseErr error
	var pauseOnce sync.Once
	pauseStore.onLanded = func() {
		pauseOnce.Do(func() {
			_, pauseErr = memory.SystemPause(ctx, &run.SystemPauseReq{Immediate: true, Reason: "pause during diverge"})
		})
	}
	url := "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/diverge"
	response := issue185DivergeHTTP(srv, http.MethodPost, url, `{"base_mode":"base"}`)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	require.NoError(t, pauseErr)
	require.Empty(t, memory.startCalls, "rejected diverge must never call StartRun")
	childRunID := pauseStore.childRunID()
	require.NotEmpty(t, childRunID, "the paused copy must have staged a child artifact")
	childKey := fmt.Sprintf("g2-a3/runs/%s/artifacts/%s.zip", childRunID, source.ID)
	_, err := store.Stat(ctx, childKey)
	require.ErrorIs(t, err, blob.ErrNotFound, "pause rejection must reclaim the child scoped ZIP")
	_, err = store.Stat(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", childRunID))
	require.ErrorIs(t, err, blob.ErrNotFound, "pause rejection must reclaim the child plan")
	imports := t.TempDir()
	require.NoError(t, artifact.NewService(store, artifact.ServiceOptions{}).StageImports(ctx, imports, []artifact.ImportRequest{{
		Name: "report", RelPath: "report.txt", Sources: []artifact.ImportSource{{Artifact: source}},
	}}), "source ZIP must remain readable")
	contents, err := os.ReadFile(filepath.Join(imports, "report.txt"))
	require.NoError(t, err)
	require.Equal(t, issue185DivergeReport, string(contents))
}

// QC-002: when a later artifact copy fails after an earlier one landed, the earlier
// child-owned scoped ZIP must still be rolled back without touching source keys.
func TestIssue185DivergePartialCopyFailureReclaimsLandedArtifact(t *testing.T) {
	ctx := context.Background()
	remote := &issue185DivergeRemote{refs: make(map[git.BranchTarget]string)}
	backend := &issue185DivergeBackend{}
	var memory *memBackend
	var failStore *issue185FailSecondArtifactStore
	srv, _, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		memory = cfg.Backend.(*memBackend)
		backend.memBackend = memory
		cfg.Backend, cfg.BranchAnchorer = backend, remote
		failStore = &issue185FailSecondArtifactStore{Store: cfg.BlobStore, firstLanded: make(chan struct{})}
		cfg.BlobStore = failStore
	})
	_, first := seedIssue185Diverge(t, memory, store, remote, backend)
	second := issue185SeedScopedReport(t, store, divergeSourceRunID, "extra", "second report\n")
	memory.runs[divergeSourceRunID].Nodes[0].Artifacts = append(memory.runs[divergeSourceRunID].Nodes[0].Artifacts, second)
	failStore.firstID = first.ID
	failStore.secondID = second.ID

	url := "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/diverge"
	response := issue185DivergeHTTP(srv, http.MethodPost, url, `{"base_mode":"base"}`)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Empty(t, memory.startCalls, "failed copy must never call StartRun")
	firstKey := failStore.landedKey()
	require.NotEmpty(t, firstKey, "the first artifact copy must have landed before the second failed")
	_, err := store.Stat(ctx, firstKey)
	require.ErrorIs(t, err, blob.ErrNotFound, "partial copy failure must reclaim the landed child ZIP")
	for _, source := range []artifact.PublishedArtifact{first, second} {
		_, statErr := store.Stat(ctx, source.BlobKey)
		require.NoError(t, statErr, "source ZIP %s must remain readable", source.BlobKey)
	}
}

func issue185SeedScopedReport(t *testing.T, store blob.Store, runID, name, body string) artifact.PublishedArtifact {
	t.Helper()
	ctx := context.Background()
	staging := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(staging, name+".txt"), []byte(body), 0o600))
	published, err := artifact.NewService(store, artifact.ServiceOptions{}).Publish(ctx, runID, staging, []artifact.Artifact{{
		Name: name, Type: "file", Path: name + ".txt",
	}})
	require.NoError(t, err)
	require.Len(t, published, 1)
	art := published[0]
	raw, _, err := store.Get(ctx, art.BlobKey, art.SHA256)
	require.NoError(t, err)
	scoped := "g2-a3/" + art.BlobKey
	_, putErr := store.Put(ctx, scoped, raw, art.SHA256)
	closeErr := raw.Close()
	require.NoError(t, putErr)
	require.NoError(t, closeErr)
	require.NoError(t, store.Delete(ctx, art.BlobKey))
	art.BlobKey = scoped
	return art
}

func issue185ScopedArtifactChildRunID(key string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(key), "/"), "/")
	if len(parts) < 5 || parts[1] != "runs" || parts[3] != "artifacts" {
		return ""
	}
	if !isIssue185ScopeSegment(parts[0]) {
		return ""
	}
	return parts[2]
}

func isIssue185ScopeSegment(segment string) bool {
	if !strings.HasPrefix(segment, "g") {
		return false
	}
	gen, att, ok := strings.Cut(strings.TrimPrefix(segment, "g"), "-a")
	return ok && gen != "" && att != ""
}

type issue185PauseOnScopedArtifactStore struct {
	blob.Store
	mu       sync.Mutex
	childID  string
	onLanded func()
}

func (s *issue185PauseOnScopedArtifactStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	meta, err := s.Store.Put(ctx, key, r, expectedSHA256)
	if err != nil {
		return meta, err
	}
	if child := issue185ScopedArtifactChildRunID(key); child != "" {
		s.mu.Lock()
		s.childID = child
		onLanded := s.onLanded
		s.mu.Unlock()
		if onLanded != nil {
			onLanded()
		}
	}
	return meta, nil
}

func (s *issue185PauseOnScopedArtifactStore) childRunID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.childID
}

type issue185FailSecondArtifactStore struct {
	blob.Store
	mu          sync.Mutex
	firstID     string
	secondID    string
	firstLanded chan struct{}
	once        sync.Once
	landed      string
}

func (s *issue185FailSecondArtifactStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if issue185ScopedArtifactChildRunID(key) == "" {
		return s.Store.Put(ctx, key, r, expectedSHA256)
	}
	if strings.HasSuffix(key, "/artifacts/"+s.firstID+".zip") {
		meta, err := s.Store.Put(ctx, key, r, expectedSHA256)
		if err != nil {
			return meta, err
		}
		s.mu.Lock()
		s.landed = key
		s.mu.Unlock()
		s.once.Do(func() { close(s.firstLanded) })
		return meta, nil
	}
	if strings.HasSuffix(key, "/artifacts/"+s.secondID+".zip") {
		select {
		case <-s.firstLanded:
		case <-ctx.Done():
			return blob.ObjectMeta{}, ctx.Err()
		}
		return blob.ObjectMeta{}, errors.New("injected second artifact copy failure")
	}
	return s.Store.Put(ctx, key, r, expectedSHA256)
}

func (s *issue185FailSecondArtifactStore) landedKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.landed
}

type issue185SlowAnchor struct {
	*issue185DivergeRemote
	err error
}

func (r *issue185SlowAnchor) AnchorBranchesAtCommits(ctx context.Context, _ string, _ []git.BranchAnchorSpec, _ git.AuthConfig) error {
	<-ctx.Done()
	r.err = ctx.Err()
	return r.err
}

// QC-004: when the detached commit deadline expires during branch anchoring, the pre-admission
// rollback must reclaim every staged child-owned blob using a fresh cleanup context, while the
// source report stays readable and StartRun is never called.
func TestIssue185DivergeExpiredCommitReclaimsStagedArtifacts(t *testing.T) {
	ctx := context.Background()
	remote := &issue185DivergeRemote{refs: make(map[git.BranchTarget]string)}
	anchor := &issue185SlowAnchor{issue185DivergeRemote: remote}
	backend := &issue185DivergeBackend{}
	var tracking *issue185PauseOnScopedArtifactStore
	srv, memory, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		backend.memBackend = cfg.Backend.(*memBackend)
		cfg.Backend, cfg.BranchAnchorer = backend, anchor
		tracking = &issue185PauseOnScopedArtifactStore{Store: cfg.BlobStore}
		cfg.BlobStore = tracking
	})
	_, source := seedIssue185Diverge(t, memory, store, remote, backend)
	synctest.Test(t, func(t *testing.T) {
		path := "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/diverge"
		response := issue185DivergeHTTP(srv, http.MethodPost, path, `{"base_mode":"base"}`)
		require.ErrorIs(t, anchor.err, context.DeadlineExceeded)
		require.NotEqual(t, http.StatusCreated, response.Code)
		require.Empty(t, memory.startCalls, "expired pre-admission diverge must never call StartRun")
		child := tracking.childRunID()
		require.NotEmpty(t, child, "the local store committed the copy before the deadline")
		_, err := store.Stat(ctx, source.BlobKey)
		require.NoError(t, err, "source report must remain readable")
		childKey := strings.Replace(source.BlobKey, "/runs/"+divergeSourceRunID+"/", "/runs/"+child+"/", 1)
		require.NotEqual(t, source.BlobKey, childKey)
		_, err = store.Stat(ctx, childKey)
		require.ErrorIs(t, err, blob.ErrNotFound, "expired pre-admission diverge must remove %s", childKey)
		_, err = store.Stat(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", child))
		require.ErrorIs(t, err, blob.ErrNotFound, "expired pre-admission diverge must remove the child plan")
	})
}

type issue185LostStartReplyBackend struct {
	*issue185DivergeBackend
	store     blob.Store
	committed *run.StartRunResp
	artifact  artifact.PublishedArtifact
	planKey   string
}

func (b *issue185LostStartReplyBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	for _, art := range req.SeededArtifacts {
		if _, err := b.store.Stat(ctx, art.BlobKey); err != nil {
			return nil, err
		}
		b.artifact = art
	}
	b.planKey = req.PlanBlobKey
	resp, err := b.memBackend.StartRun(ctx, req)
	if err != nil || resp == nil || !resp.Accepted {
		return resp, err
	}
	b.committed = resp
	return nil, io.ErrUnexpectedEOF
}

// QC-005: StartRun may commit the child and then lose its reply. The ambiguous error must retain
// the child's plan, secrets and staged scoped report so downstream import still works.
func TestIssue185DivergeLostStartReplyRetainsAdmittedArtifacts(t *testing.T) {
	ctx := context.Background()
	remote := &issue185DivergeRemote{refs: make(map[git.BranchTarget]string)}
	inner := &issue185DivergeBackend{}
	backend := &issue185LostStartReplyBackend{issue185DivergeBackend: inner}
	srv, memory, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		inner.memBackend = cfg.Backend.(*memBackend)
		cfg.Backend, cfg.BranchAnchorer = backend, remote
		backend.store = cfg.BlobStore
	})
	_, source := seedIssue185Diverge(t, memory, store, remote, inner)
	path := "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/diverge"
	response := issue185DivergeHTTP(srv, http.MethodPost, path, `{"base_mode":"base","secrets":{"COPILOT_TOKEN":"diverged-secret"}}`)
	require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
	require.NotNil(t, backend.committed, "the backend accepted the child before losing its reply")
	child, err := memory.GetRunState(ctx, backend.committed.RunID)
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, child.Status)
	require.NotEmpty(t, backend.artifact.BlobKey)
	require.NotEqual(t, source.BlobKey, backend.artifact.BlobKey)
	require.True(t, strings.HasPrefix(backend.artifact.BlobKey, "g2-a3/runs/"+child.RunID+"/artifacts/"),
		"the admitted child must keep its attempt-scoped report key, got %s", backend.artifact.BlobKey)
	_, err = store.Stat(ctx, source.BlobKey)
	require.NoError(t, err, "source report must remain readable")
	_, err = store.Stat(ctx, backend.artifact.BlobKey)
	require.NoError(t, err, "accepted child must retain its required report")
	_, err = store.Stat(ctx, backend.planKey)
	require.NoError(t, err, "accepted child must retain its plan")
	memory.mu.Lock()
	_, secretRetained := memory.secrets[cfgKey(config.ScopeRun, "", child.RunID, "COPILOT_TOKEN")]
	memory.mu.Unlock()
	require.True(t, secretRetained, "ambiguous StartRun must retain the child-scoped secret")
	imports := t.TempDir()
	require.NoError(t, artifact.NewService(store, artifact.ServiceOptions{}).StageImports(ctx, imports, []artifact.ImportRequest{{
		Name: "report", RelPath: "report.txt", Sources: []artifact.ImportSource{{Artifact: backend.artifact}},
	}}))
	contents, err := os.ReadFile(filepath.Join(imports, "report.txt"))
	require.NoError(t, err)
	require.Equal(t, issue185DivergeReport, string(contents))
}

type issue185RejectStartBackend struct {
	*issue185DivergeBackend
	store     blob.Store
	calls     int
	runID     string
	planKey   string
	artifacts []artifact.PublishedArtifact
}

func (b *issue185RejectStartBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.calls++
	b.runID = req.RunID
	b.planKey = req.PlanBlobKey
	for _, art := range req.SeededArtifacts {
		if _, err := b.store.Stat(ctx, art.BlobKey); err != nil {
			return nil, err
		}
		b.artifacts = append(b.artifacts, art)
	}
	return &run.StartRunResp{
		RunID:        req.RunID,
		Accepted:     false,
		ErrorCode:    run.ErrCodeConflict,
		ErrorMessage: "admission rejected before commit",
	}, run.ErrRunConflict
}

// QC-005: an explicit pre-admission rejection authorizes reclaiming the staged child plan, scoped
// ZIP and secret scope while preserving the source report.
func TestIssue185DivergeStartRunRejectionReclaimsStagedArtifacts(t *testing.T) {
	ctx := context.Background()
	remote := &issue185DivergeRemote{refs: make(map[git.BranchTarget]string)}
	inner := &issue185DivergeBackend{}
	backend := &issue185RejectStartBackend{issue185DivergeBackend: inner}
	srv, memory, store, _ := newDivergeTestServer(t, func(cfg *server.Config) {
		inner.memBackend = cfg.Backend.(*memBackend)
		cfg.Backend, cfg.BranchAnchorer = backend, remote
		backend.store = cfg.BlobStore
	})
	_, source := seedIssue185Diverge(t, memory, store, remote, inner)
	path := "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/diverge"
	response := issue185DivergeHTTP(srv, http.MethodPost, path, `{"base_mode":"base","secrets":{"COPILOT_TOKEN":"diverged-secret"}}`)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	var errBody struct {
		Error     string `json:"error"`
		Code      string `json:"code"`
		Retryable bool   `json:"retryable"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &errBody))
	require.NotEmpty(t, errBody.Error)
	require.Equal(t, run.ErrCodeInvalidState, errBody.Code)
	require.False(t, errBody.Retryable)
	require.Equal(t, 1, backend.calls)
	require.NotEmpty(t, backend.runID)
	require.NotEqual(t, divergeSourceRunID, backend.runID)
	require.NotEmpty(t, backend.planKey)
	require.NotEmpty(t, backend.artifacts)
	_, err := store.Stat(ctx, source.BlobKey)
	require.NoError(t, err, "source report must remain readable")
	_, err = store.Stat(ctx, backend.planKey)
	require.ErrorIs(t, err, blob.ErrNotFound, "explicit rejection must reclaim the child plan")
	for _, art := range backend.artifacts {
		require.NotEqual(t, source.BlobKey, art.BlobKey)
		_, err = store.Stat(ctx, art.BlobKey)
		require.ErrorIs(t, err, blob.ErrNotFound, "explicit rejection must reclaim child ZIP %s", art.BlobKey)
	}
	memory.mu.Lock()
	_, secretRetained := memory.secrets[cfgKey(config.ScopeRun, "", backend.runID, "COPILOT_TOKEN")]
	memory.mu.Unlock()
	require.False(t, secretRetained, "explicit rejection must reclaim the child secret scope")
}
