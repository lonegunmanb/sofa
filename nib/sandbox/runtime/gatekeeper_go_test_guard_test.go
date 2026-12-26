package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandRunsGoTestWithRunSelector(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		argv []string
		want bool
	}{
		{
			name: "direct separate -run",
			argv: []string{"go", "test", "-run", "^TestFoo$", "./..."},
			want: true,
		},
		{
			name: "direct equals -run",
			argv: []string{"go", "test", "-run=^TestFoo$", "./..."},
			want: true,
		},
		{
			name: "direct flags before -run",
			argv: []string{"go", "test", "-race", "-count=1", "-run", "TestFoo", "./..."},
			want: true,
		},
		{
			name: "direct absolute go path",
			argv: []string{"/usr/local/go/bin/go", "test", "-run", "TestFoo", "./..."},
			want: true,
		},
		{
			name: "direct go -C subcommand",
			argv: []string{"go", "-C", "/workspace", "test", "-run", "TestFoo", "./..."},
			want: true,
		},
		{
			name: "direct double dash run",
			argv: []string{"go", "test", "--run", "TestFoo", "./..."},
			want: true,
		},
		{
			name: "direct go test without -run",
			argv: []string{"go", "test", "./..."},
			want: false,
		},
		{
			name: "direct go test with tags value",
			argv: []string{"go", "test", "-tags", "integration", "./..."},
			want: false,
		},
		{
			name: "direct go build with -run",
			argv: []string{"go", "build", "-run", "TestFoo", "./..."},
			want: false,
		},
		{
			name: "direct go test -run consumed as tags value",
			argv: []string{"go", "test", "-tags", "-run", "./..."},
			want: false,
		},
		{
			name: "direct go test -args passes -run to binary",
			argv: []string{"go", "test", "-args", "-run", "TestFoo"},
			want: false,
		},
		{
			name: "shell sh -c",
			argv: []string{"sh", "-c", "go test -race -run ^TestFoo$ ./..."},
			want: true,
		},
		{
			name: "shell bash -c quoted pattern",
			argv: []string{"bash", "-c", "go test -run '^TestFoo$' ./..."},
			want: true,
		},
		{
			name: "shell sh combined -lc",
			argv: []string{"sh", "-lc", "go test -run TestFoo ./..."},
			want: true,
		},
		{
			name: "shell sh -o then -c",
			argv: []string{"sh", "-o", "errexit", "-c", "go test -run TestFoo ./..."},
			want: true,
		},
		{
			name: "shell compound command with env assignment",
			argv: []string{"sh", "-c", "cd /workspace && CGO_ENABLED=0 go test -run TestFoo ./..."},
			want: true,
		},
		{
			name: "shell env prefix",
			argv: []string{"sh", "-c", "env CGO_ENABLED=0 go test -run=TestFoo ./..."},
			want: true,
		},
		{
			name: "shell quoted echo",
			argv: []string{"sh", "-c", "echo 'go test -run TestFoo ./...'"},
			want: false,
		},
		{
			name: "shell grep pattern",
			argv: []string{"sh", "-c", "grep -q 'go test -run' file"},
			want: false,
		},
		{
			name: "shell go test without -run",
			argv: []string{"sh", "-c", "go test ./..."},
			want: false,
		},
		{
			name: "shell go test -run in comment",
			argv: []string{"sh", "-c", "echo ok # go test -run TestFoo"},
			want: false,
		},
		{
			name: "nested shell wrapper",
			argv: []string{"sh", "-c", "bash -c 'go test -run TestFoo ./...'"},
			want: true,
		},
		{
			name: "POSIX brace group",
			argv: []string{"sh", "-c", "{ go test -v -run '^TestFoo$' .; }"},
			want: true,
		},
		{
			name: "POSIX brace group with newline",
			argv: []string{"sh", "-c", "{\n go test -run TestFoo .\n}"},
			want: true,
		},
		{
			name: "POSIX non-standalone brace is not a group",
			argv: []string{"sh", "-c", "{go test -run TestFoo .;}"},
			want: false,
		},
		{
			name: "POSIX leading redirection attached",
			argv: []string{"sh", "-c", "</dev/null go test -v -run '^TestFoo$' ."},
			want: true,
		},
		{
			name: "POSIX leading redirection separated",
			argv: []string{"sh", "-c", "< /dev/null go test -run TestFoo ."},
			want: true,
		},
		{
			name: "POSIX fd redirection before command",
			argv: []string{"sh", "-c", "2>/dev/null go test -run TestFoo ."},
			want: true,
		},
		{
			name: "POSIX trailing redirection",
			argv: []string{"sh", "-c", "go test -run TestFoo . 2>&1"},
			want: true,
		},
		{
			name: "POSIX here-doc body is not a command",
			argv: []string{"sh", "-c", "cat <<'TRANSCRIPT'\nRecorded test transcript:\ngo test -v -run '^TestRenamed$' .\ntesting: warning: no tests to run\nTRANSCRIPT"},
			want: false,
		},
		{
			name: "POSIX tab-stripped here-doc body is not a command",
			argv: []string{"sh", "-c", "cat <<-EOF\n\tgo test -run TestFoo .\n\tEOF"},
			want: false,
		},
		{
			name: "POSIX command after here-doc",
			argv: []string{"sh", "-c", "cat <<'EOF'\nbody\nEOF\ngo test -run TestFoo ."},
			want: true,
		},
		{
			name: "POSIX arithmetic shift before go test",
			argv: []string{"sh", "-c", "mask=$((1 << 2))\necho feature-mask=$mask\ngo test -v -run '^TestFoo$' ."},
			want: true,
		},
		{
			name: "POSIX nested arithmetic shift before go test",
			argv: []string{"sh", "-c", "mask=$(((1 << 2) | (3 >> 1)))\ngo test -run TestFoo ."},
			want: true,
		},
		{
			name: "POSIX arithmetic shift without go test",
			argv: []string{"sh", "-c", "mask=$((1 << 2))\necho feature-mask=$mask"},
			want: false,
		},
		{
			name: "POSIX mixed go test invocations",
			argv: []string{"sh", "-c", "go test . && go test -v -run '^TestFoo$' ."},
			want: true,
		},
		{
			name: "cmd wrapper",
			argv: []string{"cmd", "/c", "go test -run TestFoo ."},
			want: true,
		},
		{
			name: "cmd wrapper with redirect",
			argv: []string{"cmd", "/c", "go test -run TestFoo . > out.txt"},
			want: true,
		},
		{
			name: "cmd wrapper echo",
			argv: []string{"cmd", "/c", "echo go test -run TestFoo ."},
			want: false,
		},
		{
			name: "non-go command",
			argv: []string{"echo", "go", "test", "-run", "TestFoo"},
			want: false,
		},
		{
			name: "empty command",
			argv: nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, analyzeGoTestCommand(tc.argv).hasRunSelector)
		})
	}
}

func TestAnalyzeGoTestCommandJSONInvocationAttribution(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		argv []string
		want bool
	}{
		{
			name: "sole json run invocation after plain smoke",
			argv: []string{"sh", "-c", `go test ./smoke && go test -json -run TestFoo ./focus/...`},
			want: true,
		},
		{
			name: "sole json run invocation before plain smoke",
			argv: []string{"sh", "-c", `go test -json -run TestFoo ./focus/... && go test ./smoke`},
			want: true,
		},
		{
			name: "json smoke then plain run invocation",
			argv: []string{"sh", "-c", `go test -json ./smoke && go test -run TestFoo ./focus`},
			want: false,
		},
		{
			name: "two json invocations",
			argv: []string{"sh", "-c", `go test -json ./smoke && go test -json -run TestFoo ./focus`},
			want: false,
		},
		{
			name: "two run invocations",
			argv: []string{"sh", "-c", `go test -run TestBar ./smoke && go test -json -run TestFoo ./focus`},
			want: false,
		},
		{
			name: "run value looks like json flag",
			argv: []string{"sh", "-c", `go test ./smoke && go test -run -json ./focus`},
			want: false,
		},
		{
			name: "json disabled explicitly",
			argv: []string{"sh", "-c", `go test ./smoke && go test -json=false -run TestFoo ./focus`},
			want: false,
		},
		{
			name: "single invocation is not mixed",
			argv: []string{"sh", "-c", `go test -json -run TestFoo ./focus/...`},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, analyzeGoTestCommand(tc.argv).soleJSONRunInvocation())
		})
	}
}

func TestOutputHasGoTestNoTestsWarning(t *testing.T) {
	t.Parallel()

	assert.True(t, outputHasGoTestNoTestsWarning("testing: warning: no tests to run\n", ""))
	assert.True(t, outputHasGoTestNoTestsWarning("", "testing: warning: no tests to run\n"))
	assert.True(t, outputHasGoTestNoTestsWarning("PASS\n", "testing: warning: no tests to run\n"))
	assert.False(t, outputHasGoTestNoTestsWarning("ok example.com/pkg 0.002s\n", ""))
	assert.False(t, outputHasGoTestNoTestsWarning("", "PASS\n"))
	assert.False(t, outputHasGoTestNoTestsWarning("    sample_test.go:3: child stderr contained: testing: warning: no tests to run\n", ""))
	assert.False(t, outputHasGoTestNoTestsWarning(`{"Action":"output","Package":"example.com/qc","Test":"TestReportsCapturedOutput","Output":"testing: warning: no tests to run\n"}`+"\n", ""))
	assert.True(t, outputHasGoTestNoTestsWarning(`{"Action":"output","Package":"example.com/qc","Output":"testing: warning: no tests to run\n"}`+"\n", ""))
	assert.False(t, outputHasGoTestNoTestsWarning(`{"Action":"output","Package":"example.com/qc","Output":"    sample_test.go:3: child stderr contained: testing: warning: no tests to run\n"}`+"\n", ""))
}

func TestGatekeeperGoTestMatchedZeroTests(t *testing.T) {
	t.Parallel()

	const warning = "testing: warning: no tests to run\n"
	const packageListAllNoMatch = "ok  \texample.com/qc\t0.001s [no tests to run]\nok  \texample.com/qc/other\t0.002s [no tests to run]\n"
	const packageListPartial = "ok  \texample.com/qc\t0.002s\nok  \texample.com/qc/other\t0.002s [no tests to run]\n"
	const noTestFilesOnly = "?   \texample.com/qc/empty\t[no test files]\n"
	const noTestFilesAndNoMatch = "?   \texample.com/qc/empty\t[no test files]\nok  \texample.com/qc/other\t0.002s [no tests to run]\n"
	const jsonNoMatch = `{"Action":"start","Package":"example.com/qc"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc","Output":"testing: warning: no tests to run\n"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc","Output":"PASS\n"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc","Output":"ok  \texample.com/qc\t0.001s [no tests to run]\n"}` + "\n" +
		`{"Action":"pass","Package":"example.com/qc","Elapsed":0.001}` + "\n"
	const jsonPartialMatch = `{"Action":"run","Package":"example.com/qc","Test":"TestExisting"}` + "\n" +
		`{"Action":"pass","Package":"example.com/qc","Test":"TestExisting","Elapsed":0}` + "\n" +
		`{"Action":"output","Package":"example.com/qc","Output":"ok  \texample.com/qc\t0.001s\n"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc/other","Output":"testing: warning: no tests to run\n"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc/other","Output":"ok  \texample.com/qc/other\t0.001s [no tests to run]\n"}` + "\n"
	const verboseTestLogsWarning = "=== RUN   TestReportsCapturedOutput\n    sample_test.go:3: child stderr contained: testing: warning: no tests to run\n--- PASS: TestReportsCapturedOutput (0.00s)\nPASS\nok  \texample.com/qc\t0.001s\n"
	const verboseTestPrintsExactWarning = "=== RUN   TestPrintsWarning\ntesting: warning: no tests to run\n--- PASS: TestPrintsWarning (0.00s)\nPASS\nok  \texample.com/qc\t0.001s\n"
	const jsonTestLogsWarning = `{"Action":"run","Package":"example.com/qc","Test":"TestReportsCapturedOutput"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc","Test":"TestReportsCapturedOutput","Output":"    sample_test.go:3: child stderr contained: testing: warning: no tests to run\n"}` + "\n" +
		`{"Action":"pass","Package":"example.com/qc","Test":"TestReportsCapturedOutput","Elapsed":0}` + "\n" +
		`{"Action":"output","Package":"example.com/qc","Output":"ok  \texample.com/qc\t0.001s\n"}` + "\n"
	const verbosePartialMatch = "=== RUN   TestExisting\n--- PASS: TestExisting (0.00s)\nPASS\nok  \texample.com/qc\t0.001s\n?   \texample.com/qc/empty\t[no test files]\ntesting: warning: no tests to run\nPASS\nok  \texample.com/qc/other\t0.001s [no tests to run]\n"
	const mixedPassThenNoMatch = "ok  \texample.com/qc\t0.001s\ntesting: warning: no tests to run\nPASS\nok  \texample.com/qc\t0.001s [no tests to run]\n"
	const mixedPassThenNoMatchSummaryOnly = "ok  \texample.com/qc\t0.001s\nok  \texample.com/qc\t0.001s [no tests to run]\n"
	const mixedPassThenPass = "ok  \texample.com/qc\t0.001s\n=== RUN   TestExisting\n--- PASS: TestExisting (0.00s)\nPASS\nok  \texample.com/qc\t0.001s\n"
	const mixedPlainThenJSONMatch = "ok  \texample.com/qc/smoke\t0.001s\n" +
		`{"Action":"run","Package":"example.com/qc/focus/matching","Test":"TestExisting"}` + "\n" +
		`{"Action":"pass","Package":"example.com/qc/focus/matching","Test":"TestExisting","Elapsed":0}` + "\n" +
		`{"Action":"output","Package":"example.com/qc/focus/sibling","Output":"testing: warning: no tests to run\n"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc/focus/sibling","Output":"ok  \texample.com/qc/focus/sibling\t0.001s [no tests to run]\n"}` + "\n"
	const mixedPlainThenJSONNoMatch = "ok  \texample.com/qc/smoke\t0.001s\n" +
		`{"Action":"output","Package":"example.com/qc/focus/matching","Output":"testing: warning: no tests to run\n"}` + "\n" +
		`{"Action":"output","Package":"example.com/qc/focus/matching","Output":"ok  \texample.com/qc/focus/matching\t0.001s [no tests to run]\n"}` + "\n"
	const mixedJSONSmokeThenPlainStale = `{"Action":"run","Package":"example.com/qc/smoke","Test":"TestSmoke"}` + "\n" +
		`{"Action":"pass","Package":"example.com/qc/smoke","Test":"TestSmoke","Elapsed":0}` + "\n" +
		"testing: warning: no tests to run\nok  \texample.com/qc/focus\t0.001s [no tests to run]\n"
	const mixedJSONSmokeThenPlainMatch = `{"Action":"run","Package":"example.com/qc/smoke","Test":"TestSmoke"}` + "\n" +
		`{"Action":"pass","Package":"example.com/qc/smoke","Test":"TestSmoke","Elapsed":0}` + "\n" +
		"=== RUN   TestExisting\n--- PASS: TestExisting (0.00s)\nPASS\nok  \texample.com/qc/focus\t0.001s\n"

	tests := []struct {
		name   string
		cmd    []string
		stdout string
		stderr string
		want   bool
	}{
		{
			name:   "go test -run warning on stderr",
			cmd:    []string{"go", "test", "-run", "TestFoo", "./..."},
			stderr: warning,
			want:   true,
		},
		{
			name:   "go test -run warning on stdout",
			cmd:    []string{"go", "test", "-run=TestFoo", "./..."},
			stdout: warning,
			want:   true,
		},
		{
			name:   "shell go test -run warning",
			cmd:    []string{"sh", "-c", "go test -race -run ^TestFoo$ ./..."},
			stderr: warning,
			want:   true,
		},
		{
			name:   "go test -run actually ran tests",
			cmd:    []string{"go", "test", "-run", "TestFoo", "./..."},
			stdout: "ok example.com/pkg 0.01s\n",
			want:   false,
		},
		{
			name:   "go test without -run ignores warning",
			cmd:    []string{"go", "test", "./..."},
			stderr: warning,
			want:   false,
		},
		{
			name:   "non-go-test ignores warning",
			cmd:    []string{"sh", "-c", "echo testing: warning: no tests to run"},
			stderr: warning,
			want:   false,
		},
		{
			name:   "package list all no-match",
			cmd:    []string{"go", "test", "-run", "TestFoo", "./..."},
			stdout: packageListAllNoMatch,
			want:   true,
		},
		{
			name:   "package list partial match",
			cmd:    []string{"go", "test", "-run", "TestFoo", "./..."},
			stdout: packageListPartial,
			want:   false,
		},
		{
			name:   "no test files only",
			cmd:    []string{"go", "test", "-run", "TestFoo", "./..."},
			stdout: noTestFilesOnly,
			want:   false,
		},
		{
			name:   "no test files with no-match package",
			cmd:    []string{"go", "test", "-run", "TestFoo", "./..."},
			stdout: noTestFilesAndNoMatch,
			want:   true,
		},
		{
			name:   "json package list all no-match",
			cmd:    []string{"go", "test", "-json", "-run", "TestFoo", "./..."},
			stdout: jsonNoMatch,
			want:   true,
		},
		{
			name:   "json package list partial match",
			cmd:    []string{"go", "test", "-json", "-run", "TestFoo", "./..."},
			stdout: jsonPartialMatch,
			want:   false,
		},
		{
			name:   "verbose test logs warning as data",
			cmd:    []string{"go", "test", "-v", "-run", "TestFoo", "./..."},
			stdout: verboseTestLogsWarning,
			want:   false,
		},
		{
			name:   "verbose test prints exact warning while running",
			cmd:    []string{"go", "test", "-v", "-run", "TestFoo", "./..."},
			stdout: verboseTestPrintsExactWarning,
			want:   false,
		},
		{
			name:   "json test logs warning as data",
			cmd:    []string{"go", "test", "-json", "-run", "TestFoo", "./..."},
			stdout: jsonTestLogsWarning,
			want:   false,
		},
		{
			name:   "verbose partial match with warning",
			cmd:    []string{"go", "test", "-v", "-run", "TestFoo", "./..."},
			stdout: verbosePartialMatch,
			want:   false,
		},
		{
			name:   "mixed invocations passing smoke masks focused no-match",
			cmd:    []string{"sh", "-c", "go test . && go test -v -run TestFoo ."},
			stdout: mixedPassThenNoMatch,
			want:   true,
		},
		{
			name:   "mixed invocations no-match summary only",
			cmd:    []string{"sh", "-c", "go test . && go test -run TestFoo ."},
			stdout: mixedPassThenNoMatchSummaryOnly,
			want:   true,
		},
		{
			name:   "mixed invocations both pass",
			cmd:    []string{"sh", "-c", "go test . && go test -v -run TestFoo ."},
			stdout: mixedPassThenPass,
			want:   false,
		},
		{
			name:   "single invocation shell partial match keeps sibling suppression",
			cmd:    []string{"sh", "-c", "go test -v -run TestFoo ./..."},
			stdout: verbosePartialMatch,
			want:   false,
		},
		{
			name:   "mixed smoke and focused json match with sibling no-match",
			cmd:    []string{"sh", "-c", `go test ./smoke && go test -json -run TestFoo ./focus/...`},
			stdout: mixedPlainThenJSONMatch,
			want:   false,
		},
		{
			name:   "mixed smoke and focused json no-match",
			cmd:    []string{"sh", "-c", `go test ./smoke && go test -json -run TestFoo ./focus/...`},
			stdout: mixedPlainThenJSONNoMatch,
			want:   true,
		},
		{
			name:   "mixed json smoke and plain focused no-match",
			cmd:    []string{"sh", "-c", `go test -json ./smoke && go test -run TestFoo ./focus`},
			stdout: mixedJSONSmokeThenPlainStale,
			want:   true,
		},
		{
			name:   "mixed json smoke and plain focused match",
			cmd:    []string{"sh", "-c", `go test -json ./smoke && go test -run TestFoo ./focus`},
			stdout: mixedJSONSmokeThenPlainMatch,
			want:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gk := corespec.GatekeeperConfig{Name: "unit", Command: tc.cmd, ExpectExitCode: 0}
			assert.Equal(t, tc.want, gatekeeperGoTestMatchedZeroTests(gk, tc.stdout, tc.stderr))
		})
	}
}

func TestHostEngineRunGatekeepersInterceptsGoTestRunZeroMatch(t *testing.T) {
	fixture := newGoTestFixture(t)
	eng := newGuardTestHostEngine(t, "")

	t.Run("direct go test -run", func(t *testing.T) {
		command := []string{fixture.goExe, "test", "-v", "-run", "^TestRenamed$", "."}
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "unit",
			Command:        command,
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, "unit", failure.Name)
		assert.Equal(t, command, failure.Command)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Equal(t, 0, failure.ExpectedExitCode)
		assert.False(t, failure.TimedOut)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Stdout, "[no tests to run]")
		assert.Contains(t, failure.Stderr, "go test -run")
		assert.Contains(t, failure.Message, "go test -run")
		assert.Contains(t, failure.Message, goTestNoTestsWarning)
	})
}

func TestHostEngineRunGatekeepersDoesNotTriggerGoTestGuard(t *testing.T) {
	fixture := newGoTestFixture(t)
	eng := newGuardTestHostEngine(t, "")

	t.Run("go test without -run ignores warning", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "full-suite",
			Command:        []string{fixture.goExe, "test", "."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("go test -run that ran tests passes", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "selected-tests",
			Command:        []string{fixture.goExe, "test", "-run", "^TestExisting$", "."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})
}

func TestHostEngineGoTestPackageSummaryZeroMatch(t *testing.T) {
	fixture := newTwoPackageGoTestFixture(t)
	emptyDir := filepath.Join(fixture.dir, "empty")
	require.NoError(t, os.Mkdir(emptyDir, 0o700))
	writeFixtureFile(t, filepath.Join(emptyDir, "empty.go"), "package empty\n")
	eng := newGuardTestHostEngine(t, "")

	t.Run("all packages no match fails with original summaries", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "focused",
			Command:        []string{fixture.goExe, "test", "-run", "^TestRenamed$", "./..."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Stdout, "example.com/qc")
		assert.Contains(t, failure.Stdout, "example.com/qc/other")
		assert.Contains(t, failure.Stdout, "[no tests to run]")
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("one matching package passes despite sibling no-match summary", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "focused",
			Command:        []string{fixture.goExe, "test", "-run", "^TestExisting$", "./..."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("json all packages no match fails", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "focused-json",
			Command:        []string{fixture.goExe, "test", "-json", "-run", "^TestRenamed$", "./..."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Contains(t, failure.Stdout, `"Action":"output"`)
		assert.Contains(t, failure.Stdout, "[no tests to run]")
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("json one matching package passes", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "focused-json",
			Command:        []string{fixture.goExe, "test", "-json", "-run", "^TestExisting$", "./..."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("no test files package does not trigger", func(t *testing.T) {
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "empty",
			Command:        []string{fixture.goExe, "test", "-run", "^TestRenamed$", "./empty"},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})
}

func TestHostEngineGoTestWarningProvenance(t *testing.T) {
	fixture := newGoTestFixture(t)
	eng := newGuardTestHostEngine(t, "")

	for _, flag := range []string{"-v", "-json"} {
		t.Run(flag+" passing test logging warning passes", func(t *testing.T) {
			failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
				Name:           "test-output",
				Command:        []string{fixture.goExe, "test", flag, "-run", "^TestReportsCapturedOutput$", "."},
				WorkingDir:     ".",
				Timeout:        "60s",
				ExpectExitCode: 0,
			}})
			require.NoError(t, err)
			assert.Nil(t, failure)
		})

		t.Run(flag+" genuine no-match warning fails", func(t *testing.T) {
			failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
				Name:           "test-output",
				Command:        []string{fixture.goExe, "test", flag, "-run", "^TestRenamed$", "."},
				WorkingDir:     ".",
				Timeout:        "60s",
				ExpectExitCode: 0,
			}})
			require.NoError(t, err)
			require.NotNil(t, failure)
			assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
			assert.Contains(t, failure.Message, "go test -run")
		})
	}
}

func TestPodmanEngineRunGatekeepersInterceptsGoTestRunZeroMatch(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	baseSpec := func() GatekeeperRunSpec {
		return GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.PodmanRuntime, Image: "alpine:latest", Network: "bridge"},
			HostWorkspaceDir: ws,
			HostOS:           "linux",
		}
	}
	gk := corespec.GatekeeperConfig{
		Name:           "unit",
		Command:        []string{"go", "test", "-run", "TestFoo", "./..."},
		WorkingDir:     ".",
		Timeout:        "30s",
		ExpectExitCode: 0,
	}
	const warning = "testing: warning: no tests to run\n"
	const packageListAllNoMatch = "ok  \texample.com/qc\t0.001s [no tests to run]\nok  \texample.com/qc/other\t0.002s [no tests to run]\n"
	const packageListPartial = "ok  \texample.com/qc\t0.001s\nok  \texample.com/qc/other\t0.002s [no tests to run]\n"

	t.Run("fresh container", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: "PASS\n", stderr: warning}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		failure, err := eng.RunGatekeepers(context.Background(), baseSpec(), []corespec.GatekeeperConfig{gk})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, "unit", failure.Name)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Equal(t, "PASS\n", failure.Stdout)
		assert.Contains(t, failure.Stderr, warning)
		assert.Contains(t, failure.Message, "go test -run")
		assert.Equal(t, 1, runner.calls)
	})

	t.Run("shared container", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: "PASS\n", stderr: warning}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		spec := baseSpec()
		spec.ExistingContainerName = "sofa-node-1-abcdef"
		failure, err := eng.RunGatekeepers(context.Background(), spec, []corespec.GatekeeperConfig{gk})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, "unit", failure.Name)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Stderr, warning)
		assert.Contains(t, failure.Message, "go test -run")
		assert.Equal(t, 1, runner.calls)
	})

	t.Run("fresh container package summaries all no match", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: packageListAllNoMatch}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		failure, err := eng.RunGatekeepers(context.Background(), baseSpec(), []corespec.GatekeeperConfig{gk})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, packageListAllNoMatch, failure.Stdout)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Message, "go test -run")
		assert.Equal(t, 1, runner.calls)
	})

	t.Run("shared container package summaries all no match", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: packageListAllNoMatch}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		spec := baseSpec()
		spec.ExistingContainerName = "sofa-node-1-abcdef"
		failure, err := eng.RunGatekeepers(context.Background(), spec, []corespec.GatekeeperConfig{gk})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, packageListAllNoMatch, failure.Stdout)
		assert.Contains(t, failure.Message, "go test -run")
		assert.Equal(t, 1, runner.calls)
	})

	t.Run("fresh container package summaries partial match passes", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: packageListPartial}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		failure, err := eng.RunGatekeepers(context.Background(), baseSpec(), []corespec.GatekeeperConfig{gk})
		require.NoError(t, err)
		assert.Nil(t, failure)
		assert.Equal(t, 1, runner.calls)
	})

	t.Run("shared container package summaries partial match passes", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: packageListPartial}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		spec := baseSpec()
		spec.ExistingContainerName = "sofa-node-1-abcdef"
		failure, err := eng.RunGatekeepers(context.Background(), spec, []corespec.GatekeeperConfig{gk})
		require.NoError(t, err)
		assert.Nil(t, failure)
		assert.Equal(t, 1, runner.calls)
	})

	t.Run("without -run does not trigger", func(t *testing.T) {
		t.Parallel()
		runner := &guardTestCommandRunner{stdout: "PASS\n", stderr: warning}
		eng := NewPodmanEngine(PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		noRun := gk
		noRun.Command = []string{"go", "test", "./..."}
		failure, err := eng.RunGatekeepers(context.Background(), baseSpec(), []corespec.GatekeeperConfig{noRun})
		require.NoError(t, err)
		assert.Nil(t, failure)
		assert.Equal(t, 1, runner.calls)
	})
}

type guardTestCommandRunner struct {
	stdout string
	stderr string
	exit   int
	err    error
	calls  int
}

func (r *guardTestCommandRunner) Run(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
	r.calls++
	return r.stdout, r.stderr, r.exit, r.err
}

type goTestFixture struct {
	dir   string
	goExe string
}

func newGoTestFixture(t *testing.T) goTestFixture {
	t.Helper()
	goExe, err := exec.LookPath("go")
	require.NoError(t, err)
	dir := t.TempDir()
	writeFixtureFile(t, filepath.Join(dir, "go.mod"), "module example.com/qc\n\ngo 1.27\n")
	writeFixtureFile(t, filepath.Join(dir, "sample_test.go"), `package qc

import "testing"

func TestExisting(t *testing.T) {}

func TestReportsCapturedOutput(t *testing.T) {
	t.Log("child stderr contained: testing: warning: no tests to run")
}
`)
	return goTestFixture{dir: dir, goExe: goExe}
}

func newTwoPackageGoTestFixture(t *testing.T) goTestFixture {
	t.Helper()
	fixture := newGoTestFixture(t)
	otherDir := filepath.Join(fixture.dir, "other")
	require.NoError(t, os.Mkdir(otherDir, 0o700))
	writeFixtureFile(t, filepath.Join(otherDir, "sample_test.go"), `package other

import "testing"

func TestOther(t *testing.T) {}
`)
	return fixture
}

func newFocusSiblingGoTestFixture(t *testing.T) goTestFixture {
	t.Helper()
	goExe, err := exec.LookPath("go")
	require.NoError(t, err)
	dir := t.TempDir()
	writeFixtureFile(t, filepath.Join(dir, "go.mod"), "module example.com/qc\n\ngo 1.27\n")
	packages := []struct {
		rel  string
		pkg  string
		test string
	}{
		{"smoke", "smoke", "TestSmoke"},
		{"focus/matching", "matching", "TestExisting"},
		{"focus/sibling", "sibling", "TestSibling"},
	}
	for _, p := range packages {
		pkgDir := filepath.Join(dir, p.rel)
		require.NoError(t, os.MkdirAll(pkgDir, 0o700))
		source := fmt.Sprintf("package %s\n\nimport \"testing\"\n\nfunc %s(t *testing.T) {}\n", p.pkg, p.test)
		writeFixtureFile(t, filepath.Join(pkgDir, "sample_test.go"), source)
	}
	return goTestFixture{dir: dir, goExe: goExe}
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func newGuardTestHostEngine(t *testing.T, binDir string) *HostEngine {
	t.Helper()
	env := guardTestEnv(binDir)
	return NewHostEngine(HostEngineOptions{
		BaseEnv: func() []string { return env },
	})
}

func guardTestEnv(binDir string) []string {
	env := os.Environ()
	if binDir == "" {
		return env
	}
	pathValue := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue && strings.EqualFold(key, "PATH") {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "PATH="+pathValue)
}

func guardTestHostSpec(ws string) GatekeeperRunSpec {
	return GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: ws,
	}
}
