package project

import (
	"context"
	"errors"

	"github.com/lonegunmanb/sofa/nib/model"
)

// executorReleaseResolver lists candidate releases and their locked platform assets.
type executorReleaseResolver func(context.Context, string) ([]model.PluginRef, error)

func lockProjectExecutors(_ context.Context, _ string, _ executorReleaseResolver) error {
	return errors.New("executor release locking is pending")
}
