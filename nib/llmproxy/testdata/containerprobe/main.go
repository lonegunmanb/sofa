// Command containerprobe is a self-contained static probe used by the Slice 211
// --network=none container integration test. It exercises direct TCP egress,
// prints its container environment, and performs HTTP requests over the
// mounted host UDS model gateway.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

const (
	exitDirectBlocked = 4
	exitRequestFailed = 5
)

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }

type requestResult struct {
	Status   int    `json:"status"`
	Body     string `json:"body"`
	Location string `json:"location,omitempty"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		var coded *exitError
		if errors.As(err, &coded) {
			fmt.Fprintln(os.Stdout, coded.err)
			os.Exit(coded.code)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: containerprobe <sleep|env|direct|request> ...")
	}
	switch args[0] {
	case "sleep":
		return runSleep(args[1:])
	case "env":
		return json.NewEncoder(os.Stdout).Encode(os.Environ())
	case "direct":
		if len(args) != 2 {
			return errors.New("usage: containerprobe direct <host:port>")
		}
		return runDirect(args[1])
	case "request":
		return runRequest(args[1:])
	default:
		return fmt.Errorf("unknown mode %q", args[0])
	}
}

func runSleep(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: containerprobe sleep <seconds>")
	}
	seconds, err := strconv.Atoi(args[0])
	if err != nil || seconds <= 0 {
		return fmt.Errorf("invalid sleep seconds %q", args[0])
	}
	time.Sleep(time.Duration(seconds) * time.Second)
	return nil
}

func runDirect(address string) error {
	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		return &exitError{code: exitDirectBlocked, err: fmt.Errorf("DIRECT_FAILED %s: %w", address, err)}
	}
	_ = conn.Close()
	fmt.Println("DIRECT_OK")
	return nil
}

func runRequest(args []string) error {
	if len(args) != 5 {
		return errors.New("usage: containerprobe request <socket> <upstream-host> <method> <path> <token>")
	}
	socketPath, host, method, path, token := args[0], args[1], args[2], args[3], args[4]
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dialer := &net.Dialer{Timeout: 5 * time.Second}
				return dialer.DialContext(ctx, "unix", socketPath)
			},
			DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var body io.Reader
	if method != http.MethodGet {
		body = os.Stdin
	}
	req, err := http.NewRequestWithContext(context.Background(), method, "http://"+host+path, body)
	if err != nil {
		return &exitError{code: exitRequestFailed, err: fmt.Errorf("REQUEST_FAILED: %w", err)}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return &exitError{code: exitRequestFailed, err: fmt.Errorf("REQUEST_FAILED: %w", err)}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return &exitError{code: exitRequestFailed, err: fmt.Errorf("REQUEST_FAILED: %w", err)}
	}
	return json.NewEncoder(os.Stdout).Encode(requestResult{
		Status:   resp.StatusCode,
		Body:     string(raw),
		Location: resp.Header.Get("Location"),
	})
}
