package minimaldomain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/server"
)

const (
	miniTestRunID   = "run-mini-research-192"
	miniBoardText   = "Please mention the scheduler design note."
	miniTestTimeout = 45 * time.Second
)

// TestMinimalDomainEndToEnd is the slice-192 acceptance test. It drives one real .miniplan archive
// through the whole nib substrate using only local/in-memory collaborators: registry slot dispatch,
// a custom NodeExecutor, an ask-human decision answered over REST, a board interjection, cooperative
// pause/resume, a blob checkpoint, artifact publication and a terminal SUCCEEDED run.
func TestMinimalDomainEndToEnd(t *testing.T) {
	root := t.TempDir()
	rt, err := newMiniRuntime(root, miniTestRunID, "research.brief.daily")
	if err != nil {
		t.Fatalf("assemble minimal runtime: %v", err)
	}
	defer rt.Close()

	archivePath, nodeAddr, err := writeMiniPlanArchive(root, []byte(MiniPlan))
	if err != nil {
		t.Fatalf("build .miniplan archive: %v", err)
	}
	if nodeAddr != "research.brief.daily" {
		t.Fatalf("unexpected node address %q", nodeAddr)
	}

	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		Backend:    rt.Backend,
		BlobStore:  rt.Store,
	})
	if err != nil {
		t.Fatalf("build nib server: %v", err)
	}
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	createURL := fmt.Sprintf("%s/api/v1/runs?run_id=%s", ts.URL, url.QueryEscape(miniTestRunID))
	resp := mustRequest(t, client, http.MethodPost, createURL, "application/octet-stream", archive)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create run: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	_ = readBody(t, resp)

	// Epoch 1 asks the human. The started signal is buffered, so reading it after the upload is safe.
	waitEpoch(t, rt.Executor.started, 1)
	waitRunStatus(t, client, ts.URL, miniTestRunID, "WAITING_HUMAN")

	cards := waitPendingCards(t, client, ts.URL, miniTestRunID)
	if len(cards) != 1 {
		t.Fatalf("expected exactly one pending decision card, got %d: %+v", len(cards), cards)
	}
	card := cards[0]
	if card.NodeAddr != nodeAddr {
		t.Fatalf("card node_addr = %q, want %q", card.NodeAddr, nodeAddr)
	}
	if card.Kind != "request_decision" {
		t.Fatalf("card kind = %q, want request_decision", card.Kind)
	}
	if card.Question == "" || !strings.Contains(card.Context, "distributed actors") {
		t.Fatalf("card lost its question/context: %+v", card)
	}

	answerBody, _ := json.Marshal(map[string]any{
		"run_id":          miniTestRunID,
		"node_addr":       card.NodeAddr,
		"selected_option": "approve",
	})
	answerURL := fmt.Sprintf("%s/api/v1/decisions/%s/respond", ts.URL, url.PathEscape(card.CardID))
	resp = mustRequest(t, client, http.MethodPost, answerURL, "application/json", answerBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("respond decision: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	_ = readBody(t, resp)

	// The human answer opens epoch 2. Wait until that attempt is live before posting chat or pausing.
	waitEpoch(t, rt.Executor.started, 2)

	boardBody, _ := json.Marshal(map[string]string{"message": miniBoardText})
	boardURL := fmt.Sprintf("%s/api/v1/runs/%s/nodes/%s/messages", ts.URL, url.PathEscape(miniTestRunID), url.PathEscape(nodeAddr))
	resp = mustRequest(t, client, http.MethodPost, boardURL, "application/json", boardBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post board message: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	_ = readBody(t, resp)
	waitDrained(t, rt.Executor.drained, miniBoardText)

	pauseBody, _ := json.Marshal(map[string]any{"grace_seconds": 10})
	pauseURL := fmt.Sprintf("%s/api/v1/runs/%s/pause", ts.URL, url.PathEscape(miniTestRunID))
	resp = mustRequest(t, client, http.MethodPost, pauseURL, "application/json", pauseBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause run: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	_ = readBody(t, resp)
	waitRunStatus(t, client, ts.URL, miniTestRunID, "PAUSED")

	resumeURL := fmt.Sprintf("%s/api/v1/runs/%s/resume", ts.URL, url.PathEscape(miniTestRunID))
	resp = mustRequest(t, client, http.MethodPost, resumeURL, "application/json", []byte("{}"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume run: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	_ = readBody(t, resp)

	detail := waitRunStatus(t, client, ts.URL, miniTestRunID, "SUCCEEDED")
	if detail.ErrorMessage != "" {
		t.Fatalf("succeeded run carries an error: %s", detail.ErrorMessage)
	}

	var summary *nodeSummary
	for i := range detail.Nodes {
		if detail.Nodes[i].CanonicalAddress == nodeAddr || detail.Nodes[i].Address == nodeAddr {
			summary = &detail.Nodes[i]
			break
		}
	}
	if summary == nil {
		t.Fatalf("node %q missing from run snapshot: %+v", nodeAddr, detail.Nodes)
	}
	if summary.Status != "SUCCEEDED" {
		t.Fatalf("node status = %q, want SUCCEEDED", summary.Status)
	}
	if summary.CommitSHA != miniCommitSHA {
		t.Fatalf("node commit_sha = %q, want %q", summary.CommitSHA, miniCommitSHA)
	}
	if summary.WorkBranch == "" {
		t.Fatalf("node work_branch is empty")
	}
	if len(summary.Artifacts) == 0 {
		t.Fatalf("node published no artifacts: %+v", summary)
	}

	out, ok := detail.Outputs[miniOutputName]
	if !ok {
		t.Fatalf("run snapshot is missing output %q: %+v", miniOutputName, detail.Outputs)
	}
	if out.Value != miniOutputValue {
		t.Fatalf("output %q = %#v, want %q", miniOutputName, out.Value, miniOutputValue)
	}

	art := summary.Artifacts[0]
	contentURL := fmt.Sprintf("%s/api/v1/runs/%s/artifacts/%s/content", ts.URL, url.PathEscape(miniTestRunID), url.PathEscape(art.ID))
	resp = mustRequest(t, client, http.MethodGet, contentURL, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("artifact content: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	body := readBody(t, resp)
	for _, want := range []string{"# Mini research brief", "topic: distributed actors"} {
		if !strings.Contains(body, want) {
			t.Fatalf("artifact body missing %q:\n%s", want, body)
		}
	}
}

// TestExampleImportsNoSofaInternals is the slice-192 import firewall. It scans every Go file in the
// minimal-domain package, including this test, for the three forbidden sofa trees. The needles are
// assembled at runtime so this file does not match itself.
func TestExampleImportsNoSofaInternals(t *testing.T) {
	forbidden := []string{
		"github.com/lonegunmanb/sofa/" + "internal/",
		"github.com/lonegunmanb/sofa/" + "cmd/",
		"github.com/lonegunmanb/sofa/" + "tools/",
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read example directory: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		path := filepath.Join(".", entry.Name())
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(body)
		for _, needle := range forbidden {
			if strings.Contains(text, needle) {
				t.Errorf("%s imports forbidden package prefix %q", path, needle)
			}
		}
	}
}

type nodeSummary struct {
	Address          string `json:"address"`
	CanonicalAddress string `json:"canonical_address"`
	Status           string `json:"status"`
	WorkBranch       string `json:"work_branch"`
	CommitSHA        string `json:"commit_sha"`
	Artifacts        []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		BlobKey string `json:"blob_key"`
		SHA256  string `json:"sha256"`
	} `json:"artifacts"`
}

type runDetail struct {
	RunID        string        `json:"run_id"`
	Status       string        `json:"status"`
	ErrorMessage string        `json:"error_message"`
	Nodes        []nodeSummary `json:"nodes"`
	Outputs      map[string]struct {
		Name  string `json:"name"`
		Value any    `json:"value"`
	} `json:"outputs"`
}

type decisionCard struct {
	CardID      string   `json:"card_id"`
	NodeAddr    string   `json:"node_addr"`
	Kind        string   `json:"kind"`
	Status      string   `json:"status"`
	Question    string   `json:"question"`
	Context     string   `json:"context"`
	Options     []string `json:"options"`
	Epoch       uint64   `json:"epoch"`
	Recommended string   `json:"recommended"`
}

func waitEpoch(t *testing.T, ch <-chan uint64, want uint64) {
	t.Helper()
	deadline := time.After(miniTestTimeout)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for executor epoch %d", want)
		}
	}
}

func waitDrained(t *testing.T, ch <-chan []string, want string) {
	t.Helper()
	deadline := time.After(miniTestTimeout)
	for {
		select {
		case item := <-ch:
			if len(item) == 2 && strings.Contains(item[1], want) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for interjection %q to be drained", want)
		}
	}
}

func waitPendingCards(t *testing.T, client *http.Client, baseURL, runID string) []decisionCard {
	t.Helper()
	deadline := time.Now().Add(miniTestTimeout)
	var last string
	for time.Now().Before(deadline) {
		listURL := fmt.Sprintf("%s/api/v1/decisions?run_id=%s&status=PENDING", baseURL, url.QueryEscape(runID))
		resp := mustRequest(t, client, http.MethodGet, listURL, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list decisions: status %d body %s", resp.StatusCode, readBody(t, resp))
		}
		body := readBody(t, resp)
		last = body
		var payload struct {
			Decisions []decisionCard `json:"decisions"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatalf("decode decisions: %v\n%s", err, body)
		}
		if len(payload.Decisions) > 0 {
			return payload.Decisions
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for a pending decision card; last body: %s", last)
	return nil
}

func waitRunStatus(t *testing.T, client *http.Client, baseURL, runID, want string) runDetail {
	t.Helper()
	deadline := time.Now().Add(miniTestTimeout)
	var last runDetail
	for time.Now().Before(deadline) {
		detail := getRunDetail(t, client, baseURL, runID)
		last = detail
		if detail.Status == want {
			return detail
		}
		if detail.Status == "FAILED" || detail.Status == "DELETED" {
			t.Fatalf("run reached %s while waiting for %s: %s", detail.Status, want, detail.ErrorMessage)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for run status %s; last saw %s (%s)", want, last.Status, last.ErrorMessage)
	return last
}

func getRunDetail(t *testing.T, client *http.Client, baseURL, runID string) runDetail {
	t.Helper()
	getURL := fmt.Sprintf("%s/api/v1/runs/%s?fresh=true", baseURL, url.PathEscape(runID))
	resp := mustRequest(t, client, http.MethodGet, getURL, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get run: status %d body %s", resp.StatusCode, readBody(t, resp))
	}
	body := readBody(t, resp)
	var detail runDetail
	if err := json.Unmarshal([]byte(body), &detail); err != nil {
		t.Fatalf("decode run detail: %v\n%s", err, body)
	}
	return detail
}

func mustRequest(t *testing.T, client *http.Client, method, target, contentType string, body []byte) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, target, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(data)
}
