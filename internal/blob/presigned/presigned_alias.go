// Package presigned is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/blob/presigned. New code must
// import nib/blob/presigned directly; slice 191 deletes this package.
package presigned

import (
	nibpresigned "github.com/lonegunmanb/sofa/nib/blob/presigned"
)

// URLMinter mints short-lived presigned URLs for a single object key.
type URLMinter = nibpresigned.URLMinter

// HeadURLMinter is an optional extension implemented by minters that can sign
// HEAD requests.
type HeadURLMinter = nibpresigned.HeadURLMinter

// Options configures a compute-plane Store.
type Options = nibpresigned.Options

// Store implements blob.Store on the compute plane using plain HTTP presigned URLs.
type Store = nibpresigned.Store

// New creates a compute-plane Store.
func New(opts Options) (*Store, error) {
	return nibpresigned.New(opts)
}
