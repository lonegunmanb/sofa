# Spec: Slice 139 — Repo-Wide P-256 Elimination and RSA-4096 mTLS PKI

**Feature**: `specs/139-repo-p256-elimination-and-rsa4096-mtls-pki/`
**Blueprint**: `docs/stage9/139-repo-p256-elimination-and-rsa4096-mtls-pki.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1–§4
**Depends on**: `138` (cross-kernel `go-plugin` loopback TCP `:19500` handshake and launcher wiring)

## 1. Problem statement

Slice 138 made the harness plugin reachable over `127.0.0.1:<published>` TCP across isolated
kernels, but both ends of that channel are still minted from NIST P-256 elliptic-curve keys:

- `pkg/harnessplugin/plugin.go` generates the container-TCP server certificate with
  `ecdsa.GenerateKey(elliptic.P256(), ...)` and `tls.VersionTLS12`, and marshals the key as
  `"EC PRIVATE KEY"`.
- `ContainerNestingTLSServerDir` does not exist yet, so slice 140's isolated-kernel DinD sidecar
  (`:2376` mTLS) has no server-side PKI at all.
- `plugins/sofa-harness-agy` mints `_generate_p256_cert_pair` (`ec.SECP256R1()`) for both the
  go-plugin listener certificate and the internal loopback hop, and the byte-identical
  `plugins/sofa-harness-claude` copy does the same.
- `internal/harness/runtime/bridge_test.go`'s rogue client certificate is also P-256.

Elliptic-curve P-256 signatures buy nothing here (these are ephemeral, short-lived, adaptively
generated credentials) while fragmenting the crypto policy across Go and Python. Track D §4.2
freezes one policy: **RSA-4096 + SHA-256 everywhere, zero `ECDSA P-256` / `SECP256R1`**.

The second half of the slice is a latent start-up race: generating four RSA-4096 key pairs is
expensive (hundreds of milliseconds each, serialized). If the sidecar certificate is minted only
after `inspect` reports the container IP, the launch naturally serializes *key generation* after
*container start* and blows the readiness deadline. The PKI must therefore be **two-phase**: mint
every private key before `run -d`, and reduce the post-`inspect` step to a single in-memory CA
signature.

## 2. User stories

- **US1 — RSA-4096 container plugin channel**: as a `katacontainer`/`gvisor` agent session, the
  `:19500` go-plugin channel presents and accepts only RSA-4096 certificates over TLS 1.3, and the
  emitted handshake DER certificate is a 4096-bit RSA certificate signed with SHA-256.
- **US2 — RSA-4096 Python handshake**: as an `agy` / `claude` harness plugin, the go-plugin
  listener certificate and the internal loopback certificate are RSA-4096, so no runtime in the
  repo speaks P-256 while host `hashicorp/go-plugin` `AutoMTLS` clients (P-521) keep working.
- **US3 — Two-phase, zero-race sidecar PKI**: as an operator, `nerdctl run -d` for the DinD
  sidecar can begin immediately because every private key already exists on disk; once the
  sidecar IP is known, activation is a single CA signature and an atomic `ready` marker.
- **US4 — Private-key compartmentation**: as a security reviewer, `server-key.pem` and
  `probe-key.pem` are `0600` inside a `0700` host-private root, and the directory mounted into the
  untrusted main container contains only `ca.pem`, `cert.pem` and `key.pem`.
- **US5 — No upstream `go-plugin` regression**: as a host-mode / Linux UDS user, `plugin.Serve`
  keeps the upstream native `AutoMTLS` handshake (P-521) because no `TLSProvider` is injected.

## 3. Functional requirements

- **FR-001** `pkg/harnessplugin/plugin.go` drops `crypto/ecdsa` and `crypto/elliptic`;
  `generateServerCert` uses `rsa.GenerateKey(rand.Reader, 4096)`, `x509.SHA256WithRSA`, a
  `KeyUsage` of `DigitalSignature | KeyEncipherment | CertSign` (no `KeyUsageKeyAgreement`), and
  `x509.MarshalPKCS8PrivateKey` encoded as a `"PRIVATE KEY"` PEM block.
- **FR-002** `prepareContainerTCPConfig` pins `MinVersion: tls.VersionTLS13` and keeps
  `RequireAndVerifyClientCert` with the `PLUGIN_CLIENT_CERT` pool.
- **FR-003** No `TLSProvider` is ever set on the non-container `plugin.Serve(&plugin.ServeConfig{...})`
  branch; upstream `AutoMTLS` must stay active.
- **FR-004** `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py` replaces
  `_generate_p256_cert_pair` with `_generate_rsa4096_cert_pair`
  (`rsa.generate_private_key(public_exponent=65537, key_size=4096)`) and updates every call site;
  the byte-identical `plugins/sofa-harness-claude` mirror is updated the same way so the repo-wide
  Step 5 gate holds.
- **FR-005** `plugins/sofa-harness-agy/tests/test_handshake.py` generates its default client
  certificate from RSA-4096 and asserts the emitted server certificate is an `rsa.RSAPublicKey` of
  `key_size == 4096`; the `SECP521R1` host-interop test at line 193 is preserved untouched.
- **FR-006** `internal/harness/runtime/bridge_test.go`'s `generateRogueClientCert` uses
  `rsa.GenerateKey(rand.Reader, 4096)` and no longer imports `crypto/ecdsa` / `crypto/elliptic`.
- **FR-007** `internal/sandbox/runtime/sidecar_tls.go` exports
  `ContainerNestingTLSClientDir`, `ContainerNestingTLSServerDir`, `ContainerNestingTCPPort`,
  `NestingTLSKeyBits` and `SidecarTLSBundle{OuterHostDir, ServerHostDir, ClientHostDir}`.
- **FR-008** `PrepareSidecarTLSBundle(tempRoot)` creates a `0700` outer root with `0711` `server/`
  and `client/` children, pre-generates all RSA-4096 private keys, signs the in-memory CA, client
  and probe certificates (no `KeyUsageKeyAgreement`), and atomically writes `server/ca.pem`,
  `server/server-key.pem` (`0600`), `server/probe-cert.pem`, `server/probe-key.pem` (`0600`) and
  `client/{ca,cert,key}.pem` — never `server-cert.pem` or `ready`.
- **FR-009** `ActivateServerCert(sidecarIP)` validates the bundle and IP, signs a
  `ExtKeyUsageServerAuth` certificate with `SAN [sidecarIP, 127.0.0.1]` + `localhost` from the
  retained in-memory CA key and server public key, atomically writes `server/server-cert.pem`
  (`0644`) and only then `server/ready` (`0644`, `"ok\n"`).
- **FR-010** `PodmanEngineOptions` gains `TLSTempRoot string`; `PodmanEngine` retains it as
  `tlsTempRoot`; `sofa worker` and both `sofa server` paths pass their resolved temp dir.
- **FR-011** Zero changes under `internal/actor/*`, `internal/third_party/wontonsched`, `web/*`.
- **FR-012** The repository contains no `crypto/ecdsa`, `crypto/elliptic`, `P256`, `P-256`,
  `SECP256R1` or `_generate_p256` occurrence in Go or Python sources (the `SECP521R1` interop test
  excepted).

## 4. Non-functional requirements

- **NFR-001** All new tests are Tier 1: in-memory certificates, `127.0.0.1:0` listeners, no
  container runtime, no external network, no process spawn.
- **NFR-002** `gofmt -s`, `go vet ./...`, `go test ./... -count=1`, and
  `go run ./scripts/check-go-quality.go` pass.
- **NFR-003** `ActivateServerCert` performs one RSA signature only; its unit test asserts
  `< 100ms` so a regression that re-generates a 4096-bit key in phase two fails loudly.
- **NFR-004** No DinD container orchestration (run args, loop-ext4/`tmpfs`, five-step teardown)
  is introduced here; that remains slice `140`.

## 5. Out of scope

`katacontainer`/`gvisor` `BuildIsolatedSidecarRunArgs`, sidecar prompts and Tier 2 E2E (`140`);
workers API/CLI projection (`141`); Vue UI (`142`); any change to `internal/actor/*` or
`internal/third_party/wontonsched`.
