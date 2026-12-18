# Quickstart Verification

Targeted tests during the edit loop:

```bash
cd plugins/sofa-harness-codex && go test ./internal/server -run 'TestIssue100|TestIssue101|TestClassify|TestFinishTurn' -count=1
cd plugins/sofa-harness-copilot && go test ./internal/server -run 'TestIssue100|TestIssue101' -count=1
pytest -q plugins/sofa-harness-claude/tests/test_issue100_101_error_classification.py
pytest -q plugins/sofa-harness-agy/tests/test_issue100_101_error_classification.py
```

Final changed-package verification:

```bash
(cd plugins/sofa-harness-codex && go test -race -count=1 ./internal/server)
(cd plugins/sofa-harness-copilot && go test -race -count=1 ./internal/server)
pytest -q plugins/sofa-harness-claude/tests
pytest -q plugins/sofa-harness-agy/tests
```

Notes:

- Do not create `.venv` under `/workspace`; use the preinstalled `pytest`.
- Do not modify `plugins/sofa-harness-copilot/internal/server/server.go` or
  `internal/thinkingproxy/**` (owned by a parallel sibling).
