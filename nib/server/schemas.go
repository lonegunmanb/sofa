package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/client"
)

const maxSchemaBodyBytes = 2 << 20

func (s *Server) handlePutSchema(w http.ResponseWriter, r *http.Request) {
	service := strings.TrimSpace(chi.URLParam(r, "service"))
	executor := strings.TrimSpace(chi.URLParam(r, "executor"))
	if service == "" || executor == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_SCHEMA", "schema service and executor are required")
		return
	}
	if !s.authorizeSchemaWrite(w, r, service) {
		return
	}
	if s.cfg.Schemas == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "SCHEMA_STORE_UNAVAILABLE", "schema store is not configured")
		return
	}
	schema, ok := decodeSchemaRequest(w, r)
	if !ok {
		return
	}
	if !applySchemaPathKeys(w, &schema, service, executor) {
		return
	}
	saved, err := s.cfg.Schemas.Put(r.Context(), schema)
	if err != nil {
		writeSchemaStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) authorizeSchemaWrite(w http.ResponseWriter, r *http.Request, service string) bool {
	if service == client.BuiltinSchemaService {
		return requireClusterAdmin(w, r)
	}
	if !s.requireMutateRole(w, r) {
		return false
	}
	return s.requireNamespace(w, r, service)
}

func decodeSchemaRequest(w http.ResponseWriter, r *http.Request) (client.ExecutorSchema, bool) {
	var schema client.ExecutorSchema
	if r.Body == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "request body is required")
		return schema, false
	}
	body := http.MaxBytesReader(w, r.Body, maxSchemaBodyBytes)
	trailing, err := decodeStrictJSONStream(body, &schema)
	if err != nil || trailing {
		writeSchemaDecodeError(w, err)
		return client.ExecutorSchema{}, false
	}
	return schema, true
}

func writeSchemaDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if err != nil && errors.As(err, &maxBytesErr) {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "SCHEMA_PAYLOAD_TOO_LARGE", "schema payload exceeds 2 MiB")
		return
	}
	writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", "invalid schema JSON body")
}

func applySchemaPathKeys(w http.ResponseWriter, schema *client.ExecutorSchema, service, executor string) bool {
	if schema.Service != "" && schema.Service != service {
		writeAPIError(w, http.StatusBadRequest, "INVALID_SCHEMA", "schema service does not match path")
		return false
	}
	if schema.Executor != "" && schema.Executor != executor {
		writeAPIError(w, http.StatusBadRequest, "INVALID_SCHEMA", "schema executor does not match path")
		return false
	}
	schema.Service = service
	schema.Executor = executor
	return true
}

func writeSchemaStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidSchema):
		writeAPIError(w, http.StatusBadRequest, "INVALID_SCHEMA", err.Error())
	case errors.Is(err, ErrSchemaPayloadTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "SCHEMA_PAYLOAD_TOO_LARGE", err.Error())
	default:
		writeAPIError(w, http.StatusBadGateway, "SCHEMA_STORE_ERROR", "schema store operation failed")
	}
}

func (s *Server) handleGetCatalog(w http.ResponseWriter, r *http.Request) {
	principal := principalFromContext(r.Context())
	if principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	values, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	service := strings.TrimSpace(values.Get("service"))
	executor := strings.TrimSpace(values.Get("executor"))
	if !canQuerySchemaService(principal, service) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN_NAMESPACE", "principal cannot access the requested namespace")
		return
	}
	if s.cfg.Schemas == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "SCHEMA_STORE_UNAVAILABLE", "schema store is not configured")
		return
	}
	items, err := s.cfg.Schemas.List(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "SCHEMA_STORE_ERROR", "schema store operation failed")
		return
	}
	writeJSON(w, http.StatusOK, client.CatalogResponse{Schemas: filterCatalogSchemas(items, principal, service, executor)})
}

func canQuerySchemaService(principal *AuthPrincipal, service string) bool {
	if service == "" || principal.IsWildcard() || service == client.BuiltinSchemaService {
		return true
	}
	return principal.AllowsNamespace(service)
}

func filterCatalogSchemas(items []client.ExecutorSchema, principal *AuthPrincipal, service, executor string) []client.ExecutorSchema {
	visible := make([]client.ExecutorSchema, 0, len(items))
	for _, item := range items {
		if !schemaVisibleToPrincipal(principal, item.Service) {
			continue
		}
		if service != "" && item.Service != service {
			continue
		}
		if executor != "" && item.Executor != executor {
			continue
		}
		visible = append(visible, item)
	}
	return visible
}

func schemaVisibleToPrincipal(principal *AuthPrincipal, service string) bool {
	return principal.IsWildcard() || service == client.BuiltinSchemaService || principal.AllowsNamespace(service)
}
