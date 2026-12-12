package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// TestGenGo_Slice188bEffectDrivenDomainDecisionStaysLocked pins the invariant
// that a Domain decision never runs while the turn lock is released, including
// the decision an action takes *after* one of its Effects calls returns.
// TryDispatch clones the control/domain snapshot before the registry claim and
// commits a whole-value Domain result once the claim is known; if that clone is
// taken while the lock is released, the commit overwrites every Domain write a
// concurrent turn made in the window (the lost-ticket hazard specs/129c D10
// names). The generated turn must keep the lock across the Domain call.
func TestGenGo_Slice188bEffectDrivenDomainDecisionStaysLocked(t *testing.T) {
	ir, err := specgen.ParseFile(filepath.Join("..", "..", "contracts", "actors", "merge_spec.go"))
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: "merge"})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	var actor string
	for name, src := range files {
		if strings.HasSuffix(name, "_actor.gen.go") {
			actor = string(src)
			break
		}
	}
	if actor == "" {
		t.Fatalf("generated files missing the actor body: %v", keysOf(files))
	}

	body, ok := generatedTurnBody(actor, "runTryDispatchOnce")
	if !ok {
		t.Fatalf("the generated actor must expose the TryDispatch turn")
	}
	lines := strings.Split(body, "\n")
	clones := 0
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "sfDomIn") {
			continue
		}
		clones++
		if i > 0 && strings.TrimSpace(lines[i-1]) == "a.turnMu.Unlock()" {
			t.Fatalf("the effect-driven Domain decision clones under a released turn lock at line %d, so a concurrent turn's Domain write is lost:\n%s", i+1, body)
		}
	}
	if clones == 0 {
		t.Fatalf("the TryDispatch turn must run its Domain decision:\n%s", body)
	}
}
