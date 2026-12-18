package server

import (
	"errors"
	"fmt"
	"testing"

	sdk "github.com/github/copilot-sdk/go"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

const qcCopilotDisconnect = "stream disconnected before completion: Upstream request failed"

type qcStatusError struct {
	status int
	msg    string
}

func (e qcStatusError) Error() string       { return e.msg }
func (e qcStatusError) HTTPStatusCode() int { return e.status }

type qcCopilotRoute struct {
	name     string
	classify func() *harnessv1.ErrorDetail
}

func qcCopilotRoutes(message string, status *int32) []qcCopilotRoute {
	return []qcCopilotRoute{
		{
			name: "classifyError/status",
			classify: func() *harnessv1.ErrorDetail {
				if status != nil {
					return classifyError(qcStatusError{status: int(*status), msg: message})
				}
				return classifyError(errors.New(message))
			},
		},
		{
			name: "classifySessionErrorData",
			classify: func() *harnessv1.ErrorDetail {
				return classifySessionErrorData(&sdk.SessionErrorData{
					ErrorType:  "query",
					Message:    message,
					StatusCode: status,
				})
			},
		},
		{
			name: "classifyError/modelCall",
			classify: func() *harnessv1.ErrorDetail {
				return classifyError(&modelCallError{
					data: sdk.SessionErrorData{
						ErrorType:  "query",
						Message:    message,
						StatusCode: status,
					},
					err: errors.New(message),
				})
			},
		},
	}
}

func requireQCCopilot(t *testing.T, detail *harnessv1.ErrorDetail, name string, wantCat harnessv1.ErrorCategory, wantStatus int32, wantMessage string) {
	t.Helper()
	if detail == nil {
		t.Fatalf("%s returned nil detail", name)
	}
	if detail.GetCategory() != wantCat || detail.GetHttpStatusCode() != wantStatus {
		t.Fatalf("%s = %v/%d, want %v/%d", name, detail.GetCategory(), detail.GetHttpStatusCode(), wantCat, wantStatus)
	}
	if detail.GetMessage() != wantMessage {
		t.Fatalf("%s message = %q, want %q", name, detail.GetMessage(), wantMessage)
	}
}

func TestQCCopilotPermanentDisconnectPrecedence(t *testing.T) {
	for _, status := range []int32{400, 422} {
		code := status
		t.Run(fmt.Sprintf("typed/%d", status), func(t *testing.T) {
			for _, route := range qcCopilotRoutes(qcCopilotDisconnect, &code) {
				detail := route.classify()
				requireQCCopilot(t, detail, route.name, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, status, qcCopilotDisconnect)
			}
		})
	}

	t.Run("text 409", func(t *testing.T) {
		message := "stream disconnected: HTTP 409"
		for _, route := range qcCopilotRoutes(message, nil) {
			requireQCCopilot(t, route.classify(), route.name, harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, message)
		}
	})

	t.Run("config under gateway 503", func(t *testing.T) {
		status := int32(503)
		message := qcCopilotDisconnect + ": invalid value for max_output_tokens"
		for _, route := range qcCopilotRoutes(message, &status) {
			detail := route.classify()
			if detail.GetCategory() == harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT {
				t.Fatalf("%s suppressed config validation as transient", route.name)
			}
			if detail.GetMessage() != message {
				t.Fatalf("%s message = %q, want %q", route.name, detail.GetMessage(), message)
			}
		}
	})
}

func TestQCCopilotUnrecognizedDiagnostic(t *testing.T) {
	message := qcCopilotDisconnect + ": unrecognized chunk type"
	for _, route := range qcCopilotRoutes(message, nil) {
		requireQCCopilot(t, route.classify(), route.name, harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 503, message)
	}

	control := "stream disconnected: unrecognized parameter max_output_tokens"
	detail := classifyError(errors.New(control))
	if detail.GetCategory() == harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT || detail.GetMessage() != control {
		t.Fatalf("unrecognized parameter control = %v/%d %q", detail.GetCategory(), detail.GetHttpStatusCode(), detail.GetMessage())
	}
}

func TestQCCopilotReasonValueIsExact(t *testing.T) {
	message := `context length exceeded: {"finish_reason":"length_limit"}`
	for _, route := range qcCopilotRoutes(message, nil) {
		requireQCCopilot(t, route.classify(), route.name, harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT, 0, message)
	}
}
