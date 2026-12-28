// Package webui exposes the embedded control plane UI handler.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed all:dist
var embedded embed.FS

// NewHandler returns a handler for the bundled Web UI.
func NewHandler() http.Handler {
	dist, _ := fs.Sub(embedded, "dist")
	return NewHandlerFromFS(dist)
}

// NewHandlerFromFS returns a handler for the supplied distribution directory.
func NewHandlerFromFS(_ fs.FS) http.Handler {
	return http.NotFoundHandler()
}
