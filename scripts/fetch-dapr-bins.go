//go:build ignore

// Command fetch-dapr-bins downloads and SHA-256 verifies pinned Dapr runtime
// binaries (daprd and scheduler) from official dapr/dapr GitHub Releases into
// <out>/<os>_<arch>/ so GoReleaser can bundle them alongside the sofa binary
// for air-gapped offline execution.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultDaprVersion = "v1.19.0"
	defaultDaprOutDir  = "release-dapr"
	defaultDaprTargets = "linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64"
	daprReleaseBaseURL = "https://github.com/dapr/dapr/releases/download"
	maxDaprArchiveSize = 256 << 20 // 256 MiB safety cap per archive
)

var daprComponents = []string{"daprd", "scheduler"}

type daprTarget struct {
	OS   string
	Arch string
}

func main() {
	version := flag.String("version", defaultDaprVersion, "pinned dapr/dapr release tag (e.g. v1.19.0)")
	outDir := flag.String("out", defaultDaprOutDir, "output directory for <os>_<arch>/{daprd,scheduler}")
	targetsRaw := flag.String("targets", defaultDaprTargets, "comma-separated os/arch targets")
	flag.Parse()

	targets, err := parseDaprTargets(*targetsRaw)
	if err != nil {
		fatalf("%v", err)
	}
	outAbs, err := filepath.Abs(*outDir)
	if err != nil {
		fatalf("resolve out dir: %v", err)
	}

	client := &http.Client{Timeout: 5 * time.Minute}
	// Cache extracted binaries by upstream asset key (os/arch/component) so fallback
	// targets such as windows/arm64 -> windows/amd64 download only once.
	cache := make(map[string][]byte)

	for _, target := range targets {
		destDir := filepath.Join(outAbs, target.OS+"_"+target.Arch)
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			fatalf("mkdir %s: %v", destDir, err)
		}
		upstream := resolveUpstreamDaprTarget(target)
		for _, comp := range daprComponents {
			binName := comp
			if target.OS == "windows" {
				binName += ".exe"
			}
			cacheKey := upstream.OS + "/" + upstream.Arch + "/" + comp
			binBytes, ok := cache[cacheKey]
			if !ok {
				var err error
				binBytes, err = fetchAndExtractDaprBinary(client, *version, upstream, comp, binName)
				if err != nil {
					fatalf("fetch %s for %s/%s (upstream %s/%s): %v", comp, target.OS, target.Arch, upstream.OS, upstream.Arch, err)
				}
				cache[cacheKey] = binBytes
			}
			destPath := filepath.Join(destDir, binName)
			mode := os.FileMode(0o755)
			if target.OS == "windows" {
				mode = 0o644
			}
			if err := os.WriteFile(destPath, binBytes, mode); err != nil {
				fatalf("write %s: %v", destPath, err)
			}
			fmt.Printf("Staged %s (%d bytes)\n", destPath, len(binBytes))
		}
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fetch-dapr-bins: "+format+"\n", args...)
	os.Exit(1)
}

func parseDaprTargets(raw string) ([]daprTarget, error) {
	var out []daprTarget
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		osName, arch, ok := strings.Cut(part, "/")
		if !ok || osName == "" || arch == "" {
			return nil, fmt.Errorf("invalid target %q: want os/arch", part)
		}
		switch osName {
		case "linux", "darwin", "windows":
		default:
			return nil, fmt.Errorf("unsupported target os %q", osName)
		}
		switch arch {
		case "amd64", "arm64":
		default:
			return nil, fmt.Errorf("unsupported target arch %q", arch)
		}
		out = append(out, daprTarget{OS: osName, Arch: arch})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one target is required")
	}
	return out, nil
}

// resolveUpstreamDaprTarget maps sofa targets onto published dapr/dapr release
// assets. Dapr does not publish native windows/arm64 archives, so windows/arm64
// reuses windows/amd64 (supported transparently on Windows on ARM).
func resolveUpstreamDaprTarget(t daprTarget) daprTarget {
	if t.OS == "windows" && t.Arch == "arm64" {
		return daprTarget{OS: "windows", Arch: "amd64"}
	}
	return t
}

func daprArchiveName(comp string, t daprTarget) string {
	ext := ".tar.gz"
	if t.OS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("%s_%s_%s%s", comp, t.OS, t.Arch, ext)
}

func fetchAndExtractDaprBinary(client *http.Client, version string, upstream daprTarget, comp, binName string) ([]byte, error) {
	archiveName := daprArchiveName(comp, upstream)
	base := fmt.Sprintf("%s/%s/%s", daprReleaseBaseURL, version, archiveName)

	shaBody, err := downloadBytes(client, base+".sha256", 4096)
	if err != nil {
		return nil, fmt.Errorf("download sha256: %w", err)
	}
	fields := strings.Fields(string(shaBody))
	if len(fields) == 0 {
		return nil, fmt.Errorf("empty sha256 file for %s", archiveName)
	}
	expectedSHA := strings.ToLower(fields[0])

	archiveBytes, err := downloadBytes(client, base, maxDaprArchiveSize)
	if err != nil {
		return nil, fmt.Errorf("download archive: %w", err)
	}
	sum := sha256.Sum256(archiveBytes)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != expectedSHA {
		return nil, fmt.Errorf("sha256 mismatch for %s: got %s, want %s", archiveName, actualSHA, expectedSHA)
	}

	if strings.HasSuffix(archiveName, ".zip") {
		return extractFromZip(archiveBytes, binName)
	}
	return extractFromTarGz(archiveBytes, binName)
}

func downloadBytes(client *http.Client, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("GET %s exceeded %d bytes", url, maxBytes)
	}
	return data, nil
}

func extractFromTarGz(archiveBytes []byte, wantName string) ([]byte, error) {
	gzr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if path.Base(hdr.Name) == wantName {
			return io.ReadAll(io.LimitReader(tr, maxDaprArchiveSize))
		}
	}
	return nil, fmt.Errorf("binary %q not found in tar.gz archive", wantName)
}

func extractFromZip(archiveBytes []byte, wantName string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
	if err != nil {
		return nil, fmt.Errorf("zip reader: %w", err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if path.Base(strings.ReplaceAll(f.Name, "\\", "/")) == wantName {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, maxDaprArchiveSize))
		}
	}
	return nil, fmt.Errorf("binary %q not found in zip archive", wantName)
}
