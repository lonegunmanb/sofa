# syntax=docker/dockerfile:1

# Combined runtime image for the external Dapr + PostgreSQL deployment reference.
# The release pipeline publishes a sofa-only binary archive, while the work-plane
# examples invoke the standalone nib executable. Building both CLIs into this image
# keeps every command in deploy/external-dapr-postgres/README.md runnable.
#
# Build from the repository root:
#   docker build -f deploy/external-dapr-postgres/Dockerfile -t sofa-external-dapr:latest .

FROM node:22-bookworm-slim AS webui
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY nib/sdk/go/go.mod nib/sdk/go/go.sum ./nib/sdk/go/
RUN go mod download
COPY . .
COPY --from=webui /src/web/dist ./internal/webui/dist
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sofa ./cmd/sofa \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/nib ./nib/cmd/nib

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 sofa \
    && useradd --uid 10001 --gid 10001 --home-dir /var/lib/sofa --create-home --shell /usr/sbin/nologin sofa
COPY --from=build /out/sofa /usr/local/bin/sofa
COPY --from=build /out/nib /usr/local/bin/nib
ENV HOME=/var/lib/sofa
WORKDIR /var/lib/sofa
USER 10001:10001
