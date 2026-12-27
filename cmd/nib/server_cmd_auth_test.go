package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/lonegunmanb/sofa/nib/server"
)

const (
	authFileFixtureToken  = "fixture-file-credential-291a"
	authFileFixtureToken2 = "fixture-second-file-credential-291a"
	authFileFixtureJSON   = `[{"id":"first","token":"` + authFileFixtureToken + `","role":"controller","namespaces":["team-a","team-b"]},` +
		`{"id":"second","token":"` + authFileFixtureToken2 + `","role":"readonly","namespaces":["team-b"]}]`
	authFileFixtureDuplicate = `[{"id":"first","token":"` + authFileFixtureToken + `","role":"controller","namespaces":["team-a"]},` +
		`{"id":"second","token":"` + authFileFixtureToken + `","role":"readonly","namespaces":["team-b"]}]`
)

func writeAuthPrincipalFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "principals.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestLoadAuthPrincipalsFile(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"valid list", authFileFixtureJSON},
		{"at size limit", authFileFixtureJSON + strings.Repeat(" ", (1<<20)-len(authFileFixtureJSON))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeAuthPrincipalFixture(t, tc.content)
			principals, err := loadAuthPrincipalsFile(path)
			requireAuthFileRedacted(t, err, "")
			if err != nil {
				require.Empty(t, principals, "failed loading must not return partial credentials")
			}
			require.NoError(t, err)
			require.Len(t, principals, 2)
			require.Equal(t, "first", principals[0].ID)
			require.Equal(t, server.RoleController, principals[0].Role)
			require.Equal(t, []string{"team-a", "team-b"}, principals[0].Namespaces)
			require.True(t, principals[0].Token == authFileFixtureToken, "first token did not round-trip")
			require.Equal(t, "second", principals[1].ID)
			require.Equal(t, server.RoleReadOnly, principals[1].Role)
			require.Equal(t, []string{"team-b"}, principals[1].Namespaces)
			require.True(t, principals[1].Token == authFileFixtureToken2, "second token did not round-trip")
		})
	}
}

func TestLoadAuthPrincipalsFileRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"empty array", `[]`},
		{"null", `null`},
		{"unknown field", strings.Replace(authFileFixtureJSON, `"role":"controller"`, `"role":"controller","unexpected":true`, 1)},
		{"trailing JSON value", authFileFixtureJSON + ` {"token":"` + authFileFixtureToken + `"}`},
		{"malformed tail", authFileFixtureJSON + ` {"token":"` + authFileFixtureToken + `"`},
		{"size limit plus one with only trailing whitespace", authFileFixtureJSON + strings.Repeat(" ", (1<<20)+1-len(authFileFixtureJSON))},
		{"duplicate token", authFileFixtureDuplicate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeAuthPrincipalFixture(t, tc.content)
			principals, err := loadAuthPrincipalsFile(path)
			requireAuthFileRedacted(t, err, "")
			if err != nil {
				require.Empty(t, principals, "failed loading must not return partial credentials")
			}
			require.Error(t, err)
			require.Empty(t, principals)
		})
	}
}

func TestAuthPrincipalsFileErrorsDoNotEchoCredentials(t *testing.T) {
	const fixtureCredential = "fixture-secret-credential-291a"
	for _, tc := range []struct{ name, content string }{
		{"credential as unknown member name", `[{"id":"first","token":"` + fixtureCredential + `","role":"controller","namespaces":["team-a"],"` + fixtureCredential + `":true}]`},
		{"credential as invalid role", `[{"id":"first","token":"` + fixtureCredential + `","role":"` + fixtureCredential + `","namespaces":["team-a"]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeAuthPrincipalFixture(t, tc.content)
			principals, err := loadAuthPrincipalsFile(path)
			require.Error(t, err)
			require.Empty(t, principals)
			require.False(t, strings.Contains(err.Error(), fixtureCredential), "load error exposed a credential")
			require.NotContains(t, err.Error(), `unknown field "`, "unknown field errors must not quote member names")
			root := t.TempDir()
			blocked := filepath.Join(root, "blocked-blob-dir")
			require.NoError(t, os.WriteFile(blocked, nil, 0o600))
			var stdout, stderr bytes.Buffer
			cmd := newServerCommand()
			cmd.SetArgs([]string{"--state-dir", filepath.Join(root, "state"), "--blob-dir", blocked, "--auth-principals-file", path})
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmdErr := cmd.ExecuteContext(t.Context())
			require.Error(t, cmdErr)
			require.False(t, strings.Contains(cmdErr.Error()+stderr.String()+stdout.String(), fixtureCredential), "CLI output exposed a credential")
		})
	}
}

func TestServerCommandCombinedAuthValidationBeforeBlobStore(t *testing.T) {
	const legacyToken = "fixture-legacy-combined-291a"
	for _, tc := range []struct{ name, contents string }{
		{"duplicate legacy token", `[{"id":"first","token":"` + legacyToken + `","role":"controller","namespaces":["team-a"]}]`},
		{"reserved synthetic id", `[{"id":"legacy-api-token","token":"` + authFileFixtureToken + `","role":"admin","namespaces":["*"]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeAuthPrincipalFixture(t, tc.contents)
			root := t.TempDir()
			blocked := filepath.Join(root, "blocked-blob-dir")
			require.NoError(t, os.WriteFile(blocked, nil, 0o600))
			var stdout, stderr bytes.Buffer
			cmd := newServerCommand()
			cmd.SetArgs([]string{
				"--state-dir", filepath.Join(root, "state"), "--blob-dir", blocked,
				"--api-token", legacyToken, "--auth-principals-file", path,
			})
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			err := cmd.ExecuteContext(t.Context())
			requireAuthFileRedacted(t, err, stdout.String()+stderr.String())
			require.Error(t, err)
			require.NotContains(t, err.Error(), legacyToken, "auth validation error exposed the legacy token")
			require.NotContains(t, err.Error(), "initialize BlobStore", "combined validation must precede BlobStore setup")
		})
	}
}

func TestServerCommandAuthPrincipalsFileWiring(t *testing.T) {
	t.Setenv("NIB_API_TOKEN", "")
	t.Setenv("NIB_AUTH_PRINCIPALS_FILE", "")
	for _, tc := range []struct {
		name, contents  string
		env, wantLoaded bool
	}{
		{"valid flag file", authFileFixtureJSON, false, true},
		{"valid environment file", authFileFixtureJSON, true, true},
		{"empty flag file even in dev mode", `[]`, false, false},
		{"duplicate token fails before BlobStore", authFileFixtureDuplicate, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeAuthPrincipalFixture(t, tc.contents)
			root := t.TempDir()
			// A file at --blob-dir prevents any Dapr startup, even if auth loading is bypassed.
			blocked := filepath.Join(root, "blocked-blob-dir")
			require.NoError(t, os.WriteFile(blocked, nil, 0o600))
			args := []string{"--state-dir", filepath.Join(root, "state"), "--blob-dir", blocked}
			if !tc.wantLoaded {
				args = append(args, "--dev")
			}
			if tc.env {
				t.Setenv("NIB_AUTH_PRINCIPALS_FILE", path)
			} else {
				args = append(args, "--auth-principals-file", path)
			}
			var stdout, stderr bytes.Buffer
			cmd := newServerCommand()
			cmd.SetArgs(args)
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			err := cmd.ExecuteContext(t.Context())
			requireAuthFileRedacted(t, err, stdout.String()+stderr.String())
			require.Error(t, err)
			require.NotContains(t, err.Error(), "unknown flag")
			if tc.wantLoaded {
				require.ErrorContains(t, err, "initialize BlobStore")
			} else {
				require.ErrorContains(t, err, strconv.Quote(path))
				require.NotContains(t, err.Error(), "initialize BlobStore")
			}
		})
	}
}

func requireAuthFileRedacted(t *testing.T, err error, output string) {
	t.Helper()
	if err != nil {
		output += err.Error()
	}
	for _, token := range []string{authFileFixtureToken, authFileFixtureToken2} {
		require.False(t, strings.Contains(output, token), "auth file handling exposed a token")
	}
}

func TestServerCommandAuthPrincipalsReachPublicHandler(t *testing.T) {
	t.Setenv("NIB_API_TOKEN", "")
	t.Setenv("NIB_AUTH_PRINCIPALS_FILE", "")
	t.Setenv("NIB_BLOB_SIGNING_KEY", "")
	t.Setenv("APP_API_TOKEN", "")
	t.Setenv("DAPR_API_TOKEN", "")
	t.Setenv("DAPR_CLIENT_TIMEOUT_SECONDS", "5")
	// External mode needs a gRPC connection. The decision store is local,
	// so the test transport needs no Dapr services.
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	transport := grpc.NewServer()
	t.Cleanup(transport.Stop)
	go func() { _ = transport.Serve(listener) }()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	const legacyFixture = "fixture-cli-legacy-291a"

	for _, source := range []string{"legacy control", "flag", "environment"} {
		t.Run(source, func(t *testing.T) {
			args := []string{"--listen", "127.0.0.1:0", "--state-dir", t.TempDir(), "--dapr-grpc-port", port}
			tokens := []string{authFileFixtureToken, authFileFixtureToken2, "unregistered-fixture", ""}
			if source == "legacy control" {
				args = append(args, "--api-token", legacyFixture)
				tokens = []string{legacyFixture, "unregistered-fixture", ""}
			} else {
				path := writeAuthPrincipalFixture(t, authFileFixtureJSON)
				if source == "flag" {
					args = append(args, "--auth-principals-file", path)
				} else {
					t.Setenv("NIB_AUTH_PRINCIPALS_FILE", path)
				}
			}
			statuses, err := authCommandDecisionStatuses(t, args, tokens)
			requireAuthFileRedacted(t, err, "")
			require.NoError(t, err)
			want := []int{http.StatusOK, http.StatusUnauthorized, http.StatusUnauthorized}
			if source != "legacy control" {
				want = append([]int{http.StatusOK}, want...)
			}
			require.Equal(t, want, statuses)
		})
	}
}

// The startup banner is emitted after StartPublic has bound the actual address.
type authCommandBanner chan string

func (ready authCommandBanner) Write(p []byte) (int, error) {
	if line, ok := strings.CutPrefix(string(p), "nib server listening on "); ok {
		url, _, _ := strings.Cut(line, " ")
		ready <- url
	}
	return len(p), nil
}

func authCommandDecisionStatuses(t *testing.T, args, tokens []string) (statuses []int, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	ready := make(authCommandBanner, 1)
	done := make(chan struct{})
	var stdout, stderr bytes.Buffer
	cmd := newServerCommand()
	cmd.SetArgs(args)
	cmd.SetOut(io.MultiWriter(ready, &stdout))
	cmd.SetErr(&stderr)
	var cmdErr error
	go func() {
		defer close(done)
		cmdErr = cmd.ExecuteContext(ctx)
	}()
	defer func() {
		cancel()
		<-done
		err = errors.Join(err, cmdErr)
		requireAuthFileRedacted(t, err, stdout.String()+stderr.String())
	}()
	select {
	case url := <-ready:
		for _, token := range tokens {
			statuses = append(statuses, authCommandDecisionStatus(t, ctx, url, token))
		}
		return statuses, nil
	case <-done:
		if cmdErr == nil {
			return nil, errors.New("server command exited before announcing the public listener")
		}
		return nil, nil // cmdErr is collected by the deferred join.
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func authCommandDecisionStatus(t *testing.T, ctx context.Context, url, token string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/api/v1/decisions?owner_namespace=team-b", nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	requireAuthFileRedacted(t, nil, string(body))
	return resp.StatusCode
}
