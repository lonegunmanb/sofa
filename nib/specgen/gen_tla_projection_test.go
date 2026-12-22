package specgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// TestGenerateTLA_TypedEffectProjectionBindsDistinctOutputs proves a typed
// Effect projection accepted by the Go backend is also lowered by TLA, and that
// same-named request and projection fields bind independently so the model can
// observe the two values diverging.
func TestGenerateTLA_TypedEffectProjectionBindsDistinctOutputs(t *testing.T) {
	t.Parallel()

	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read memoryvalid fixture: %v", err)
	}
	body := string(base)
	body = strings.Replace(body, `	Acquire(workerID string) bool`,
		`	Acquire(workerID string) bool
	Admit(allowed bool) (AdmitProjection, error)`, 1)
	closedLine := "\tClosed   bool           `tla:\"kind=Scalar, desc=Closed flag\" json:\"closed,omitempty\"`"
	replacement := closedLine +
		"\n\tEffectAllowed  bool `tla:\"kind=Scalar, desc=Effect Allowed\" json:\"effect_allowed,omitempty\"`" +
		"\n\tRequestAllowed bool `tla:\"kind=Scalar, desc=Request Allowed\" json:\"request_allowed,omitempty\"`"
	if !strings.Contains(body, closedLine) {
		t.Fatal("memoryvalid fixture missing Closed field line")
	}
	body = strings.Replace(body, closedLine, replacement, 1)

	const types = `type AdmitOutcome string

const (
	AdmitApproved AdmitOutcome = "approved"
	AdmitDenied   AdmitOutcome = "denied"
)

type AdmitProjection struct {
	Outcome AdmitOutcome
	Allowed bool
}

type AdmitRequest struct {
	Allowed bool
}

type AdmitResponse struct {
	Accepted bool
}

`
	for _, tc := range []struct {
		name   string
		prefix string
	}{
		{name: "projection immediately after SingleFlight"},
		{name: "projection after earlier control write", prefix: "	ctrl.Closed = req.Allowed\n"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			action := types + `//sofa:rpc method=Admit req=AdmitRequest resp=AdmitResponse
func OnAdmit(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, fx TurnGateEffects, req AdmitRequest) AdmitResponse {
	s.SingleFlight()
` + tc.prefix + `	p := actorspec.Eval[AdmitProjection](fx.Admit(req.Allowed))
	switch p.Outcome {
	case AdmitApproved:
		ctrl.EffectAllowed = p.Allowed
		ctrl.RequestAllowed = req.Allowed
		return AdmitResponse{Accepted: true}
	case AdmitDenied:
		return AdmitResponse{Accepted: false}
	}
	return AdmitResponse{}
}

`
			spec := strings.Replace(body, "//sofa:rpc method=GetGateState", action+"//sofa:rpc method=GetGateState", 1)
			if spec == body || strings.Count(spec, "OnAdmit") != 1 {
				t.Fatal("failed to inject typed effect projection fixture")
			}
			dir := newTempGoModule(t)
			if err := os.WriteFile(filepath.Join(dir, "spec.go"), []byte(spec), 0o600); err != nil {
				t.Fatalf("write spec: %v", err)
			}
			ir, issues, err := specgen.Check(dir)
			if err != nil {
				t.Fatalf("specgen.Check: %v", err)
			}
			for _, issue := range issues {
				t.Fatalf("unexpected spec issue: %s", issue.String())
			}
			if _, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package}); err != nil {
				t.Fatalf("Go generator must accept typed effect projection: %v", err)
			}
			module, _, err := specgen.GenerateTLA(ir)
			if err != nil {
				t.Fatalf("GenerateTLA must accept typed effect projection: %v", err)
			}
			text := string(module)
			if !strings.Contains(text, `\E p_allowed \in BOOLEAN`) ||
				!strings.Contains(text, `\E req_allowed \in BOOLEAN`) {
				t.Fatalf("projection and request fields must bind independently:\n%s", text)
			}
			if !strings.Contains(text, `!.effect_allowed = p_allowed`) ||
				!strings.Contains(text, `!.request_allowed = req_allowed`) {
				t.Fatalf("each state field must read its own binder:\n%s", text)
			}
		})
	}
}
