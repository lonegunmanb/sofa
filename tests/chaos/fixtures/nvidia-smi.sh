#!/usr/bin/env bash
set -euo pipefail
if [ -e "${SOFA_GPU_FAULT_FILE:-/tmp/gpu-fault}" ]; then
  echo "0, GPU-00000000-0000-0000-0000-000000000000, NVIDIA Chaos A100, Unknown Error, Disabled"
  exit 0
fi
echo "0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA Chaos A100, 40960, Disabled"
echo "1, GPU-22222222-2222-2222-2222-222222222222, NVIDIA Chaos A100, 40960, Disabled"
