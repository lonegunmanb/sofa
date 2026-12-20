// Package uidemo serves the local UI demo backend.
package uidemo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/webui"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

// Options configures a DemoServer instance.
type Options struct {
	// Addr is the public HTTP/WebSocket listen address (defaults to "127.0.0.1:8080").
	Addr string
	// UIDir optionally serves a built SPA directory from disk (e.g. "web/dist").
	// When empty, the embedded internal/webui.NewHandler() is used.
	UIDir string
	// LiveLogs enables periodic WebSocket log streaming on RUNNING nodes.
	LiveLogs bool
	// LogInterval controls how frequently live log frames are emitted when LiveLogs is true.
	LogInterval time.Duration
}

// DemoServer wraps a real internal/server.Server backed by in-memory demo fixtures.
type DemoServer struct {
	opts    Options
	blobs   *MemBlobStore
	backend *DemoBackend
	workers *DemoWorkers
	srv     *server.Server

	mu       sync.Mutex
	stopCh   chan struct{}
	tickerWG sync.WaitGroup
}

// NewServer constructs a fully seeded DemoServer ready to Start.
func NewServer(opts Options) (*DemoServer, error) {
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:8080"
	}
	if opts.LogInterval <= 0 {
		opts.LogInterval = 1500 * time.Millisecond
	}

	now := func() time.Time { return time.Now().UTC() }
	blobs := NewMemBlobStore()
	backend := NewDemoBackend(blobs, now)
	workers := NewDemoWorkers(now)

	if err := seedAllFixtures(context.Background(), backend, blobs, now()); err != nil {
		return nil, fmt.Errorf("uidemo: seed fixtures: %w", err)
	}

	var uiHandler http.Handler
	if opts.UIDir != "" {
		uiHandler = webui.NewHandlerFromFS(os.DirFS(opts.UIDir))
	} else {
		uiHandler = webui.NewHandler()
	}

	srv, err := server.New(server.Config{
		PublicAddr:       opts.Addr,
		DevMode:          true,
		AllowHostSandbox: true,
		Backend:          backend,
		BlobStore:        blobs,
		Workers:          workers,
		UIHandler:        uiHandler,
		Clock:            now,
	})
	if err != nil {
		return nil, fmt.Errorf("uidemo: create server: %w", err)
	}
	backend.SetPublisher(srv.HandlePubSubEvent)

	return &DemoServer{
		opts:    opts,
		blobs:   blobs,
		backend: backend,
		workers: workers,
		srv:     srv,
	}, nil
}

// Start begins listening on the configured public address and, when enabled, starts the live log ticker.
func (d *DemoServer) Start(ctx context.Context) error {
	if err := d.srv.StartPublic(ctx); err != nil {
		return err
	}
	if d.opts.LiveLogs {
		d.mu.Lock()
		d.stopCh = make(chan struct{})
		stopCh := d.stopCh
		d.tickerWG.Add(1)
		d.mu.Unlock()
		go d.runLiveLogLoop(ctx, stopCh)
	}
	return nil
}

// Stop gracefully shuts down the live log ticker and HTTP/WebSocket server.
func (d *DemoServer) Stop(ctx context.Context) error {
	d.mu.Lock()
	stopCh := d.stopCh
	d.stopCh = nil
	d.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
		d.tickerWG.Wait()
	}
	return d.srv.StopPublic(ctx)
}

// Addr returns the bound listener address after Start (e.g. "127.0.0.1:8080").
func (d *DemoServer) Addr() string {
	return d.srv.PublicAddr()
}

var liveLogSamples = []struct {
	kind     string
	toolName string
	text     string
}{
	{kind: "tool_call", toolName: "read_file", text: "Reading web/src/lib/dagLayout.ts (lines 1-140) to inspect compound folding"},
	{kind: "tool_result", toolName: "read_file", text: "Read 140 lines (4.8 KiB) — COMPOUND_THRESHOLD=6, RANK_GAP_X=96"},
	{kind: "assistant_delta", text: "Verifying edge anchor Y-offset stays pinned at PORT_OFFSET_Y=44 when inline panel expands."},
	{kind: "tool_call", toolName: "run_command", text: "npm --prefix web test -- --run src/components/DagCanvas.spec.ts"},
	{kind: "tool_result", toolName: "run_command", text: "PASS src/components/DagCanvas.spec.ts (18 tests passed in 612ms)"},
	{kind: "assistant_delta", text: "Checkpoint telemetry healthy; token redacted [REDACTED], zero console warnings."},
}

func (d *DemoServer) runLiveLogLoop(ctx context.Context, stopCh <-chan struct{}) {
	defer d.tickerWG.Done()
	ticker := time.NewTicker(d.opts.LogInterval)
	defer ticker.Stop()

	seq := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			targets := d.backend.ActiveRunningTargets()
			if len(targets) == 0 {
				continue
			}
			sample := liveLogSamples[seq%len(liveLogSamples)]
			seq++
			now := time.Now().UTC()
			for _, tgt := range targets {
				ev := runner.LogEvent{
					Timestamp:   now,
					RunID:       tgt.RunID,
					NodeAddr:    tgt.NodeAddr,
					Epoch:       tgt.Epoch,
					ProcessID:   "worker-gpu-h100-01",
					EventID:     fmt.Sprintf("live-%s-%d", tgt.NodeAddr, seq),
					Kind:        sample.kind,
					ToolName:    sample.toolName,
					Text:        fmt.Sprintf("[tick #%d] %s", seq, sample.text),
					SessionRole: "worker",
					Round:       2,
					SessionID:   "sess-demo-live",
					Model:       "claude-sonnet-4",
				}
				raw, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				_ = d.blobs.AppendBytes(runner.NodeLogBlobKey(tgt.RunID, tgt.NodeAddr, tgt.Epoch), append(raw, '\n'))
				_ = d.srv.HandlePubSubEvent(ctx, runner.EventsTopic, raw)
			}
		}
	}
}
