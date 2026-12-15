package server

import (
	"fmt"

	"github.com/lonegunmanb/sofa/nib/model"
)

func validateTaskSecretRefs(refs []model.SecretRef) error {
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if err := ref.Validate(); err != nil {
			return err
		}
		if _, duplicate := seen[ref.Name]; duplicate {
			return fmt.Errorf("duplicate secret ref name")
		}
		seen[ref.Name] = struct{}{}
	}
	return nil
}
