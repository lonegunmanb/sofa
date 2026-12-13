package run

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/stretchr/testify/assert"
)

func TestAfterStepSecretKeysCollectsEnvRefsAndSourceCredentials(t *testing.T) {
	t.Parallel()

	tokenRef := "PROJECT_TOKEN"
	sshRef := "PROJECT_SSH_KEY"
	refs := map[string]string{
		"GITHUB_TOKEN": tokenRef,
		"DEPLOY_KEY":   sshRef,
	}
	creds := map[string]daemon.SourceCredential{
		"source.private": {TokenRef: &tokenRef, SSHKeyRef: &sshRef},
		"source.public":  {},
	}

	assert.Equal(t, []string{"DEPLOY_KEY", "GITHUB_TOKEN", "PROJECT_SSH_KEY", "PROJECT_TOKEN"},
		afterStepSecretKeys(refs, creds),
		"env_refs names and values plus every credential ref must be collected once, sorted ascending")
}

func TestAfterStepSecretKeysIgnoresEmptyInputs(t *testing.T) {
	t.Parallel()

	assert.Nil(t, afterStepSecretKeys(nil, nil))

	empty := ""
	assert.Nil(t, afterStepSecretKeys(map[string]string{}, map[string]daemon.SourceCredential{
		"source.a": {TokenRef: &empty, SSHKeyRef: &empty},
	}))
}

func TestAfterStepSecretKeysDeduplicatesOverlap(t *testing.T) {
	t.Parallel()

	shared := "SHARED_TOKEN"
	refs := map[string]string{"TOKEN": shared, "OTHER": shared}
	creds := map[string]daemon.SourceCredential{"source.a": {TokenRef: &shared}}

	assert.Equal(t, []string{"OTHER", "SHARED_TOKEN", "TOKEN"}, afterStepSecretKeys(refs, creds))
}
