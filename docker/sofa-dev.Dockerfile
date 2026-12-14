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
