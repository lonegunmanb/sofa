package installer

import (
	"context"
	"io"
	"net/http"

	"github.com/lonegunmanb/sofa/nib/model"
)

// PluginFetcher opens a release artifact. The caller closes the returned body.
type PluginFetcher interface {
	Fetch(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error)
}

// HTTPFileFetcher is the default fetcher. Client optionally supplies HTTP transport settings.
type HTTPFileFetcher struct {
	Client *http.Client
}

// Fetch opens the artifact for the selected asset.
func (HTTPFileFetcher) Fetch(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error) {
	return nil, errInstallerPending
}
