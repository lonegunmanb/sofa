package specgen_test

import (
	"strings"
	"testing"
)

// TestGenGo_Slice129cReDrivenGuardRejection proves a SingleFlight facade keeps a
// turn that already committed when a wake it raised itself asks for one more
// pass: the second pass reads the advanced state, its guard rejects, and that
// rejection must not surface as a failure of the completed turn.
func TestGenGo_Slice129cReDrivenGuardRejection(t *testing.T) {
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "var lastResp *") {
		t.Fatalf("the facade must remember the response of the completed turn:\n%s", actor)
	}
	// The sink must be paired with an explicit flag rather than a nil check:
	// a value-typed response makes `lastResp != nil` uncompilable.
	if !strings.Contains(actor, "var hasLastResp bool") || strings.Contains(actor, "lastResp != nil") {
		t.Fatalf("the response sink must be tracked by a boolean flag, not a nil check:\n%s", actor)
	}
	if !strings.Contains(actor, "if hasLastResp && errors.Is(err, actorrt.ErrGuardRejected) {") {
		t.Fatalf("a re-driven guard rejection must be swallowed:\n%s", actor)
	}
	if !strings.Contains(actor, "hasLastResp = true") {
		t.Fatalf("the flag must be set once a turn commits:\n%s", actor)
	}
	if !strings.Contains(actor, "return lastResp, nil") {
		t.Fatalf("the completed turn's response must be returned:\n%s", actor)
	}
	// The first pass must still report the guard to its caller so an idle actor
	// does not pretend it dispatched anything.
	if !strings.Contains(actor, "return *new(") {
		t.Fatalf("a first-pass guard rejection must still propagate:\n%s", actor)
	}
}

// TestGenGo_Slice129cZeroCutActionsStayAtomic proves an action that reaches no
// side effect keeps the turn lock across its domain decision. A cut there would
// let a concurrent turn advance the domain in between, and the whole-value
// domain result of the first turn would drop that concurrent write.
func TestGenGo_Slice129cZeroCutActionsStayAtomic(t *testing.T) {
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	for _, method := range []string{"Claim", "Enqueue", "Notify"} {
		body, ok := generatedTurnBody(actor, method)
		if !ok {
			t.Fatalf("the generated actor must expose the %s turn", method)
		}
		for _, window := range unlockedWindows(body) {
			if start, end := window[0], window[1]; start <= strings.Index(body, "a.logic.") && strings.Index(body, "a.logic.") < end {
				t.Fatalf("%s runs its domain decision in an unlocked window, so a concurrent turn can overwrite the domain:\n%s", method, body)
			}
		}
	}
}

// generatedTurnBody returns the body of one generated turn handler.
func generatedTurnBody(actor, method string) (string, bool) {
	marker := ") " + method + "(ctx context.Context"
	start := strings.Index(actor, marker)
	if start < 0 {
		return "", false
	}
	rest := actor[start:]
	if end := strings.Index(rest, "\n}\n"); end >= 0 {
		return rest[:end], true
	}
	return rest, true
}

// unlockedWindows returns the [unlock, re-lock) byte ranges of a turn body. A
// window that never re-locks is terminal and therefore absent.
func unlockedWindows(body string) [][2]int {
	var windows [][2]int
	for offset := 0; ; {
		unlock := strings.Index(body[offset:], "a.turnMu.Unlock()")
		if unlock < 0 {
			return windows
		}
		unlock += offset
		relock := strings.Index(body[unlock:], "a.turnMu.Lock()")
		if relock < 0 {
			return windows
		}
		windows = append(windows, [2]int{unlock, unlock + relock})
		offset = unlock + relock
	}
}
