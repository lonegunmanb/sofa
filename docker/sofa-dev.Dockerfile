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
