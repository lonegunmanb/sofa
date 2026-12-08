#!/usr/bin/env bash
# Fetch and verify the pinned tla2tools.jar used by the containerised TLC gate.
set -euo pipefail

TLA2TOOLS_VERSION="v1.7.1"
TLA2TOOLS_SHA256="d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5"
TLA2TOOLS_URL="${TLA2TOOLS_URL:-https://github.com/tlaplus/tlaplus/releases/download/${TLA2TOOLS_VERSION}/tla2tools.jar}"

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
target_dir="${repo_root}/tools/tla"
target="${target_dir}/tla2tools.jar"

mkdir -p "${target_dir}"

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo "ERROR: no sha256sum or shasum available" >&2
    exit 1
  fi
}

if [ -f "${target}" ]; then
  current="$(sha256_of "${target}")"
  if [ "${current}" = "${TLA2TOOLS_SHA256}" ]; then
    echo "tla2tools.jar already pinned (${TLA2TOOLS_SHA256})"
    exit 0
  fi
  echo "Existing tla2tools.jar has unexpected sha256 ${current}; re-downloading" >&2
  rm -f "${target}"
fi

echo "Downloading ${TLA2TOOLS_URL}"
if command -v curl >/dev/null 2>&1; then
  curl -fsSL "${TLA2TOOLS_URL}" -o "${target}.tmp"
elif command -v wget >/dev/null 2>&1; then
  wget -q "${TLA2TOOLS_URL}" -O "${target}.tmp"
else
  echo "ERROR: neither curl nor wget is available" >&2
  exit 1
fi

actual="$(sha256_of "${target}.tmp")"
if [ "${actual}" != "${TLA2TOOLS_SHA256}" ]; then
  rm -f "${target}.tmp"
  echo "ERROR: sha256 mismatch for tla2tools.jar" >&2
  echo "  expected: ${TLA2TOOLS_SHA256}" >&2
  echo "  actual:   ${actual}" >&2
  exit 1
fi

mv "${target}.tmp" "${target}"
echo "Pinned ${target} (sha256 ${TLA2TOOLS_SHA256})"
