# sofa development & self-hosting sandbox image.
# Compatible with docker, podman, and katacontainer (both driver="docker" and driver="nerdctl").
#
# Base is Debian glibc (docker.io/library/golang:1.27) so manylinux_2_17 / glibc
# agent harness binaries (copilot, claude, codex, agy) run cleanly.
#
# Build from repository root:
#   podman build -f docker/sofa-dev.Dockerfile -t localhost/sofa-dev:go1.27-node22 .
#   docker build -f docker/sofa-dev.Dockerfile -t localhost/sofa-dev:go1.27-node22 -t sofa-dev:go1.27-node22 .

FROM docker.io/library/golang:1.27

ARG NODE_VERSION=22.23.5
ARG NODE_SHA256_AMD64=c54118104acc524633b5abe106bbf44a53126ec8b4e5fa105cb92b5d7de8a1a1
ARG NODE_SHA256_ARM64=
ARG GOPLS_VERSION=latest
ARG GOLANGCI_LINT_VERSION=latest
ARG GOPROXY

# 1. Install Node.js 22 LTS (official Linux tarball, glibc-compatible).
RUN set -eux; \
    arch="$(dpkg --print-architecture)"; \
    case "${arch}" in \
      amd64) node_arch="x64"; expected_sha="${NODE_SHA256_AMD64}" ;; \
      arm64) node_arch="arm64"; expected_sha="${NODE_SHA256_ARM64}" ;; \
      *) echo "unsupported architecture: ${arch}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${node_arch}.tar.gz" -o /tmp/node.tar.gz; \
    if [ -n "${expected_sha}" ]; then \
      echo "${expected_sha}  /tmp/node.tar.gz" | sha256sum -c -; \
    fi; \
    tar -xzf /tmp/node.tar.gz -C /usr/local --strip-components=1 --no-same-owner; \
    rm -f /tmp/node.tar.gz; \
    node -v; \
    npm -v

# 2. Warm npm cache for web/ builds (non-fatal cleanup of temp dir).
COPY web/package.json web/package-lock.json /tmp/web-cache-warmup/
RUN npm ci --prefix /tmp/web-cache-warmup \
    && rm -rf /tmp/web-cache-warmup

# 3. Install Go refactoring and linting tools compiled with the container's Go 1.27 toolchain.
#    Note: golangci-lint is pre-installed for future opt-in use and is not enabled in check-go-quality.go yet.
RUN set -eux; \
    go install "golang.org/x/tools/gopls@${GOPLS_VERSION}"; \
    go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}"; \
    chmod -R a+rX /go/bin; \
    rm -rf /root/.cache/go-build /go/pkg/mod/cache; \
    go version; \
    gopls version; \
    golangci-lint --version

# 4. Install Python plugin dev/test & lint toolchain (venv, pytest, ruff, plugin deps)
#    so Python harness workers never run apt-get or pip install inside sandboxes.
RUN set -eux; \
    export DEBIAN_FRONTEND=noninteractive; \
    apt-get update; \
    apt-get install -y --no-install-recommends python3-venv python3-pip; \
    rm -rf /var/lib/apt/lists/*; \
    python3 -m venv /opt/sofa-pyvenv; \
    /opt/sofa-pyvenv/bin/pip install --no-cache-dir --upgrade pip; \
    /opt/sofa-pyvenv/bin/pip install --no-cache-dir \
      "pytest>=8.3.0" \
      "pytest-asyncio>=0.25.0" \
      "httpx>=0.27.0" \
      "grpcio>=1.70.0" \
      "grpcio-health-checking>=1.70.0" \
      "protobuf>=7.36.2" \
      "cryptography>=44.0.0" \
      "claude-agent-sdk>=0.2.0" \
      "google-antigravity>=0.1.24" \
      "ruff"; \
    ln -sf /opt/sofa-pyvenv/bin/pytest /usr/local/bin/pytest; \
    ln -sf /opt/sofa-pyvenv/bin/ruff /usr/local/bin/ruff; \
    ln -sf /usr/local/go/bin/go /usr/local/bin/go; \
    ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt; \
    ln -sf /go/bin/gopls /usr/local/bin/gopls; \
    ln -sf /go/bin/golangci-lint /usr/local/bin/golangci-lint; \
    chmod -R a+rX /opt/sofa-pyvenv; \
    pytest --version; \
    ruff --version

# 5. Install podman CLI (supports CONTAINER_HOST for container_nesting sidecars).
RUN set -eux; \
    export DEBIAN_FRONTEND=noninteractive; \
    apt-get update; \
    apt-get install -y --no-install-recommends podman; \
    rm -rf /var/lib/apt/lists/*; \
    podman --version

# 6. Install OpenJDK 21 JRE headless so local Java TLC verification works out of the box.
RUN set -eux; \
    export DEBIAN_FRONTEND=noninteractive; \
    apt-get update; \
    apt-get install -y --no-install-recommends openjdk-21-jre-headless; \
    rm -rf /var/lib/apt/lists/*; \
    java -version

# 7. Wrap gopls to auto-reuse a warm per-container daemon (-remote=auto -remote.listen.timeout=15m)
#    for standard queries/refactors when GOOS/GOARCH/GOFLAGS are unset, and pre-warm GOCACHE
#    (standard library normal + race + heavy direct dependencies) and gopls's content-addressed
#    filecache so fresh epoch containers start warm without 60s+ cold builds.
RUN set -eux; \
    mv /go/bin/gopls /go/bin/gopls.real; \
    printf '%s\n' \
      '#!/bin/sh' \
      'if [ -n "${GOOS:-}" ] || [ -n "${GOARCH:-}" ] || [ -n "${GOFLAGS:-}" ]; then' \
      '  exec /go/bin/gopls.real "$@"' \
      'fi' \
      'for arg in "$@"; do' \
      '  case "$arg" in' \
      '    -remote|-remote=*|--remote|--remote=*)' \
      '      exec /go/bin/gopls.real "$@"' \
      '      ;;' \
      '  esac' \
      'done' \
      'case "${1:-}" in' \
      '  references|definition|implementation|call_hierarchy|workspace_symbol|symbols|rename|imports|format|check|codeaction|hover|signature|folding_ranges|highlight|links|semtok|stats)' \
      '    exec /go/bin/gopls.real -remote=auto -remote.listen.timeout=15m "$@"' \
      '    ;;' \
      '  *)' \
      '    exec /go/bin/gopls.real "$@"' \
      '    ;;' \
      'esac' \
      > /go/bin/gopls; \
    chmod 0755 /go/bin/gopls; \
    ln -sf /go/bin/gopls /usr/local/bin/gopls; \
    gopls version

COPY go.mod go.sum /tmp/go-warmup/
COPY nib/sdk/go/go.mod nib/sdk/go/go.sum /tmp/go-warmup/nib/sdk/go/
RUN set -eux; \
    cd /tmp/go-warmup; \
    go build std; \
    go build -race std; \
    go mod download; \
    printf 'package warmup\n\nimport (\n\t_ "github.com/dapr/go-sdk/client"\n\t_ "github.com/go-chi/chi/v5"\n\t_ "github.com/hashicorp/hcl/v2"\n\t_ "github.com/spf13/cobra"\n\t_ "github.com/stretchr/testify/require"\n\t_ "google.golang.org/grpc"\n\t_ "google.golang.org/protobuf/proto"\n)\n' > warmup.go; \
    go build ./...; \
    go build -race ./...; \
    /go/bin/gopls.real check warmup.go || true; \
    cd /; \
    rm -rf /tmp/go-warmup /go/pkg/mod; \
    chmod -R a+rwX /root/.cache

# 8. Install ripgrep (rg), jq, and uv for fast agent search, JSON inspection, and Python workflows.
RUN set -eux; \
    export DEBIAN_FRONTEND=noninteractive; \
    apt-get update; \
    apt-get install -y --no-install-recommends ripgrep jq; \
    rm -rf /var/lib/apt/lists/*; \
    /opt/sofa-pyvenv/bin/pip install --no-cache-dir uv; \
    ln -sf /opt/sofa-pyvenv/bin/uv /usr/local/bin/uv; \
    rg --version; \
    jq --version; \
    uv --version

# 9. Install official Go deadcode reachability analyzer so workers and check-go-quality.go run it directly.
ARG DEADCODE_VERSION=v0.54.0
RUN set -eux; \
    go install "golang.org/x/tools/cmd/deadcode@${DEADCODE_VERSION}"; \
    chmod -R a+rX /go/bin; \
    ln -sf /go/bin/deadcode /usr/local/bin/deadcode; \
    rm -rf /root/.cache/go-build /go/pkg/mod; \
    command -v deadcode

# 10. Build custom golangci-lint with github.com/lonegunmanb/tmgocheck module plugin baked in
#     and install standalone tmgocheck CLI so both `golangci-lint run` and `tmgocheck ./...` work directly.
ARG TMGOCHECK_VERSION=bcfb7a3bb3709e6b9b67b1f2604e3508eccbad73b4ff43e7c45fd3e84a912220
RUN set -eux; \
    gcl_ver="v$(golangci-lint --version | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -n1)"; \
    mkdir -p /tmp/gcl-custom; \
    git clone https://github.com/lonegunmanb/tmgocheck.git /tmp/tmgocheck; \
    git -C /tmp/tmgocheck checkout "${TMGOCHECK_VERSION}"; \
    (cd /tmp/tmgocheck && go build -o /go/bin/tmgocheck ./cmd/tmgocheck); \
    chmod 0755 /go/bin/tmgocheck; \
    ln -sf /go/bin/tmgocheck /usr/local/bin/tmgocheck; \
    printf 'version: %s\ndestination: /tmp/gcl-custom/bin\nname: golangci-lint\nplugins:\n  - module: github.com/lonegunmanb/tmgocheck\n    path: /tmp/tmgocheck\n' "${gcl_ver}" > /tmp/gcl-custom/.custom-gcl.yml; \
    cd /tmp/gcl-custom; \
    golangci-lint custom; \
    cd /; \
    mv -f /tmp/gcl-custom/bin/golangci-lint /go/bin/golangci-lint; \
    chmod 0755 /go/bin/golangci-lint; \
    ln -sf /go/bin/golangci-lint /usr/local/bin/golangci-lint; \
    rm -rf /tmp/gcl-custom /tmp/tmgocheck /root/.cache/go-build /go/pkg/mod; \
    golangci-lint --version; \
    command -v tmgocheck

# 11. Pre-bake pinned TLA+ v1.7.1 tla2tools.jar so local Java TLC verification works
#     offline and on read-only checkouts without creating tools/tla/tla2tools.jar.
ARG TLA2TOOLS_URL=https://github.com/tlaplus/tlaplus/releases/download/v1.7.1/tla2tools.jar
ARG TLA2TOOLS_SHA256=d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5
ENV TLA2TOOLS_JAR=/usr/local/share/tla/tla2tools.jar
RUN set -eux; \
    mkdir -p /usr/local/share/tla; \
    curl -fsSL "${TLA2TOOLS_URL}" -o "${TLA2TOOLS_JAR}"; \
    echo "${TLA2TOOLS_SHA256}  ${TLA2TOOLS_JAR}" | sha256sum -c -; \
    chmod 0644 "${TLA2TOOLS_JAR}"
