package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseRequestQueryRejectsMalformedQuery(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks?status=%zz", nil)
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

	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks?status=running&limit=10", nil)
	rec := httptest.NewRecorder()

	q, ok := parseRequestQuery(rec, req)
	if !ok {
		t.Fatalf("parseRequestQuery rejected valid query with status %d", rec.Code)
	}
	if got := q.Get("status"); got != "running" {
		t.Fatalf("status = %q, want %q", got, "running")
	}
	if got := q.Get("limit"); got != "10" {
		t.Fatalf("limit = %q, want %q", got, "10")
	}
}
