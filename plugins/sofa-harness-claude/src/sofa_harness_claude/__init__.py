"""sofa-harness-claude: sofa AgentHarness plugin for Anthropic Claude Code."""

from __future__ import annotations

import sys
from pathlib import Path

# The generated stubs live under <package>/proto, which the installed bundle does
# not put on sys.path (site-packages only contains the package itself), so every
# `from sofa.harness.v1 import ...` relies on this bootstrap.
_PROTO_ROOT = str(Path(__file__).resolve().parent / "proto")
if _PROTO_ROOT not in sys.path:
    sys.path.insert(0, _PROTO_ROOT)

__version__ = "0.1.0"
HARNESS_NAME = "claude"

__all__ = ["__version__", "HARNESS_NAME"]
