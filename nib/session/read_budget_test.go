package session

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

func TestCappedReadOnlyBucket_RotatingReadsWarnAndBlockAt35(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	commands := []string{
		"sed -n '1,100p' internal/actor/actor.go",
		"rg foo internal/actor",
		"sed -n '101,200p' internal/actor/actor.go",
		"git status",
	}
	warnCount := 0
	for call := 1; call <= DefaultReadOnlyCallCap; call++ {
		cmd := commands[(call-1)%len(commands)]
		allow, deny, probation := bucket.Admit(runtime.ToolCategoryExec, "shell", cmd)
		if !allow || deny != "" || probation {
			t.Fatalf("call %d: expected admission, got allow=%v deny=%q probation=%v", call, allow, deny, probation)
		}
		advisory, mutated := bucket.Settle(true, "snap-1", cmd, false)
		if mutated {
			t.Fatalf("call %d: expected unchanged snapshot", call)
		}
		remaining := DefaultReadOnlyCallCap - call
		if remaining >= 1 && remaining <= DefaultReadOnlySoftWarnTokens {
			want := fmt.Sprintf(
				"[HARNESS BUDGET] Read-only exploration quota remaining: %d/%d",
				remaining,
				DefaultReadOnlyCallCap,
			)
			if !strings.Contains(advisory, want) {
				t.Fatalf("call %d: expected advisory containing %q, got %q", call, want, advisory)
			}
			warnCount++
			continue
		}
		if advisory != "" {
			t.Fatalf("call %d: expected no advisory, got %q", call, advisory)
		}
	}
	if warnCount != DefaultReadOnlySoftWarnTokens {
		t.Fatalf("expected %d soft warnings, got %d", DefaultReadOnlySoftWarnTokens, warnCount)
	}
	if got := bucket.Tokens(); got != 0 {
		t.Fatalf("expected zero tokens after cap, got %d", got)
	}
	if got := bucket.CallsSinceLastMutation(); got != DefaultReadOnlyCallCap {
		t.Fatalf("expected %d calls since mutation, got %d", DefaultReadOnlyCallCap, got)
	}
	allow, deny, probation := bucket.Admit(
		runtime.ToolCategoryExec,
		"shell",
		"head -n 20 go.mod",
	)
	if allow || !strings.Contains(deny, "BLOCKED") || probation {
		t.Fatalf("expected hard block on call 36, got allow=%v deny=%q probation=%v", allow, deny, probation)
	}
}

func TestCappedReadOnlyBucket_CompoundPureReadDoesNotBurnProbationPass(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")

	const compoundRead = "cd internal/actor && ENV=1 sed -n '1,80p' actor.go"
	for i := 0; i < 3; i++ {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", compoundRead)
		if allow || !strings.Contains(deny, "BLOCKED") || consumed {
			t.Fatalf("compound pure read %d: want fast block without probation, got allow=%v deny=%q consumed=%v", i+1, allow, deny, consumed)
		}
		if got := bucket.ProbationUsed(); got != 0 {
			t.Fatalf("compound pure read %d: expected probationUsed=0, got %d", i+1, got)
		}
	}

	const verifier = "cd internal/actor && go test ./..."
	allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", verifier)
	if !allow || deny != "" || !consumed {
		t.Fatalf("verifier: want probation admission, got allow=%v deny=%q consumed=%v", allow, deny, consumed)
	}
	if got := bucket.ProbationUsed(); got != 1 {
		t.Fatalf("expected probationUsed=1 while verifier is admitted, got %d", got)
	}
	advisory, mutated := bucket.Settle(true, "snap-1", verifier, false)
	if advisory != "" || mutated {
		t.Fatalf("verifier settle: want no advisory and no mutation, got advisory=%q mutated=%v", advisory, mutated)
	}
	if got := bucket.Tokens(); got != DefaultVerifierRefillTokens {
		t.Fatalf("expected verifier refill to %d tokens, got %d", DefaultVerifierRefillTokens, got)
	}
	if got := bucket.ProbationUsed(); got != 0 {
		t.Fatalf("expected verifier to reset probation, got %d", got)
	}
	if got := bucket.CallsSinceLastMutation(); got != DefaultReadOnlyCallCap {
		t.Fatalf("verifier refill must not reset callsSinceLastMutation: want %d, got %d", DefaultReadOnlyCallCap, got)
	}
}

func TestCappedReadOnlyBucket_VerifierRefillsOncePerSnapshotAndNoOpWriteDoesNotRefill(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")

	const verifier = "go test ./..."
	admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", "snap-1", verifier)
	if got := bucket.Tokens(); got != DefaultVerifierRefillTokens {
		t.Fatalf("first verifier: expected %d tokens, got %d", DefaultVerifierRefillTokens, got)
	}
	admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", "snap-1", verifier)
	if got := bucket.Tokens(); got != DefaultVerifierRefillTokens-1 {
		t.Fatalf("second verifier on same digest: expected %d tokens, got %d", DefaultVerifierRefillTokens-1, got)
	}

	for i := 0; i < DefaultVerifierRefillTokens-1; i++ {
		cmd := fmt.Sprintf("sed -n '%d,%dp' internal/actor/actor.go", 1000+i*10, 1009+i*10)
		admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", "snap-1", cmd)
	}
	if got := bucket.Tokens(); got != 0 {
		t.Fatalf("expected drained tokens after second verifier, got %d", got)
	}
	callsBeforeWrite := bucket.CallsSinceLastMutation()

	allow, deny, _ := bucket.Admit(runtime.ToolCategoryWrite, "apply_patch", "")
	if !allow || deny != "" {
		t.Fatalf("write at zero tokens must be admitted, got allow=%v deny=%q", allow, deny)
	}
	advisory, mutated := bucket.Settle(true, "snap-1", "", false)
	if advisory != "" || mutated {
		t.Fatalf("no-op write: want no advisory/mutation, got advisory=%q mutated=%v", advisory, mutated)
	}
	if got := bucket.Tokens(); got != 0 {
		t.Fatalf("no-op write must not refill tokens, got %d", got)
	}
	if got := bucket.CallsSinceLastMutation(); got != callsBeforeWrite+1 {
		t.Fatalf("no-op write must still count as no mutation: want %d, got %d", callsBeforeWrite+1, got)
	}

	advisory, mutated = bucket.Settle(true, "snap-2", "", false)
	if advisory != "" || !mutated {
		t.Fatalf("digest change: want mutation, got advisory=%q mutated=%v", advisory, mutated)
	}
	if got := bucket.Tokens(); got != DefaultReadOnlyCallCap {
		t.Fatalf("digest change must refill exactly to cap %d, got %d", DefaultReadOnlyCallCap, got)
	}
	if got := bucket.CallsSinceLastMutation(); got != 0 {
		t.Fatalf("digest change must reset callsSinceLastMutation, got %d", got)
	}

	admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", "snap-2", verifier)
	if got := bucket.Tokens(); got != DefaultReadOnlyCallCap {
		t.Fatalf("verifier refill must remain capped at %d, got %d", DefaultReadOnlyCallCap, got)
	}
}

func TestCappedReadOnlyBucket_PythonReadBypassLockedAfterTwoProbationPasses(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")

	const pythonRead = `python3 -c "print(open('a.go').read())"`
	if got := ClassifyShellCommand(pythonRead); got != ShellCommandUnknown {
		t.Fatalf("python read must be unknown, got %v", got)
	}
	for pass := 1; pass <= DefaultProbationPassesPerDigest; pass++ {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", pythonRead)
		if !allow || deny != "" || !consumed {
			t.Fatalf("probation pass %d: want consumed admission, got allow=%v deny=%q consumed=%v", pass, allow, deny, consumed)
		}
		if got := bucket.ProbationUsed(); got != pass {
			t.Fatalf("probation pass %d: expected probationUsed=%d, got %d", pass, pass, got)
		}
		advisory, mutated := bucket.Settle(true, "snap-1", pythonRead, false)
		if advisory != "" || mutated {
			t.Fatalf("probation pass %d settle: want no advisory/mutation, got advisory=%q mutated=%v", pass, advisory, mutated)
		}
		if got := bucket.Tokens(); got != 0 {
			t.Fatalf("probation pass %d: expected tokens=0, got %d", pass, got)
		}
	}

	for _, preview := range []string{pythonRead, "rg foo .", "grep foo bar 2>/dev/null"} {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", preview)
		if allow || !strings.Contains(deny, "BLOCKED") || consumed {
			t.Fatalf("preview %q: expected probation lock, got allow=%v deny=%q consumed=%v", preview, allow, deny, consumed)
		}
	}
	// A fresh verifier on this digest still has the one-shot escape hatch.
	if allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", "go test ./..."); !allow || deny != "" || consumed {
		t.Fatalf("fresh verifier under probation lock must be allowed: allow=%v deny=%q consumed=%v", allow, deny, consumed)
	}
	if allow, deny, _ := bucket.Admit(runtime.ToolCategoryWrite, "apply_patch", ""); !allow || deny != "" {
		t.Fatalf("write must remain allowed under probation lock, got allow=%v deny=%q", allow, deny)
	}
	if allow, deny, _ := bucket.Admit(runtime.ToolCategoryUnspecified, ToolSofaCheckpoint, ""); !allow || deny != "" {
		t.Fatalf("protocol tool must remain allowed under probation lock, got allow=%v deny=%q", allow, deny)
	}
}

func TestCappedReadOnlyBucket_ReadOnlyRolesAndProtocolToolsExempt(t *testing.T) {
	sessions := []struct {
		role           string
		permissionMode string
	}{
		{role: "qc"},
		{role: "expert1"},
		{role: "EXPERT2"},
		{role: "qc-negotiation"},
		{role: "worker", permissionMode: "read_only"},
		{role: "worker", permissionMode: "READ_ONLY"},
	}
	for _, tc := range sessions {
		if !IsExemptSession(tc.role, tc.permissionMode) {
			t.Fatalf("expected role=%q permissionMode=%q to be exempt", tc.role, tc.permissionMode)
		}
		bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, tc.role, tc.permissionMode)
		if !bucket.IsExemptSession(tc.role, tc.permissionMode) {
			t.Fatalf("bucket method must report exemption for role=%q permissionMode=%q", tc.role, tc.permissionMode)
		}
		for i := 0; i < 200; i++ {
			allow, deny, consumed := bucket.Admit(runtime.ToolCategoryRead, "Read", "")
			if !allow || deny != "" || consumed {
				t.Fatalf("exempt session role=%q mode=%q call %d denied: allow=%v deny=%q consumed=%v", tc.role, tc.permissionMode, i+1, allow, deny, consumed)
			}
			advisory, mutated := bucket.Settle(true, fmt.Sprintf("snap-%d", i), "sed -n '1,10p' file", false)
			if advisory != "" || mutated {
				t.Fatalf("exempt session role=%q mode=%q call %d mutated: advisory=%q mutated=%v", tc.role, tc.permissionMode, i+1, advisory, mutated)
			}
		}
		if got := bucket.Tokens(); got != DefaultReadOnlyCallCap {
			t.Fatalf("exempt session role=%q mode=%q changed tokens to %d", tc.role, tc.permissionMode, got)
		}
	}
	if IsExemptSession("worker", "") {
		t.Fatal("writable worker session must not be exempt")
	}

	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")
	protocolTools := []string{
		ToolSofaCheckpoint,
		ToolSofaCompleteWork,
		ToolSofaRequestDecision,
		ToolSofaPostMessage,
		ToolSofaPause,
		ToolSofaPauseForHuman,
		ToolSofaEscalate,
		ToolSofaQCSubmitVerdict,
		"sofa_qc_report_issue",
		ToolSofaQCRespondReview,
		ToolSofaQCResolveDisputes,
		ArbitratorOpinionToolName,
	}
	for _, tool := range protocolTools {
		if !IsExemptProtocolTool(tool) || !bucket.IsExemptProtocolTool(tool) {
			t.Fatalf("protocol tool %q must be exempt", tool)
		}
		for i := 0; i < 3; i++ {
			allow, deny, consumed := bucket.Admit(runtime.ToolCategoryUnspecified, tool, "")
			if !allow || deny != "" || consumed {
				t.Fatalf("protocol tool %q at zero tokens denied: allow=%v deny=%q consumed=%v", tool, allow, deny, consumed)
			}
			advisory, mutated := bucket.Settle(true, "snap-1", "", true)
			if advisory != "" || mutated {
				t.Fatalf("protocol tool %q settle must be no-op, got advisory=%q mutated=%v", tool, advisory, mutated)
			}
		}
	}
	if got := bucket.Tokens(); got != 0 {
		t.Fatalf("protocol tools must not change tokens at zero, got %d", got)
	}
}

func TestCappedReadOnlyBucket_ReadArgumentsNeverTriggerVerifierRefill(t *testing.T) {
	readPreviews := []string{
		"rg pytest .",
		"cat scripts/check-go-quality.go",
		"git log --grep=vitest",
	}
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")

	for _, preview := range readPreviews {
		if got := ClassifyShellCommand(preview); got != ShellCommandPureRead {
			t.Fatalf("ClassifyShellCommand(%q) = %v, want PureRead", preview, got)
		}
		key, ok := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, preview)
		if !ok || !strings.HasPrefix(key, "exec:") {
			t.Fatalf("BuildCanonicalReadKey(%q) = (%q, %v), want exec key", preview, key, ok)
		}
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", preview)
		if allow || !strings.Contains(deny, "BLOCKED") || consumed {
			t.Fatalf("Admit(%q): want fast block without probation, got allow=%v deny=%q consumed=%v", preview, allow, deny, consumed)
		}
		if got := bucket.ProbationUsed(); got != 0 {
			t.Fatalf("Admit(%q): probationUsed = %d, want 0", preview, got)
		}
		advisory, mutated := bucket.Settle(true, "snap-1", preview, false)
		if advisory != "" || mutated || bucket.Tokens() != 0 || bucket.VerifierUsedAtDigest() != "" {
			t.Fatalf(
				"Settle(%q): read argument must not refill: advisory=%q mutated=%v tokens=%d verifierDigest=%q",
				preview,
				advisory,
				mutated,
				bucket.Tokens(),
				bucket.VerifierUsedAtDigest(),
			)
		}
	}

	const verifier = "cd internal/actor && go test ./..."
	allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", verifier)
	if !allow || deny != "" || !consumed {
		t.Fatalf("verifier after read arguments: want probation admission, got allow=%v deny=%q consumed=%v", allow, deny, consumed)
	}
	bucket.Settle(true, "snap-1", verifier, false)
	if got := bucket.Tokens(); got != DefaultVerifierRefillTokens {
		t.Fatalf("actual verifier must still refill to %d, got %d", DefaultVerifierRefillTokens, got)
	}
}

func TestCappedReadOnlyBucket_QuotedPrefixesDoNotSpendProbation(t *testing.T) {
	readPreviews := []string{
		"cd repo && ENV='two words' sed -n '1,80p' file",
		"git -C 'my repo' status",
	}
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")

	for _, preview := range readPreviews {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", preview)
		if allow || !strings.Contains(deny, "BLOCKED") || consumed {
			t.Fatalf("Admit(%q): want fast block without probation, got allow=%v deny=%q consumed=%v", preview, allow, deny, consumed)
		}
		if got := bucket.ProbationUsed(); got != 0 {
			t.Fatalf("Admit(%q): probationUsed = %d, want 0", preview, got)
		}
	}

	const writeCompound = "go test ./... && ENV='two words' sed -i 's/a/b/' file"
	if got := ClassifyShellCommand(writeCompound); got != ShellCommandUnknown {
		t.Fatalf("ClassifyShellCommand(%q) = %v, want Unknown", writeCompound, got)
	}
	allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", writeCompound)
	if !allow || deny != "" || consumed {
		t.Fatalf("compound write at zero tokens: want direct write admission without probation, got allow=%v deny=%q consumed=%v", allow, deny, consumed)
	}
	advisory, mutated := bucket.Settle(true, "snap-1", writeCompound, false)
	if advisory != "" || mutated || bucket.Tokens() != 0 || bucket.VerifierUsedAtDigest() != "" {
		t.Fatalf(
			"compound write must not refill as verifier: advisory=%q mutated=%v tokens=%d verifierDigest=%q",
			advisory,
			mutated,
			bucket.Tokens(),
			bucket.VerifierUsedAtDigest(),
		)
	}
}

func TestSnapshotReadDedup_WarnsOnSecondBlocksOnThirdResetsOnMutation(t *testing.T) {
	var dedup SnapshotReadDedup
	dedup.OnDigestChanged("snap-1")
	keyA, okA := BuildCanonicalReadKey(
		runtime.ToolCategoryRead,
		"Read",
		[]byte(`{"path": "internal/actor/actor.go", "start_line": 1}`),
		"",
	)
	keyB, okB := BuildCanonicalReadKey(
		runtime.ToolCategoryRead,
		"read",
		[]byte(`{"start_line":1,"path":"internal/actor/actor.go"}`),
		"",
	)
	if !okA || !okB || keyA != keyB {
		t.Fatalf("read keys must canonicalize to the same value: okA=%v keyA=%q okB=%v keyB=%q", okA, keyA, okB, keyB)
	}
	if allow, deny := dedup.CheckBefore(keyA); !allow || deny != "" {
		t.Fatalf("first read must be allowed, got allow=%v deny=%q", allow, deny)
	}
	if notice := dedup.RecordAfter(keyA); notice != "" {
		t.Fatalf("first read must not warn, got %q", notice)
	}
	if allow, deny := dedup.CheckBefore(keyA); !allow || deny != "" {
		t.Fatalf("second read must be allowed, got allow=%v deny=%q", allow, deny)
	}
	if notice := dedup.RecordAfter(keyA); !strings.Contains(notice, "[HARNESS NOTICE]") {
		t.Fatalf("second read must emit notice, got %q", notice)
	}
	if !IsExemptSession("qc", "") {
		t.Fatal("qc must be a read-only exempt session for the bucket cap")
	}
	if allow, deny := dedup.CheckBefore(keyA); allow || !strings.Contains(deny, "BLOCKED: Duplicate read of unchanged workspace state") {
		t.Fatalf("third read must be blocked even for read-only roles, got allow=%v deny=%q", allow, deny)
	}
	dedup.OnDigestChanged("snap-1")
	if allow, _ := dedup.CheckBefore(keyA); allow {
		t.Fatal("calling OnDigestChanged with the same digest must not clear counts")
	}
	dedup.OnDigestChanged("snap-2")
	if allow, deny := dedup.CheckBefore(keyA); !allow || deny != "" {
		t.Fatalf("digest change must unlock reads, got allow=%v deny=%q", allow, deny)
	}
	if notice := dedup.RecordAfter(keyA); notice != "" {
		t.Fatalf("first read after digest change must not warn, got %q", notice)
	}

	execKeyA, okA := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "sed -n '1,80p'   actor.go")
	execKeyB, okB := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "  sed   -n '1,80p' actor.go  ")
	if !okA || !okB || execKeyA != execKeyB || !strings.HasPrefix(execKeyA, "exec:") {
		t.Fatalf("pure-read exec keys must normalize whitespace: okA=%v keyA=%q okB=%v keyB=%q", okA, execKeyA, okB, execKeyB)
	}
	if _, ok := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, `python3 -c "print(open('a.go').read())"`); ok {
		t.Fatal("non-pure exec command must not participate in dedup")
	}
	if _, ok := BuildCanonicalReadKey(runtime.ToolCategoryUnspecified, "shell", nil, "rg foo ."); ok {
		t.Fatal("unspecified non-read tool must not participate in dedup")
	}
	if _, ok := BuildCanonicalReadKey(runtime.ToolCategoryUnspecified, "Read", []byte(`{"file_path":"a"}`), ""); !ok {
		t.Fatal("known read-only built-in tool must participate in dedup even without category")
	}
}

func TestSnapshotReadDedup_DistinctExecQueriesDoNotCollide(t *testing.T) {
	distinctPairs := [][2]string{
		{"cat 'a  b'", "cat 'a b'"},
		{"rg 'x  y'", "rg 'x y'"},
		{"cat a\ncat b", "cat a cat b"},
		{"cat 'a b'", "cat a b"},
	}
	for _, pair := range distinctPairs {
		keyA, okA := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, pair[0])
		keyB, okB := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, pair[1])
		if !okA || !okB {
			t.Fatalf("expected read keys for %q and %q, got okA=%v okB=%v", pair[0], pair[1], okA, okB)
		}
		if keyA == keyB {
			t.Fatalf("distinct commands collided: %q and %q both -> %q", pair[0], pair[1], keyA)
		}
	}
	sameA, okA := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "sed -n '1,80p'   actor.go")
	sameB, okB := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "  sed   -n '1,80p' actor.go  ")
	if !okA || !okB || sameA != sameB {
		t.Fatalf("equivalent spacing must share a key: %q vs %q", sameA, sameB)
	}

	var dedup SnapshotReadDedup
	dedup.OnDigestChanged("snap-1")
	firstKey, _ := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "cat 'a  b'")
	secondKey, _ := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "cat 'a b'")
	dedup.CheckBefore(firstKey)
	dedup.RecordAfter(firstKey)
	dedup.CheckBefore(firstKey)
	dedup.RecordAfter(firstKey)
	if allow, deny := dedup.CheckBefore(secondKey); !allow || deny != "" {
		t.Fatalf("distinct quoted query must not be blocked by another query's two reads: allow=%v deny=%q", allow, deny)
	}
	newlineKey, _ := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "cat a\ncat b")
	singleLineKey, _ := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "cat a cat b")
	dedup.CheckBefore(newlineKey)
	dedup.RecordAfter(newlineKey)
	dedup.CheckBefore(newlineKey)
	dedup.RecordAfter(newlineKey)
	if allow, deny := dedup.CheckBefore(singleLineKey); !allow || deny != "" {
		t.Fatalf("single-line query must not be blocked by newline-separated query: allow=%v deny=%q", allow, deny)
	}
}

func TestClassifyShellCommand(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want ShellCommandClass
	}{
		{name: "cat", raw: "cat internal/actor/actor.go", want: ShellCommandPureRead},
		{name: "sed range", raw: "sed -n '1,80p' actor.go", want: ShellCommandPureRead},
		{name: "awk no write", raw: "awk '{print $1}' actor.go", want: ShellCommandPureRead},
		{name: "rg", raw: "rg foo internal/actor", want: ShellCommandPureRead},
		{name: "pipeline", raw: "cat a | rg foo | head -n 5", want: ShellCommandPureRead},
		{name: "env prefix", raw: "ENV=1 ls -la", want: ShellCommandPureRead},
		{name: "compound env sed", raw: "cd internal/actor && ENV=1 sed -n '1,80p' actor.go", want: ShellCommandPureRead},
		{name: "cd only", raw: "cd internal/actor", want: ShellCommandPureRead},
		{name: "go doc", raw: "go doc ./nib/session", want: ShellCommandPureRead},
		{name: "go list", raw: "go list ./...", want: ShellCommandPureRead},
		{name: "gopls references", raw: "gopls references ./nib/session", want: ShellCommandPureRead},
		{name: "git status", raw: "git status", want: ShellCommandPureRead},
		{name: "git flags", raw: "git --no-optional-locks -C repo diff --stat", want: ShellCommandPureRead},
		{name: "git log", raw: "git log --oneline -5", want: ShellCommandPureRead},
		{name: "git branch list", raw: "git branch -a", want: ShellCommandPureRead},
		{name: "quoted verifier text", raw: "rg 'go test' .", want: ShellCommandPureRead},
		{name: "rg pytest argument", raw: "rg pytest .", want: ShellCommandPureRead},
		{name: "cat verifier path", raw: "cat scripts/check-go-quality.go", want: ShellCommandPureRead},
		{name: "git log grep vitest", raw: "git log --grep=vitest", want: ShellCommandPureRead},
		{name: "echo pytest argument", raw: "echo pytest", want: ShellCommandUnknown},
		{name: "quoted env sed read", raw: "cd repo && ENV='two words' sed -n '1,80p' file", want: ShellCommandPureRead},
		{name: "git quoted C status", raw: "git -C 'my repo' status", want: ShellCommandPureRead},
		{name: "quoted env sed in place", raw: "go test ./... && ENV='two words' sed -i 's/a/b/' file", want: ShellCommandUnknown},
		{name: "git quoted C branch delete", raw: "git -C 'my repo' branch -d 'old branch'", want: ShellCommandUnknown},
		{name: "empty", raw: "   ", want: ShellCommandUnknown},
		{name: "env only", raw: "ENV=1", want: ShellCommandUnknown},
		{name: "echo", raw: "cd /tmp && echo done", want: ShellCommandUnknown},
		{name: "python read bypass", raw: `python3 -c "print(open('a.go').read())"`, want: ShellCommandUnknown},
		{name: "redirect write", raw: "echo hi > out.txt", want: ShellCommandUnknown},
		{name: "append write", raw: "cat a >> b", want: ShellCommandUnknown},
		{name: "tee", raw: "cat a | tee b", want: ShellCommandUnknown},
		{name: "sed in place", raw: "sed -i 's/a/b/' file.txt", want: ShellCommandUnknown},
		{name: "perl in place", raw: "perl -pi -e 's/a/b/' file.txt", want: ShellCommandUnknown},
		{name: "gofmt write", raw: "gofmt -w file.txt", want: ShellCommandUnknown},
		{name: "gopls rename write", raw: "gopls rename -w file.txt", want: ShellCommandUnknown},
		{name: "git branch delete", raw: "git branch -D old", want: ShellCommandUnknown},
		{name: "git commit", raw: "git commit -m msg", want: ShellCommandUnknown},
		{name: "verifier with redirect", raw: "go test ./... > out.txt", want: ShellCommandUnknown},
		{name: "verifier then redirect", raw: "go test ./... && echo done > out.txt", want: ShellCommandUnknown},
		{name: "go test", raw: "go test ./...", want: ShellCommandVerifier},
		{name: "compound go test", raw: "cd internal/actor && go test ./...", want: ShellCommandVerifier},
		{name: "go vet", raw: "go vet ./...", want: ShellCommandVerifier},
		{name: "go build", raw: "go build ./...", want: ShellCommandVerifier},
		{name: "golangci-lint", raw: "golangci-lint run", want: ShellCommandVerifier},
		{name: "hookspurity", raw: "go run ./cmd/hookspurity ./nib/...", want: ShellCommandVerifier},
		{name: "nibboundary", raw: "go run ./cmd/nibboundary ./nib/...", want: ShellCommandVerifier},
		{name: "check-go-quality", raw: "go run ./scripts/check-go-quality.go", want: ShellCommandVerifier},
		{name: "pytest", raw: "pytest -q", want: ShellCommandVerifier},
		{name: "uv pytest", raw: "uv run pytest", want: ShellCommandVerifier},
		{name: "python pytest", raw: "python -m pytest", want: ShellCommandVerifier},
		{name: "cargo test", raw: "cargo test", want: ShellCommandVerifier},
		{name: "npm test", raw: "npm test", want: ShellCommandVerifier},
		{name: "tsc", raw: "tsc --noEmit", want: ShellCommandVerifier},
		{name: "verifier precedence", raw: "go test ./... && ls", want: ShellCommandVerifier},
		{name: "pure read with stderr devnull", raw: "grep foo bar 2>/dev/null", want: ShellCommandPureRead},
		{name: "pure read with stderr merge", raw: "rg bar . 2>&1 | head -n 20", want: ShellCommandPureRead},
		{name: "bash -lc verifier", raw: `/bin/bash -lc "go test ./..."`, want: ShellCommandVerifier},
		{name: "bash -lc pure read", raw: `/bin/bash -lc "rg foo . 2>/dev/null"`, want: ShellCommandPureRead},
		{name: "verifier with stderr merge", raw: "go test ./... 2>&1 | tail -n 20", want: ShellCommandVerifier},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyShellCommand(tc.raw); got != tc.want {
				t.Fatalf("ClassifyShellCommand(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestCappedReadOnlyBucket_ExplicitShellWritesAllowedUnderProbationLock(t *testing.T) {
	bucket := NewCappedReadOnlyBucket(DefaultReadOnlyCallCap, "worker", "")
	bucket.SeedInitialDigest("snap-1")
	drainReadOnlyTokens(t, bucket, "snap-1")

	// Burn both probation passes on non-mutating unknown commands.
	const pythonRead = `python3 -c "print(open('a.go').read())"`
	for pass := 1; pass <= DefaultProbationPassesPerDigest; pass++ {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", pythonRead)
		if !allow || deny != "" || !consumed {
			t.Fatalf("probation pass %d: got allow=%v deny=%q consumed=%v", pass, allow, deny, consumed)
		}
		bucket.Settle(true, "snap-1", pythonRead, false)
	}
	if got := bucket.ProbationUsed(); got != DefaultProbationPassesPerDigest {
		t.Fatalf("expected probationUsed=%d, got %d", DefaultProbationPassesPerDigest, got)
	}

	allowedWrites := []string{
		"apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: foo.go\n*** End Patch\nEOF",
		"mkdir -p specs/213b-foo && cat <<'EOF' > specs/213b-foo/spec.md\n# Spec\nEOF",
		"echo hi > out.txt",
		"cat a >> b.go",
		"sed -i 's/old/new/' a.go",
		"gofmt -w a.go",
		"git apply patch.diff",
		"cat a.go | tee b.go",
		`bash -lc "apply_patch <<'EOF'"`,
	}
	for _, cmd := range allowedWrites {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", cmd)
		if !allow || deny != "" || consumed {
			t.Fatalf("explicit shell write %q must bypass probation lock: allow=%v deny=%q consumed=%v", cmd, allow, deny, consumed)
		}
		// Iron Rule #7: unchanged digest must not refill tokens.
		_, mutated := bucket.Settle(true, "snap-1", cmd, false)
		if mutated || bucket.Tokens() != 0 {
			t.Fatalf("no-op write %q must not refill tokens: mutated=%v tokens=%d", cmd, mutated, bucket.Tokens())
		}
	}

	blockedNonWrites := []string{
		"grep foo bar 2>/dev/null",
		"rg bar 2>&1",
		"cat a.go >/dev/null",
		"cat a.go | tee /dev/null",
		pythonRead,
	}
	for _, cmd := range blockedNonWrites {
		allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", cmd)
		if allow || !strings.Contains(deny, "BLOCKED") || consumed {
			t.Fatalf("non-write %q must stay blocked under probation lock: allow=%v deny=%q consumed=%v", cmd, allow, deny, consumed)
		}
		if cmd == pythonRead && !strings.Contains(deny, "Explicit file-writing shell commands") {
			t.Fatalf("probation lock deny must explicitly tell model shell writes remain allowed, got %q", deny)
		}
	}

	// First fresh verifier at unchanged digest is allowed even under probation lock,
	// refills +15 on success, and once spent a second verifier under probation lock is blocked.
	allow, deny, consumed := bucket.Admit(runtime.ToolCategoryExec, "shell", `/bin/bash -lc "go test ./..."`)
	if !allow || deny != "" || consumed {
		t.Fatalf("fresh wrapped verifier must be allowed under probation lock: allow=%v deny=%q consumed=%v", allow, deny, consumed)
	}
	bucket.Settle(true, "snap-1", `/bin/bash -lc "go test ./..."`, false)
	if got := bucket.Tokens(); got != DefaultVerifierRefillTokens {
		t.Fatalf("expected verifier refill to %d, got %d", DefaultVerifierRefillTokens, got)
	}
	for i := 0; i < DefaultVerifierRefillTokens; i++ {
		admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", "snap-1", "rg foo .")
	}
	for pass := 1; pass <= DefaultProbationPassesPerDigest; pass++ {
		admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", "snap-1", pythonRead)
	}
	if allow, deny, _ := bucket.Admit(runtime.ToolCategoryExec, "shell", "go test ./..."); allow || !strings.Contains(deny, "BLOCKED") {
		t.Fatalf("second verifier after refill spent must be blocked under probation lock: allow=%v deny=%q", allow, deny)
	}

	// Once a shell write physically mutates the workspace digest, tokens refill to full cap.
	_, mutated := bucket.Settle(true, "snap-2", allowedWrites[0], false)
	if !mutated || bucket.Tokens() != DefaultReadOnlyCallCap || bucket.ProbationUsed() != 0 {
		t.Fatalf("mutated write must refill bucket: mutated=%v tokens=%d probation=%d", mutated, bucket.Tokens(), bucket.ProbationUsed())
	}
}

func drainReadOnlyTokens(t *testing.T, bucket *CappedReadOnlyBucket, digest string) {
	t.Helper()
	for i := 0; i < bucket.Cap(); i++ {
		cmd := fmt.Sprintf("sed -n '%d,%dp' internal/actor/actor.go", i*10+1, i*10+10)
		admitAndSettle(t, bucket, runtime.ToolCategoryExec, "shell", digest, cmd)
	}
	if got := bucket.Tokens(); got != 0 {
		t.Fatalf("expected drained bucket, got tokens=%d", got)
	}
}

func admitAndSettle(
	t *testing.T,
	bucket *CappedReadOnlyBucket,
	cat runtime.ToolCategory,
	toolName string,
	digest string,
	preview string,
) {
	t.Helper()
	allow, deny, _ := bucket.Admit(cat, toolName, preview)
	if !allow {
		t.Fatalf("admit %q denied: %s", preview, deny)
	}
	bucket.Settle(true, digest, preview, false)
}
