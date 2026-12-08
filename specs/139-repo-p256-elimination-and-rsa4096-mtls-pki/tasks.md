# Tasks: Slice 139 — Repo-Wide P-256 Elimination and RSA-4096 mTLS PKI

**Feature**: `specs/139-repo-p256-elimination-and-rsa4096-mtls-pki/`
**Blueprint**: `docs/stage9/139-repo-p256-elimination-and-rsa4096-mtls-pki.md`
**Legend**: `TDD` = the test was written and observed **failing** before the implementation task.

## Phase 1 — Reconnaissance and spec-first artifacts

- [x] **T001** Read the blueprint Steps 1–5 and the Track D constraints (§1–§4) in
  `docs/stage9/README.md` / `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md`;
  audited every live P-256 occurrence (`pkg/harnessplugin/plugin.go`,
  `plugins/sofa-harness-agy/{src,tests}`, the byte-identical `plugins/sofa-harness-claude` mirror,
  `internal/harness/runtime/bridge_test.go`) and confirmed `plugin.ServeConfig` has no
  `TLSProvider`.
- [x] **T002** Author `spec.md` (problem statement, US1–US5, FR-001..FR-012, NFR-001..NFR-004,
  out-of-scope) and `plan.md` (two-phase PKI design, file plan, Red→Green→Refactor, decisions).

## Phase 2 — Go container plugin channel (TDD)

- [x] **T003** (TDD) `pkg/harnessplugin/plugin_test.go`: add `TestPrepareContainerTCPConfigUsesRSA4096`
  which sets `PLUGIN_CLIENT_CERT` from an RSA-4096 self-signed PEM, calls
  `prepareContainerTCPConfig()`, base64-decodes the emitted DER and asserts `*rsa.PublicKey`,
  `N.BitLen() == 4096`, `x509.SHA256WithRSA`, and `KeyUsageKeyAgreement == 0`.
  Red observed: `got *ecdsa.PublicKey` / `ecdsa` algorithm. (FR-001, FR-002)
- [x] **T004** `pkg/harnessplugin/plugin.go`: drop `crypto/ecdsa`/`crypto/elliptic`, add
  `crypto/rsa`; `generateServerCert` signs `x509.SHA256WithRSA` with PKCS#8 `"PRIVATE KEY"`;
  `KeyUsage` loses `KeyUsageKeyAgreement`; `MinVersion` becomes `tls.VersionTLS13`.
  (FR-001, FR-002, FR-003)
- [x] **T005** `internal/harness/runtime/bridge_test.go`: `generateRogueClientCert` uses
  `rsa.GenerateKey(rand.Reader, 4096)`; drop the EC imports. Existing mTLS rejection tests stay
  green. (FR-006)

## Phase 3 — Two-phase sidecar PKI (TDD)

- [x] **T006** (TDD) create `internal/sandbox/runtime/sidecar_tls_test.go` with
  `TestSidecarTLSBundleTwoPhaseUsesRSA4096Strictly`,
  `TestSidecarTLSPrivateKeyPermissionsAndDirectoryIsolation`,
  `TestSidecarTLSMutualHandshakeEnforced`, `TestActivateServerCertRejectsInvalidIP`.
  Red observed: `undefined: sandboxruntime.PrepareSidecarTLSBundle` / `SidecarTLSBundle`.
  The mutual-handshake case needed one further refactor: a TLS 1.3 client finishes its handshake
  before the server has verified its certificate, so the assertion now performs an application
  round trip and observes the rejection alert. (FR-007..FR-009)
- [x] **T007** create `internal/sandbox/runtime/sidecar_tls.go`: exported constants,
  `SidecarTLSBundle`, `PrepareSidecarTLSBundle` (0700 outer / 0711 children / four RSA-4096 keys /
  `0600` server+probe keys / no `server-cert.pem`, no `ready`), `ActivateServerCert`
  (single in-memory CA signature, `SAN [ip, 127.0.0.1]`, `server-cert.pem` then `ready`), and the
  atomic `writeAtomicFile` helper. (FR-007..FR-009)

## Phase 4 — Python handshake policy (TDD)

- [x] **T008** (TDD) `plugins/sofa-harness-agy/tests/test_handshake.py`: the default
  `_generate_client_cert_pair()` becomes RSA-4096 (new `curve is None` branch using
  `rsa.generate_private_key(public_exponent=65537, key_size=4096)` and SHA-256) while
  `_generate_client_cert_pair(ec.SECP521R1())` keeps the SHA-512 host-interop case required by
  `hashicorp/go-plugin` AutoMTLS. The equivalent RSA identity assertions
  (`isinstance(pub, rsa.RSAPublicKey)`, `pub.key_size == 4096`) live in the agy/claude DER test
  `test_prepare_handshake_emits_one_unpadded_base64_der_line`, which asserted
  `ec.SECP256R1` before this slice. (FR-005)
- [x] **T009** `plugins/sofa-harness-agy/src/sofa_harness_agy/handshake.py`: `ec` →
  `rsa`, `_generate_p256_cert_pair` → `_generate_rsa4096_cert_pair`
  (`rsa.generate_private_key(public_exponent=65537, key_size=4096)`), update all call sites and
  the P-256 docstrings. (FR-004)
- [x] **T010** Mirror T008/T009 into `plugins/sofa-harness-claude/{src,tests}` so the repo-wide
  Step 5 Python gate (`SECP256R1|P256|P-256|_generate_p256`) is clean. (FR-004, FR-012)

## Phase 5 — Engine plumbing

- [x] **T011** (TDD) `internal/sandbox/runtime/podman_tls_test.go` asserts the trimmed root is
  retained and that an unset root stays empty; red observed: `unknown field TLSTempRoot in struct
  literal of type PodmanEngineOptions` / `engine.tlsRoot undefined`. Then
  `internal/sandbox/runtime/podman.go` gains `PodmanEngineOptions.TLSTempRoot`, the
  `PodmanEngine.tlsTempRoot` field and the `tlsRoot()` accessor for slice 140. (FR-010)
- [x] **T012** `internal/cli/worker_cmd.go` (daemon `containerEng`, per-task `nodeEng`) and
  `internal/cli/server_cmd.go` (`runDevServer` `containerEng` + `nodeEng`, `runDistributedServer`
  `eng`, which reuses `DevWorkerTempDir(absState, "")` when a state dir exists and `os.TempDir()`
  otherwise) pass the resolved temp root at every `NewPodmanEngine` construction site. (FR-010)

## Phase 6 — Verification

- [x] **T013** `gofmt -s` over the touched Go packages; `go vet ./...`;
  targeted `go test` for `pkg/harnessplugin`, `internal/harness/runtime`,
  `internal/sandbox/runtime`, `internal/cli`; then `go test ./... -count=1`; then
  `go run ./scripts/check-go-quality.go`.
- [x] **T014** Run the repo-wide Go/Python P-256 static gates from blueprint Step 5, confirm
  `git status` shows zero changes under `internal/actor/`, `internal/third_party/wontonsched/`,
  and write `/.sofa/artifacts/summary.md`. (NFR-001..NFR-004)
