package process

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const maxUnixSocketPath = 100

type localListener struct {
	listener net.Listener
	network  string
	address  string
	endpoint string
	cleanup  func()
	once     sync.Once
}

type allocatedEndpoint struct {
	network  string
	address  string
	endpoint string
	cleanup  func()
	once     sync.Once
}

func (e *allocatedEndpoint) release() {
	if e == nil || e.cleanup == nil {
		return
	}
	e.once.Do(e.cleanup)
}

func (l *localListener) close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.listener != nil {
			_ = l.listener.Close()
		}
		if l.cleanup != nil {
			l.cleanup()
		}
	})
}

// allocateEndpoint reserves a local address for a plugin process to bind. On
// Unix this is a short UDS path; Windows or over-long paths fall back to a
// loopback TCP port.
func allocateEndpoint(ctx context.Context, socketDir string) (*allocatedEndpoint, error) {
	if runtime.GOOS == "windows" {
		return allocateTCPEndpoint(ctx)
	}
	dir, tempDir, err := prepareSocketDir(socketDir)
	if err != nil {
		return nil, err
	}
	path, err := allocateSocketPath(dir)
	if err != nil {
		cleanupDir(tempDir)
		return nil, err
	}
	if len(path) > maxUnixSocketPath {
		cleanupDir(tempDir)
		return allocateTCPEndpoint(ctx)
	}
	return &allocatedEndpoint{
		network:  "unix",
		address:  path,
		endpoint: "unix://" + path,
		cleanup: func() {
			_ = os.Remove(path)
			cleanupDir(tempDir)
		},
	}, nil
}

func allocateTCPEndpoint(ctx context.Context) (*allocatedEndpoint, error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("process executor: allocate loopback tcp endpoint: %w", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		return nil, fmt.Errorf("process executor: release loopback tcp reservation: %w", err)
	}
	return &allocatedEndpoint{
		network:  "tcp",
		address:  address,
		endpoint: "tcp://" + address,
	}, nil
}

func listenLocal(ctx context.Context, socketDir string) (*localListener, error) {
	if runtime.GOOS == "windows" {
		return listenTCP(ctx, "127.0.0.1:0", nil)
	}
	dir, tempDir, err := prepareSocketDir(socketDir)
	if err != nil {
		return nil, err
	}
	path, err := allocateSocketPath(dir)
	if err != nil {
		cleanupDir(tempDir)
		return nil, err
	}
	if len(path) > maxUnixSocketPath {
		cleanupDir(tempDir)
		return listenTCP(ctx, "127.0.0.1:0", nil)
	}
	return listenUnix(ctx, path, tempDir)
}

func prepareSocketDir(socketDir string) (string, string, error) {
	if strings.TrimSpace(socketDir) == "" {
		dir, err := os.MkdirTemp("", "nibexec-")
		if err != nil {
			return "", "", fmt.Errorf("process executor: create socket dir: %w", err)
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			cleanupDir(dir)
			return "", "", fmt.Errorf("process executor: resolve socket dir %q: %w", dir, err)
		}
		return absDir, absDir, nil
	}
	dir, err := filepath.Abs(filepath.Clean(socketDir))
	if err != nil {
		return "", "", fmt.Errorf("process executor: resolve socket dir %q: %w", socketDir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("process executor: create socket dir %q: %w", dir, err)
	}
	return dir, "", nil
}

func allocateSocketPath(dir string) (string, error) {
	file, err := os.CreateTemp(dir, "e-*.sock")
	if err != nil {
		return "", fmt.Errorf("process executor: allocate socket path in %q: %w", dir, err)
	}
	path := file.Name()
	closeErr := file.Close()
	if closeErr != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("process executor: close socket placeholder %q: %w", path, closeErr)
	}
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("process executor: remove socket placeholder %q: %w", path, err)
	}
	return path, nil
}

func listenUnix(ctx context.Context, path, tempDir string) (*localListener, error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		cleanupDir(tempDir)
		return nil, fmt.Errorf("process executor: listen unix %q: %w", path, err)
	}
	cleanup := func() {
		_ = os.Remove(path)
		cleanupDir(tempDir)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		cleanup()
		return nil, fmt.Errorf("process executor: chmod socket %q: %w", path, err)
	}
	return &localListener{
		listener: listener,
		network:  "unix",
		address:  path,
		endpoint: "unix://" + path,
		cleanup:  cleanup,
	}, nil
}

func listenTCP(ctx context.Context, address string, cleanup func()) (*localListener, error) {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", address)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, fmt.Errorf("process executor: listen tcp %q: %w", address, err)
	}
	bound := listener.Addr().String()
	return &localListener{
		listener: listener,
		network:  "tcp",
		address:  bound,
		endpoint: "tcp://" + bound,
		cleanup:  cleanup,
	}, nil
}

func cleanupDir(dir string) {
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}
