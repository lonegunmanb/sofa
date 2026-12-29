package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	defaultExternalHostHelperPrepareTimeout = 10 * time.Second
	defaultExternalHostHelperCleanupTimeout = 5 * time.Second
	externalHostHelperMaxCaptureBytes       = 64 * 1024
	externalHostHelperTerminateGrace        = 5 * time.Second
	externalHostHelperMinRedactionPrefix    = 8
)

var (
	externalHostHelperNamePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}\z`)
	errExternalHostHelperResponseTooBig = errors.New("external host helper response exceeds 64 KiB limit")
	errExternalHostHelperNoResponse     = errors.New("external host helper exited without a response")
)

type helperLaunchStage string

const (
	helperLaunchStageContainment helperLaunchStage = "containment"
	helperLaunchStageAttach      helperLaunchStage = "attach"
	helperLaunchStageResume      helperLaunchStage = "resume"
)

var helperLaunchFailureHook func(helperLaunchStage) error

func helperLaunchFailure(stage helperLaunchStage) error {
	if helperLaunchFailureHook == nil {
		return nil
	}
	switch stage {
	case helperLaunchStageContainment, helperLaunchStageAttach, helperLaunchStageResume:
		return helperLaunchFailureHook(stage)
	default:
		return nil
	}
}

// ExternalHostHelper configures an operator-trusted helper executable. Zero
// timeouts select the protocol defaults (10 seconds to prepare, 5 to clean up).
type ExternalHostHelper struct {
	Binary         string
	PrepareTimeout time.Duration
	CleanupTimeout time.Duration
}

var _ HostHelper = (*ExternalHostHelper)(nil)

type externalHostHelperRequest struct {
	Helper      string            `json:"helper"`
	SecretName  string            `json:"secret_name"`
	SecretScope string            `json:"secret_scope"`
	Secret      string            `json:"secret"`
	Parameters  map[string]string `json:"parameters"`
}

type externalHostHelperResponse struct {
	Env   []string `json:"env"`
	Error string   `json:"error"`
}

type helperResponseRead struct {
	line []byte
	err  error
}

type helperProcess struct {
	handle     *helperProcessHandle
	tree       *helperProcessTree
	stdin      *os.File
	stdout     *os.File
	stderr     *os.File
	capture    io.Writer
	stderrData func() []byte
	truncated  func() bool
	respCh     chan helperResponseRead
	writeCh    chan error
	waitDone   chan struct{}
	stdoutDone chan struct{}
	stderrDone chan struct{}
	waitErr    error
}

// Prepare starts the configured helper with the fixed `host-helper <name>`
// invocation, sends the request over stdin, and keeps the process alive until
// the returned cleanup closes stdin and reaps the whole process tree.
func (h *ExternalHostHelper) Prepare(
	ctx context.Context,
	req executor.HostHelperRequest,
	secret string,
) (executor.HostHelperResult, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	if err := validateExternalHostHelper(h, req.Helper); err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	proc, err := h.startExternalHostHelperProcess(req, secret)
	if err != nil {
		return executor.HostHelperResult{}, nil, err
	}
	line, err := proc.awaitResponse(ctx, h.prepareTimeout(), secret)
	if err != nil {
		proc.terminate()
		return executor.HostHelperResult{}, nil, proc.formatPrepareError(err, secret)
	}
	result, err := parseExternalHostHelperResponse(line, secret)
	if err != nil {
		proc.terminate()
		return executor.HostHelperResult{}, nil, err
	}
	cleanupTimeout := h.cleanupTimeout()
	var once sync.Once
	cleanup := func() {
		once.Do(func() { proc.cleanup(cleanupTimeout) })
	}
	return result, cleanup, nil
}

func validateExternalHostHelper(h *ExternalHostHelper, name string) error {
	if h == nil || strings.TrimSpace(h.Binary) == "" {
		return errors.New("external host helper: binary is required")
	}
	if !externalHostHelperNamePattern.MatchString(name) {
		return errors.New("external host helper: invalid helper name")
	}
	return nil
}

func (h *ExternalHostHelper) prepareTimeout() time.Duration {
	if h != nil && h.PrepareTimeout > 0 {
		return h.PrepareTimeout
	}
	return defaultExternalHostHelperPrepareTimeout
}

func (h *ExternalHostHelper) cleanupTimeout() time.Duration {
	if h != nil && h.CleanupTimeout > 0 {
		return h.CleanupTimeout
	}
	return defaultExternalHostHelperCleanupTimeout
}

func (h *ExternalHostHelper) startExternalHostHelperProcess(
	req executor.HostHelperRequest,
	secret string,
) (*helperProcess, error) {
	request := externalHostHelperRequest{
		Helper:      req.Helper,
		SecretName:  req.SecretName,
		SecretScope: req.SecretScope,
		Secret:      secret,
		Parameters:  req.Parameters,
	}
	//nolint:gosec // G117: the stdin protocol intentionally carries the request secret; argv and env never do.
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, errors.New("external host helper: encode request")
	}
	payload = append(payload, '\n')
	stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW, err := externalHostHelperPipes()
	if err != nil {
		return nil, err
	}
	handle, err := startContainedHelperProcess(
		h.Binary,
		[]string{"host-helper", req.Helper},
		stdinR,
		stdoutW,
		stderrW,
		externalHostHelperChildEnv(secret),
	)
	if err != nil {
		closeExternalHostHelperFiles(stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW)
		return nil, fmt.Errorf("external host helper: start: %s", redactHelperSecret(err.Error(), secret))
	}
	closeExternalHostHelperFiles(stdinR, stdoutW, stderrW)
	capture, stderrData := h.newStderrCapture()
	var truncated func() bool
	if capped, ok := capture.(*cappedBuffer); ok {
		truncated = capped.wasTruncated
	}
	proc := &helperProcess{
		handle:     handle,
		tree:       handle.Tree(),
		stdin:      stdinW,
		stdout:     stdoutR,
		stderr:     stderrR,
		capture:    capture,
		stderrData: stderrData,
		truncated:  truncated,
		respCh:     make(chan helperResponseRead, 1),
		writeCh:    make(chan error, 1),
		waitDone:   make(chan struct{}),
		stdoutDone: make(chan struct{}),
		stderrDone: make(chan struct{}),
	}
	proc.startIO(payload)
	return proc, nil
}

func externalHostHelperPipes() (*os.File, *os.File, *os.File, *os.File, *os.File, *os.File, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("external host helper: create stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		closeExternalHostHelperFiles(stdinR, stdinW)
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("external host helper: create stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		closeExternalHostHelperFiles(stdinR, stdinW, stdoutR, stdoutW)
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("external host helper: create stderr pipe: %w", err)
	}
	return stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW, nil
}

func closeExternalHostHelperFiles(files ...*os.File) {
	for _, file := range files {
		if file != nil {
			_ = file.Close()
		}
	}
}

func externalHostHelperChildEnv(secret string) []string {
	env := os.Environ()
	if secret == "" {
		return env
	}
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.Contains(entry, secret) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func (p *helperProcess) startIO(payload []byte) {
	go func() {
		p.waitErr = p.handle.Wait()
		close(p.waitDone)
	}()
	go func() {
		defer close(p.stderrDone)
		_, _ = io.Copy(p.capture, p.stderr)
	}()
	go func() {
		defer close(p.stdoutDone)
		reader := bufio.NewReaderSize(p.stdout, 4096)
		line, err := readHelperResponseLine(reader)
		p.respCh <- helperResponseRead{line: line, err: err}
		if err == nil {
			_, _ = io.Copy(io.Discard, reader)
		}
	}()
	go func() {
		_, err := p.stdin.Write(payload)
		p.writeCh <- err
	}()
}

func (p *helperProcess) awaitResponse(
	ctx context.Context,
	timeout time.Duration,
	secret string,
) ([]byte, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	writeCh := p.writeCh
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("external host helper prepare timed out after %s", timeout)
		case err := <-writeCh:
			writeCh = nil
			if err != nil {
				return nil, fmt.Errorf("external host helper: write request: %s", redactHelperSecret(err.Error(), secret))
			}
		case resp := <-p.respCh:
			if resp.err != nil {
				return nil, resp.err
			}
			return resp.line, nil
		}
	}
}

func (p *helperProcess) formatPrepareError(err error, secret string) error {
	if !errors.Is(err, errExternalHostHelperNoResponse) {
		return err
	}
	var waitErr error
	select {
	case <-p.waitDone:
		waitErr = p.waitErr
	default:
	}
	stderr := p.redactedStderr(secret)
	switch {
	case stderr != "" && waitErr != nil:
		return fmt.Errorf("external host helper exited without a response (%w): %s", waitErr, stderr)
	case stderr != "":
		return fmt.Errorf("external host helper exited without a response: %s", stderr)
	case waitErr != nil:
		return fmt.Errorf("external host helper exited without a response: %w", waitErr)
	default:
		return errExternalHostHelperNoResponse
	}
}

func (p *helperProcess) redactedStderr(secret string) string {
	raw := p.stderrData()
	if len(raw) == 0 {
		return ""
	}
	text := string(raw)
	if p.truncated != nil && p.truncated() {
		text += "...[truncated]"
	}
	return redactHelperSecret(text, secret)
}

func (p *helperProcess) terminate() {
	if p == nil {
		return
	}
	_ = p.stdin.Close()
	p.tree.kill()
	p.waitForExit(externalHostHelperTerminateGrace)
	p.closePipesAndWait()
	p.tree.close()
	if p.handle != nil {
		p.handle.Close()
	}
}

func (p *helperProcess) cleanup(timeout time.Duration) {
	if p == nil {
		return
	}
	_ = p.stdin.Close()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.waitDone:
	case <-timer.C:
	}
	p.tree.kill()
	p.waitForExit(externalHostHelperTerminateGrace)
	p.closePipesAndWait()
	p.tree.close()
	if p.handle != nil {
		p.handle.Close()
	}
}

func (p *helperProcess) waitForExit(grace time.Duration) {
	select {
	case <-p.waitDone:
	case <-time.After(grace):
		if p.handle != nil {
			_ = p.handle.Kill()
		}
		<-p.waitDone
	}
}

func (p *helperProcess) closePipesAndWait() {
	closeExternalHostHelperFiles(p.stdout, p.stderr)
	<-p.stdoutDone
	<-p.stderrDone
}

func readHelperResponseLine(reader *bufio.Reader) ([]byte, error) {
	var out []byte
	chunk := make([]byte, 4096)
	for {
		if len(out) >= externalHostHelperMaxCaptureBytes {
			return nil, errExternalHostHelperResponseTooBig
		}
		n, err := reader.Read(chunk)
		if n > 0 {
			if index := bytes.IndexByte(chunk[:n], '\n'); index >= 0 {
				if len(out)+index >= externalHostHelperMaxCaptureBytes {
					return nil, errExternalHostHelperResponseTooBig
				}
				return append(out, chunk[:index]...), nil
			}
			if len(out)+n > externalHostHelperMaxCaptureBytes {
				return nil, errExternalHostHelperResponseTooBig
			}
			out = append(out, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errExternalHostHelperNoResponse
			}
			return nil, fmt.Errorf("%w: %w", errExternalHostHelperNoResponse, err)
		}
	}
}

func parseExternalHostHelperResponse(line []byte, secret string) (executor.HostHelperResult, error) {
	var response *externalHostHelperResponse
	if err := json.Unmarshal(line, &response); err != nil || response == nil {
		return executor.HostHelperResult{}, errors.New("external host helper returned malformed JSON response")
	}
	if strings.TrimSpace(response.Error) != "" {
		return executor.HostHelperResult{}, fmt.Errorf("external host helper: %s", redactHelperSecret(response.Error, secret))
	}
	env, err := validateExternalHostHelperEnv(response.Env, secret)
	if err != nil {
		return executor.HostHelperResult{}, fmt.Errorf("external host helper: %s", redactHelperSecret(err.Error(), secret))
	}
	return executor.HostHelperResult{Env: env}, nil
}

func validateExternalHostHelperEnv(env []string, secret string) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	validated := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.ContainsRune(entry, '\x00') {
			return nil, errors.New("environment entry contains a NUL byte")
		}
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return nil, errors.New("environment entry must use KEY=VALUE form")
		}
		if forbiddenExternalHostHelperEnvKey(strings.ToUpper(key)) {
			return nil, errors.New("environment entry overrides a protected host variable")
		}
		if secret != "" && strings.Contains(entry, secret) {
			return nil, errors.New("environment entry contains the request secret")
		}
		validated = append(validated, entry)
	}
	return validated, nil
}

func forbiddenExternalHostHelperEnvKey(upperKey string) bool {
	switch upperKey {
	case "LD_PRELOAD", "LD_LIBRARY_PATH", "PATH", "IFS", "BASH_ENV":
		return true
	}
	return strings.HasPrefix(upperKey, "DYLD_")
}

func redactHelperSecret(text, secret string) string {
	if secret == "" || text == "" {
		return text
	}
	text = strings.ReplaceAll(text, secret, "[REDACTED]")
	if encoded, err := json.Marshal(secret); err == nil {
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != secret {
			text = strings.ReplaceAll(text, escaped, "[REDACTED]")
		}
	}
	if len(secret) < externalHostHelperMinRedactionPrefix {
		return text
	}
	for length := len(secret); length >= externalHostHelperMinRedactionPrefix; length-- {
		prefix := secret[:length]
		if strings.Contains(text, prefix) {
			text = strings.ReplaceAll(text, prefix, "[REDACTED]")
			break
		}
	}
	return text
}

// newStderrCapture exposes the same capped raw stderr capture used by Prepare.
func (*ExternalHostHelper) newStderrCapture() (io.Writer, func() []byte) {
	capture := newCappedBuffer(externalHostHelperMaxCaptureBytes)
	return capture, capture.bytes
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       []byte
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	remaining := b.limit - len(b.buf)
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	take := len(p)
	if take > remaining {
		take = remaining
		b.truncated = true
	}
	b.buf = append(b.buf, p[:take]...)
	return len(p), nil
}

func (b *cappedBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}

func (b *cappedBuffer) wasTruncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}
