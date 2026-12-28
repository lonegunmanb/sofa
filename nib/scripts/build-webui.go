//go:build ignore

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "nib-build-webui: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	webDir, distDir, err := locateProject(cwd)
	if err != nil {
		return err
	}
	if err := runNPMBuild(cwd, webDir); err != nil {
		return err
	}
	return syncDist(cwd, webDir, distDir)
}

func locateProject(cwd string) (string, string, error) {
	if fileExists(filepath.Join(cwd, "nib", "web", "package.json")) {
		return filepath.Join("nib", "web"), filepath.Join("nib", "webui", "dist"), nil
	}
	if fileExists(filepath.Join(cwd, "web", "package.json")) && fileExists(filepath.Join(cwd, "webui", "handler.go")) {
		return "web", filepath.Join("webui", "dist"), nil
	}
	return "", "", fmt.Errorf("could not find nib/web/package.json or standalone web/package.json with webui/handler.go under %s", cwd)
}

func runNPMBuild(cwd, webDir string) error {
	npm := "npm"
	if runtime.GOOS == "windows" {
		npm = "npm.cmd"
	}
	cmd := npmBuildCommand(npm, cwd, webDir)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s --prefix %s run build failed: %w", npm, webDir, err)
	}
	return nil
}

func npmBuildCommand(npm, cwd, webDir string) *exec.Cmd {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		interpreter := os.Getenv("ComSpec")
		if interpreter == "" {
			interpreter = "cmd.exe"
		}
		//nolint:gosec // G204: the fixed Windows command interpreter runs the fixed npm.cmd shim with constant flags.
		cmd = exec.CommandContext(context.Background(), interpreter, "/d", "/c", npm, "--prefix", webDir, "run", "build")
	} else {
		//nolint:gosec // G204: npm is a fixed executable name selected by host OS and all arguments are constants.
		cmd = exec.CommandContext(context.Background(), npm, "--prefix", webDir, "run", "build")
	}
	cmd.Dir = cwd
	return cmd
}

func syncDist(cwd, webDir, distDir string) error {
	sourceDist := filepath.Join(cwd, webDir, "dist")
	targetDir := filepath.Join(cwd, distDir)
	parentDir := filepath.Dir(targetDir)
	stageDir := filepath.Join(parentDir, ".dist-stage")
	backupDir := filepath.Join(parentDir, ".dist-backup")
	if err := os.MkdirAll(parentDir, 0o750); err != nil {
		return fmt.Errorf("create parent directory %s: %w", parentDir, err)
	}
	if err := recoverInterruptedSwap(targetDir, backupDir); err != nil {
		return err
	}
	if err := stageDist(sourceDist, targetDir, stageDir); err != nil {
		_ = os.RemoveAll(stageDir)
		return err
	}
	if err := replaceDist(targetDir, stageDir, backupDir); err != nil {
		_ = os.RemoveAll(stageDir)
		return err
	}
	_, _ = fmt.Fprintf(os.Stdout, "nib-build-webui: synced %s -> %s\n", sourceDist, targetDir)
	return nil
}

func recoverInterruptedSwap(targetDir, backupDir string) error {
	if pathExists(targetDir) || !pathExists(backupDir) {
		return nil
	}
	if err := os.Rename(backupDir, targetDir); err != nil {
		return fmt.Errorf("recover interrupted dist swap: %w", err)
	}
	return nil
}

func stageDist(sourceDist, targetDir, stageDir string) error {
	if err := verifyBuildOutput(sourceDist); err != nil {
		return err
	}
	if err := os.RemoveAll(stageDir); err != nil {
		return fmt.Errorf("remove stale stage %s: %w", stageDir, err)
	}
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		return fmt.Errorf("create stage %s: %w", stageDir, err)
	}
	if err := copyTree(sourceDist, stageDir); err != nil {
		return fmt.Errorf("stage build output: %w", err)
	}
	if err := preserveKeep(targetDir, stageDir); err != nil {
		return fmt.Errorf("preserve .keep: %w", err)
	}
	return nil
}

func verifyBuildOutput(sourceDist string) error {
	info, err := os.Stat(sourceDist)
	if err != nil {
		return fmt.Errorf("stat build output %s: %w", sourceDist, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("build output %s is not a directory", sourceDist)
	}
	if !pathExists(filepath.Join(sourceDist, "index.html")) {
		return fmt.Errorf("build output %s is missing index.html", sourceDist)
	}
	return nil
}

func preserveKeep(targetDir, stageDir string) error {
	//nolint:gosec // G304: targetDir is resolved from the repository working directory.
	data, err := os.ReadFile(filepath.Join(targetDir, ".keep"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	//nolint:gosec // G306: .keep is a public build placeholder that must stay readable.
	return os.WriteFile(filepath.Join(stageDir, ".keep"), data, 0o644)
}

func replaceDist(targetDir, stageDir, backupDir string) error {
	if err := os.RemoveAll(backupDir); err != nil {
		return fmt.Errorf("remove stale backup %s: %w", backupDir, err)
	}
	hadTarget := pathExists(targetDir)
	if hadTarget {
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("move existing dist to backup: %w", err)
		}
	}
	if err := os.Rename(stageDir, targetDir); err != nil {
		if hadTarget {
			_ = os.Rename(backupDir, targetDir)
		}
		return fmt.Errorf("activate staged dist: %w", err)
	}
	if hadTarget {
		if err := os.RemoveAll(backupDir); err != nil {
			return fmt.Errorf("remove backup %s: %w", backupDir, err)
		}
	}
	return nil
}

func copyTree(sourceDir, targetDir string) error {
	return filepath.WalkDir(sourceDir, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(sourceDir, current)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		destination := filepath.Join(targetDir, relative)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o750)
		}
		return copyFile(current, destination)
	})
}

func copyFile(source, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o750); err != nil {
		return err
	}
	//nolint:gosec // G304: source is a regular file walked from the verified build output directory.
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	//nolint:gosec // G302: static web assets must be readable by the web server process.
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		return err
	}
	return output.Close()
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
