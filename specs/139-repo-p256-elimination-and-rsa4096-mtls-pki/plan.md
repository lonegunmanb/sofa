# Plan: Slice 139 — Repo-Wide P-256 Elimination and RSA-4096 mTLS PKI

**Feature**: `specs/139-repo-p256-elimination-and-rsa4096-mtls-pki/`
**Spec**: [spec.md](./spec.md) · **Tasks**: [tasks.md](./tasks.md)
**Blueprint**: `docs/stage9/139-repo-p256-elimination-and-rsa4096-mtls-pki.md`

## 1. Approach

Two independent but co-shipped deliverables.

**(a) One crypto policy.** Every adaptively generated certificate in the repo moves from
NIST P-256 to RSA-4096 + SHA-256:

```
pkg/harnessplugin/plugin.go      generateServerCert   ECDSA P-256 → RSA 4096 / PKCS#8 / TLS 1.3
plugins/sofa-harness-agy/...     handshake.py         SECP256R1   → rsa 65537/4096
plugins/sofa-harness-claude/...  handshake.py         (mirror file, same edit)
internal/harness/runtime/        bridge_test.go       rogue client → RSA 4096
internal/sandbox/runtime/        sidecar_tls.go       new RSA-4096 DinD PKI
```

The container plugin path keeps `RequireAndVerifyClientCert` against the `PLUGIN_CLIENT_CERT`
pool, so the swap is signature-algorithm only. The upstream `hashicorp/go-plugin` `AutoMTLS`
path is untouched: `plugin.ServeConfig.TLSProvider` stays nil, because
`go-plugin@v1.8.0/server.go:309` only enables `AutoMTLS` when `tlsConfig == nil`, and its
`mtls.go` already mints P-521 on its own.

**(b) Two-phase sidecar PKI.** RSA-4096 key generation is the expensive part; it must not sit
between `inspect` and `ready`:

```
PrepareSidecarTLSBundle(tempRoot)                 ActivateServerCert(sidecarIP)
  ├─ outer 0700                                    ├─ validate bundle + net.ParseIP
  ├─ server/ 0711, client/ 0711                    ├─ sign server cert (caKey, serverPub)
  ├─ 4× rsa.GenerateKey(4096)                      │    SAN [sidecarIP, 127.0.0.1], localhost
  │    caKey, serverKey, probeKey, clientKey       ├─ write server-cert.pem 0644
  ├─ CA / client / probe certificates              └─ write ready "ok\n" 0644
  ├─ server-key.pem 0600, probe-*.pem 0600
  ├─ client/{ca,cert,key}.pem 0644
  └─ retain caCert, caKey, serverPub in memory
```

`server/server-cert.pem` and `server/ready` deliberately do **not** exist after phase one: the
sidecar IP is unknown, and `ready` is the handshake with slice 140's poller.

Ordinary temp-directory hygiene applies: `os.MkdirTemp` under the caller's `TLSTempRoot`, one
deferred `os.RemoveAll` on any failure path, and every file written through
`writeAtomicFile(dir, name, mode, data)` (`os.CreateTemp` → `Chmod` → `Write` → `Close` →
`os.Rename`) so a partially written key can never be observed.

## 2. File plan

| Op | File | Change |
| :-- | :--- | :----- |
| modify | `pkg/harnessplugin/plugin.go` | RSA-4096 `generateServerCert`, TLS 1.3, import swap, `TLSProvider` untouched |
| modify | `pkg/harnessplugin/plugin_test.go` | `TestPrepareContainerTCPConfigUsesRSA4096` |
| modify | `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py` | `_generate_rsa4096_cert_pair` + all call sites + docstrings |
| modify | `plugins/sofa-harness-agy/tests/test_handshake.py` | RSA-4096 default client cert + DER assertions; P-521 case kept |
| modify | `plugins/sofa-harness-claude/src/sofa_harness_claude/handshake.py` | mirror of the agy edit (Step 5 gate scope) |
| modify | `plugins/sofa-harness-claude/tests/test_handshake.py` | mirror assertions (P-256 → RSA-4096) |
| modify | `internal/harness/runtime/bridge_test.go` | rogue client cert via `rsa.GenerateKey` |
| create | `internal/sandbox/runtime/sidecar_tls.go` | constants, `SidecarTLSBundle`, `PrepareSidecarTLSBundle`, `ActivateServerCert`, `writeAtomicFile` |
| create | `internal/sandbox/runtime/sidecar_tls_test.go` | four Tier-1 tests |
| modify | `internal/sandbox/runtime/podman.go` | `PodmanEngineOptions.TLSTempRoot` + `tlsTempRoot` |
| modify | `internal/cli/worker_cmd.go` | pass `TLSTempRoot: resolvedTempDir` at both engines |
| modify | `internal/cli/server_cmd.go` | pass the resolved dev/per-task temp dir at both engines |

## 3. Red → Green → Refactor

| Phase | Activity |
| :---- | :------- |
| Red | `TestPrepareContainerTCPConfigUsesRSA4096`, the four `sidecar_tls_test.go` tests, and the upgraded Python DER assertions are written and observed failing (`*ecdsa.PublicKey`, missing `PrepareSidecarTLSBundle`, `SECP256R1`). |
| Green | `generateServerCert`, `handshake.py`, `bridge_test.go`, then `sidecar_tls.go`, then `TLSTempRoot` plumbing. |
| Refactor | Share the PEM/atomic-write helpers inside `sidecar_tls.go`; keep `sidecar.go` untouched; re-run the whole verification battery. |

## 4. Design decisions

1. **Four keys, not a shared probe key.** The probe credential is mounted read-only into the
   sidecar and consumed by a host-initiated `nerdctl exec` running as sidecar `UID 0`. Giving it a
   distinct key pair keeps the `0600` compartment meaningful even if the main container's client
   key leaks.
2. **CA key in memory only.** `ca.pem` is public and mounted, but `caKey` never touches disk, so a
   reader of the mounted secret volume cannot forge a future server certificate.
3. **`ready` last.** Activation writes the certificate first and the sentinel second, so a poller
   that observes `ready` is guaranteed to observe a complete certificate.
4. **RSA-4096 in tests only where mTLS is exercised.** The `SECP521R1` interop assertion is kept
   verbatim: it models the real host `go-plugin` `AutoMTLS` client, which this slice must not
   break.
5. **No behavioural change to host/UDS mode.** `generateServerCert` is only reached from
   `prepareContainerTCPConfig` (container TCP), and `plugin.Serve` still relies on upstream
   `AutoMTLS`.

## 5. Verification

```bash
gofmt -s -l ./pkg/harnessplugin ./internal/harness/runtime ./internal/sandbox/runtime ./internal/cli
go vet ./...
go test ./pkg/harnessplugin/... ./internal/harness/runtime/... ./internal/sandbox/runtime/... ./internal/cli/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
grep -rnE 'crypto/ecdsa|crypto/elliptic|P256|P-256' --include=*.go pkg internal plugins
grep -rnE 'SECP256R1|P256|P-256|_generate_p256' --include=*.py plugins | grep -v '/\.venv/'
```
