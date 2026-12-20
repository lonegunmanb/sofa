package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseRequestQueryRejectsMalformedQuery(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runs?run_id=%zz", nil)
	rec := httptest.NewRecorder()

	q, ok := parseRequestQuery(rec, req)
	if ok {
		t.Fatalf("parseRequestQuery returned ok for malformed query: %#v", q)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestParseRequestQueryAcceptsValidQuery(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runs?run_id=run-1&fresh=true", nil)
	rec := httptest.NewRecorder()

	q, ok := parseRequestQuery(rec, req)
	if !ok {
		t.Fatalf("parseRequestQuery rejected valid query with status %d", rec.Code)
	}
	if got := q.Get("run_id"); got != "run-1" {
		t.Fatalf("run_id = %q, want %q", got, "run-1")
	}
	if !q.Has("fresh") {
		t.Fatal("fresh query parameter missing")
	}
}
