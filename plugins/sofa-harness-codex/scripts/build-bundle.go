// Command build-bundle packages a self-contained sofa-harness-codex bundle for a
// target OS/arch. The bundle contains the plugin entrypoint at its root plus the
// official static codex CLI at bin/codex[.exe], so neither the container sandbox
// nor a `-host` install needs a pre-existing global codex on PATH.
//
// By default the pure-musl/Rust static codex archive pinned by
// defaultCodexCLIVersion is downloaded and verified against codexAssetSHA256.
// -codexbin (copy a prebuilt binary) and -codexsrc (cross-compile a Go stub such
// as ./scripts/testdata/fakecodex) build fully offline and deterministically.
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// defaultCodexCLIVersion pins the protocol-verified codex CLI release. Never
// resolve `releases/latest`: that is rate limited and silently changes protocol.
const defaultCodexCLIVersion = "rust-v0.174.0"

// maxCodexAssetBytes bounds a single decompressed archive member.
const maxCodexAssetBytes = 512 << 20

// codexAssetSHA256 pins the exact SHA-256 of every official archive for
// defaultCodexCLIVersion, keyed by "<os>/<arch>". The digests come from the
// GitHub release asset `digest` field, so a tampered or re-uploaded archive is
// rejected before anything is written to the bundle.
var codexAssetSHA256 = map[string]string{
	"linux/amd64":   "f724403204e9c42ce4d4f7d4a3de15b1d7aadb267cd0dd86e1f8d6e6da54aca1",
	"linux/arm64":   "0e9d1672dababe7ff0acdb78126d44faefaba7481805e7f1adad6f96e371275f",
	"darwin/amd64":  "aa52912c59d71e6bfd61ec8af2b5da193a36a333fb54bb81cc2a51da45d5957c",
	"darwin/arm64":  "129aec211a2fcaffc7292fca4b7d9a413daa87b1cb562b83b31ed3058bb222d0",
	"windows/amd64": "7b56889f601a17391cbf18dbd7d6ba72df02390147e038594f3f9eda34bb554a",
	"windows/arm64": "302ec93988aedd061cba8b73892ecc52da0d09e7b22d9baf53e1add293960157",
}

// codexCodeModeHostSHA256 pins the exact SHA-256 of the companion
// codex-code-mode-host binary for defaultCodexCLIVersion. Models with
// tool_mode="code_mode_only" (such as gpt-6.3-astra and gpt-6.2-sol) fail
// closed in Codex 0.174+ unless bin/codex-code-mode-host sits beside bin/codex.
var codexCodeModeHostSHA256 = map[string]string{
	"linux/amd64":   "9cdd310f36f72e7cab61856a9e21820512235bd41923eab1f86cf73623d11e74",
	"linux/arm64":   "3aa036ef5704bd69b6a879a2cd660269fb34419423773fbbe0fe491109b25198",
	"darwin/amd64":  "782174065dfcc0f995354207a3c2f164071754d9550f2ff83277bd9a01c9d7d6",
	"darwin/arm64":  "d4d09c74f279325169f886aff4d0e0640a2131ce23d6d473be8fc9ea5409f058",
	"windows/amd64": "42c83202493cc4d909d5291254bf89b9b595e3ff4fefe7926eb9ee5e377ba76c",
	"windows/arm64": "dccb24f84940099cce51ad1e05826c30fa683f42c064584594459615625df256",
}

func main() {
	outDir := flag.String("out", "./dist", "output parent directory (creates <out>/sofa-harness-codex)")
	arch := flag.String("arch", "amd64", "target GOARCH (amd64 or arm64)")
	targetOS := flag.String("os", "linux", "target GOOS (linux, darwin or windows)")
	cliVersion := flag.String("cli-version", "", "override the pinned codex CLI release tag (requires -cli-sha256)")
	cliSHA256 := flag.String("cli-sha256", "", "SHA-256 of the archive for -cli-version (required with -cli-version)")
	codeModeHostSHA256 := flag.String("code-mode-host-sha256", "", "optional SHA-256 of codex-code-mode-host archive when overriding -cli-version")
	codexBin := flag.String("codexbin", "", "path to a prebuilt codex binary copied into bin/codex (skips download)")
	codexSrc := flag.String("codexsrc", "", "path to a Go package cross-compiled into bin/codex (skips download)")
	flag.Parse()

	switch *targetOS {
	case "linux", "darwin", "windows":
	default:
		fatalf("unsupported -os %q: expected linux, darwin or windows", *targetOS)
	}
	if *arch != "amd64" && *arch != "arm64" {
		fatalf("unsupported -arch %q: expected amd64 or arm64", *arch)
	}
	binFlag := strings.TrimSpace(*codexBin)
	srcFlag := strings.TrimSpace(*codexSrc)
	if binFlag != "" && srcFlag != "" {
		fatalf("-codexbin and -codexsrc are mutually exclusive")
	}
	version := strings.TrimSpace(*cliVersion)
	sum := strings.TrimSpace(*cliSHA256)
	hostSum := strings.TrimSpace(*codeModeHostSHA256)
	if version != "" && sum == "" {
		fatalf("-cli-version %q requires an explicit -cli-sha256", version)
	}

	bundleRoot := filepath.Join(*outDir, "sofa-harness-codex")
	if binFlag != "" || srcFlag != "" {
		if err := buildOverrideBundle(bundleRoot, *targetOS, *arch, binFlag, srcFlag); err != nil {
			fatalf("%v", err)
		}
		fmt.Printf("Built self-contained %s bundle at %s\n", *targetOS, bundleRoot)
		return
	}

	if err := buildPinnedBundle(bundleRoot, *targetOS, *arch, version, sum, hostSum); err != nil {
		fatalf("%v", err)
	}
	fmt.Printf("Built self-contained pinned %s bundle at %s\n", *targetOS, bundleRoot)
}

// bundleEntryName returns the harness entrypoint file name for targetOS.
func bundleEntryName(targetOS string) string {
	if targetOS == "windows" {
		return "sofa-harness-codex.exe"
	}
	return "sofa-harness-codex"
}

// embeddedCLIName returns the bundled codex CLI file name for targetOS.
func embeddedCLIName(targetOS string) string {
	if targetOS == "windows" {
		return "codex.exe"
	}
	return "codex"
}

// embeddedCodeModeHostName returns the bundled codex-code-mode-host binary name
// for targetOS.
func embeddedCodeModeHostName(targetOS string) string {
	if targetOS == "windows" {
		return "codex-code-mode-host.exe"
	}
	return "codex-code-mode-host"
}

func buildOverrideBundle(bundleRoot, targetOS, arch, codexBin, codexSrc string) error {
	binDir := filepath.Join(bundleRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil { //nolint:gosec // G301: release bundle bin dir must be traversable by sandbox users
		return fmt.Errorf("create bundle directory %q: %w", binDir, err)
	}

	pluginDest := filepath.Join(bundleRoot, bundleEntryName(targetOS))
	if err := buildTargetBinary(".", "./cmd/sofa-harness-codex", pluginDest, targetOS, arch, os.Environ()); err != nil {
		return fmt.Errorf("build sofa-harness-codex: %w", err)
	}

	codexDest := filepath.Join(binDir, embeddedCLIName(targetOS))
	if codexSrc != "" {
		if err := buildTargetBinary(".", codexSrc, codexDest, targetOS, arch, os.Environ()); err != nil {
			return fmt.Errorf("build bin/codex from %q: %w", codexSrc, err)
		}
		return nil
	}
	if err := copyFile(codexBin, codexDest, 0o755); err != nil {
		return fmt.Errorf("copy bin/codex from %q: %w", codexBin, err)
	}
	return nil
}

func buildPinnedBundle(bundleRoot, targetOS, arch, version, expectedSHA, expectedHostSHA string) error {
	if version == "" {
		version = defaultCodexCLIVersion
		expectedSHA = codexAssetSHA256[targetOS+"/"+arch]
		expectedHostSHA = codexCodeModeHostSHA256[targetOS+"/"+arch]
	}
	if expectedSHA == "" {
		return fmt.Errorf("no pinned SHA-256 for %s/%s: pass -codexbin or -codexsrc for an offline build", targetOS, arch)
	}

	tmpDir, err := os.MkdirTemp("", "sofa-codex-bundler-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	binDir := filepath.Join(bundleRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil { //nolint:gosec // G301: release bundle bin dir must be traversable by sandbox users
		return fmt.Errorf("create bundle directory %q: %w", binDir, err)
	}

	codexDest := filepath.Join(binDir, embeddedCLIName(targetOS))
	if err := downloadAndExtractAsset(tmpDir, "codex", targetOS, arch, version, expectedSHA, codexDest); err != nil {
		return err
	}
	if expectedHostSHA != "" {
		hostDest := filepath.Join(binDir, embeddedCodeModeHostName(targetOS))
		if err := downloadAndExtractAsset(tmpDir, "codex-code-mode-host", targetOS, arch, version, expectedHostSHA, hostDest); err != nil {
			return err
		}
	}

	pluginDest := filepath.Join(bundleRoot, bundleEntryName(targetOS))
	if err := buildTargetBinary(".", "./cmd/sofa-harness-codex", pluginDest, targetOS, arch, os.Environ()); err != nil {
		return fmt.Errorf("build sofa-harness-codex: %w", err)
	}
	return nil
}

func downloadAndExtractAsset(tmpDir, prefix, targetOS, arch, version, expectedSHA, dest string) error {
	archive, err := codexReleaseAssetURL(prefix, targetOS, arch, version)
	if err != nil {
		return err
	}
	archivePath := filepath.Join(tmpDir, path.Base(archive))
	if err := downloadVerified(archive, archivePath, expectedSHA); err != nil {
		return err
	}
	return extractCodexBinary(archivePath, dest, targetOS, arch)
}

// codexReleaseAssetURL maps a release binary prefix and target to the official
// release asset URL. Linux uses the musl build so one archive runs on both
// Alpine and glibc distributions.
func codexReleaseAssetURL(prefix, targetOS, arch, version string) (string, error) {
	triple := map[string]string{
		"linux/amd64":   "x86_64-unknown-linux-musl",
		"linux/arm64":   "aarch64-unknown-linux-musl",
		"darwin/amd64":  "x86_64-apple-darwin",
		"darwin/arm64":  "aarch64-apple-darwin",
		"windows/amd64": "x86_64-pc-windows-msvc.exe",
		"windows/arm64": "aarch64-pc-windows-msvc.exe",
	}[targetOS+"/"+arch]
	if triple == "" {
		return "", fmt.Errorf("unsupported release platform %s/%s", targetOS, arch)
	}
	ext := ".tar.gz"
	if targetOS == "windows" {
		ext = ".zip"
	}
	asset := prefix + "-" + triple + ext
	return "https://github.com/openai/codex/releases/download/" + version + "/" + asset, nil
}

func downloadVerified(url, dest, expectedSHA string) error {
	client := &http.Client{Timeout: 20 * time.Minute}
	// The bundler is a one-shot CLI with no caller context; the client timeout
	// bounds the download.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected status %s", url, resp.Status)
	}

	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644) //nolint:gosec // G304: dest is the validated extraction target under the staging dir
	if err != nil {
		return fmt.Errorf("create %q: %w", dest, err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("download %s: %w", url, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if written == 0 {
		return fmt.Errorf("download %s: empty archive", url)
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(got, expectedSHA) {
		return fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", url, got, expectedSHA)
	}
	return nil
}

// extractCodexBinary writes the first regular codex binary member of the archive
// to dest, bounded by maxCodexAssetBytes.
func extractCodexBinary(archivePath, dest, targetOS, arch string) error {
	if targetOS == "windows" {
		return extractFromZip(archivePath, dest)
	}
	return extractFromTarGz(archivePath, dest)
}

func isCodexMember(name string) bool {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	if base == "codex" || base == "codex.exe" {
		return true
	}
	// Official openai/codex release archives ship the executable named with its Rust target triple
	// (e.g. "codex-x86_64-unknown-linux-musl" or "codex-x86_64-pc-windows-msvc.exe").
	if strings.HasPrefix(base, "codex-") && !strings.HasSuffix(base, ".tar.gz") && !strings.HasSuffix(base, ".zip") && !strings.HasSuffix(base, ".sha256") && !strings.HasSuffix(base, ".sig") {
		return true
	}
	return false
}

func extractFromTarGz(archivePath, dest string) error {
	file, err := os.Open(archivePath) //nolint:gosec // G304: archivePath is a downloaded release archive in the staging dir
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("read gzip %q: %w", archivePath, err)
	}
	defer func() { _ = gz.Close() }()

	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar %q: %w", archivePath, err)
		}
		if header.Typeflag != tar.TypeReg || !isCodexMember(header.Name) {
			continue
		}
		return writeBounded(reader, maxCodexAssetBytes, dest)
	}
	return fmt.Errorf("archive %q contains no codex binary", archivePath)
}

func extractFromZip(archivePath, dest string) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("read zip %q: %w", archivePath, err)
	}
	defer func() { _ = reader.Close() }()

	for _, entry := range reader.File {
		if entry.FileInfo().IsDir() || !isCodexMember(entry.Name) {
			continue
		}
		body, err := entry.Open()
		if err != nil {
			return fmt.Errorf("open %q in %q: %w", entry.Name, archivePath, err)
		}
		writeErr := writeBounded(body, maxCodexAssetBytes, dest)
		_ = body.Close()
		return writeErr
	}
	return fmt.Errorf("archive %q contains no codex binary", archivePath)
}

func writeBounded(src io.Reader, limit int64, dest string) error {
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // G304: dest is the validated extraction target under the staging dir
	if err != nil {
		return fmt.Errorf("create %q: %w", dest, err)
	}
	written, copyErr := io.Copy(out, io.LimitReader(src, limit+1))
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("extract to %q: %w", dest, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if written == 0 {
		return fmt.Errorf("extracted %q is empty", dest)
	}
	if written > limit {
		_ = os.Remove(dest)
		return fmt.Errorf("extracted %q exceeds max size %d bytes", dest, limit)
	}
	return os.Chmod(dest, 0o755) //nolint:gosec // G302: bundled codex CLI must remain executable
}

func buildTargetBinary(workDir, pkgPath, outPath, targetOS, arch string, baseEnv []string) error {
	// One-shot bundler: no caller context exists, and the compiler is not
	// cancellable from the CLI, so the background context is sufficient.
	cmd := exec.CommandContext(context.Background(), "go", "build", "-trimpath", "-o", outPath, pkgPath) //nolint:gosec // G204: build script intentionally invokes the go toolchain with generated paths
	cmd.Dir = workDir
	cmd.Env = append(append([]string{}, baseEnv...),
		"CGO_ENABLED=0",
		"GOOS="+targetOS,
		"GOARCH="+arch,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return os.Chmod(outPath, 0o755) //nolint:gosec // G302: built plugin binary must remain executable
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src) //nolint:gosec // G304: src is a file under the managed bundler staging directory
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) //nolint:gosec // G304: dst is a file under the managed bundler staging directory
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
