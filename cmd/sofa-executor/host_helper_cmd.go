package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
	githost "github.com/lonegunmanb/sofa/pkg/hosthelper/git"
)

type hostHelperWireRequest struct {
	Helper      string            `json:"helper"`
	SecretName  string            `json:"secret_name"`
	SecretScope string            `json:"secret_scope"`
	Secret      string            `json:"secret"`
	Parameters  map[string]string `json:"parameters"`
}

type hostHelperWireResponse struct {
	Env   []string `json:"env"`
	Error string   `json:"error"`
}

// runHostHelperCommand serves the fixed `sofa-executor host-helper <name>`
// wire protocol. The helper stays alive until stdin reaches EOF or the process
// receives a termination signal, then releases all prepared host resources.
func runHostHelperCommand(ctx context.Context, args []string) error {
	return runHostHelperCommandWithIO(ctx, args, os.Stdin, os.Stdout)
}

func runHostHelperCommandWithIO(
	ctx context.Context,
	args []string,
	stdin io.ReadCloser,
	stdout io.Writer,
) error {
	if len(args) != 1 {
		return errors.New("sofa-executor host-helper: exactly one helper name is required")
	}
	helperName := strings.TrimSpace(args[0])
	if helperName != githost.HelperName {
		return fmt.Errorf("sofa-executor host-helper: unsupported helper %q", helperName)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	helperCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-helperCtx.Done():
		}
	}()

	if stdin == nil {
		stdin = io.NopCloser(strings.NewReader(""))
	}
	reader := bufio.NewReader(stdin)
	request, ok, err := awaitHostHelperWireRequest(helperCtx, reader, helperName, stdin)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	secret, err := resolveHostHelperSecret(helperName, request)
	if err != nil {
		encoder := json.NewEncoder(stdout)
		if encodeErr := encoder.Encode(hostHelperWireResponse{
			Error: redactHostHelperSecrets(err.Error(), request.Secret),
		}); encodeErr != nil {
			return fmt.Errorf("sofa-executor host-helper: write error response: %w", encodeErr)
		}
		return nil
	}
	result, cleanup, prepareErr := githost.New().Prepare(helperCtx, executor.HostHelperRequest{
		Helper:      request.Helper,
		SecretName:  request.SecretName,
		SecretScope: request.SecretScope,
		Parameters:  request.Parameters,
	}, secret)
	if cleanup != nil {
		defer cleanup()
	}
	encoder := json.NewEncoder(stdout)
	if prepareErr != nil {
		if helperCtx.Err() != nil && ctx.Err() == nil {
			return nil
		}
		if encodeErr := encoder.Encode(hostHelperWireResponse{
			Error: redactHostHelperSecrets(prepareErr.Error(), request.Secret, secret),
		}); encodeErr != nil {
			return fmt.Errorf("sofa-executor host-helper: write error response: %w", encodeErr)
		}
		return nil
	}
	if encodeErr := encoder.Encode(hostHelperWireResponse{Env: result.Env}); encodeErr != nil {
		return fmt.Errorf("sofa-executor host-helper: write response: %w", encodeErr)
	}
	waitForHostHelperShutdown(helperCtx, reader)
	return nil
}

type hostHelperWireRead struct {
	request hostHelperWireRequest
	ok      bool
	err     error
}

func awaitHostHelperWireRequest(
	ctx context.Context,
	reader *bufio.Reader,
	helperName string,
	stdin io.Closer,
) (hostHelperWireRequest, bool, error) {
	resultCh := make(chan hostHelperWireRead, 1)
	go func() {
		request, ok, err := readHostHelperWireRequest(reader, helperName)
		resultCh <- hostHelperWireRead{request: request, ok: ok, err: err}
	}()
	select {
	case <-ctx.Done():
		if stdin != nil {
			_ = stdin.Close()
		}
		return hostHelperWireRequest{}, false, nil
	case result := <-resultCh:
		return result.request, result.ok, result.err
	}
}

func readHostHelperWireRequest(reader *bufio.Reader, helperName string) (hostHelperWireRequest, bool, error) {
	line, err := reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return hostHelperWireRequest{}, false, fmt.Errorf("sofa-executor host-helper: read request: %w", err)
	}
	if len(line) == 0 && errors.Is(err, io.EOF) {
		return hostHelperWireRequest{}, false, nil
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return hostHelperWireRequest{}, false, errors.New("sofa-executor host-helper: request is required")
	}
	var request hostHelperWireRequest
	if err := json.Unmarshal(line, &request); err != nil {
		return hostHelperWireRequest{}, false, errors.New("sofa-executor host-helper: invalid request JSON")
	}
	if request.Helper != helperName {
		return hostHelperWireRequest{}, false, errors.New("sofa-executor host-helper: request helper does not match command")
	}
	return request, true, nil
}

func resolveHostHelperSecret(helperName string, request hostHelperWireRequest) (string, error) {
	if helperName != githost.HelperName || strings.TrimSpace(request.Parameters[githost.ParameterKind]) != githost.KindSSH {
		return request.Secret, nil
	}
	trimmed := strings.TrimSpace(request.Secret)
	if trimmed == "" || strings.HasPrefix(trimmed, "-----BEGIN") {
		return request.Secret, nil
	}
	contents, err := os.ReadFile(trimmed) //nolint:gosec // G304: trusted host helper reads the operator-authorized SSH key file path.
	if err != nil {
		return "", errors.New("sofa-executor host-helper: unable to read SSH key file")
	}
	if !strings.HasPrefix(strings.TrimSpace(string(contents)), "-----BEGIN") {
		return "", errors.New("sofa-executor host-helper: SSH key file does not contain a private key")
	}
	return string(contents), nil
}

func redactHostHelperSecrets(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
		if encoded, err := json.Marshal(secret); err == nil {
			escaped := string(encoded[1 : len(encoded)-1])
			if escaped != secret {
				text = strings.ReplaceAll(text, escaped, "[REDACTED]")
			}
		}
	}
	return text
}

func waitForHostHelperShutdown(ctx context.Context, reader io.Reader) {
	eof := make(chan struct{})
	go func() {
		defer close(eof)
		_, _ = io.Copy(io.Discard, reader)
	}()
	select {
	case <-eof:
	case <-ctx.Done():
	}
}
