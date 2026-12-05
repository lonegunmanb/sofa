# Quickstart — 067 Workers Observability

## 1. Start a control plane

```bash
# dev, co-located registry + in-process backend
go run ./cmd/sofa server \
  --dev \
  --listen 127.0.0.1:8080 \
  --config examples/hello.sofa.hcl
```

Set a token if you are not in `--dev` tokenless mode:

```bash
export SOFA_TOKEN="$(cat ~/.sofa/token)"
```

## 2. Inspect with curl

```bash
# healthy + suspect only (default)
curl -s -H "Authorization: Bearer $SOFA_TOKEN" \
  http://127.0.0.1:8080/api/v1/workers | jq .

# include DEAD records retained for 24h
curl -s -H "Authorization: Bearer $SOFA_TOKEN" \
  'http://127.0.0.1:8080/api/v1/workers?include_dead=true' | jq '.workers[].process_id'

# just the queue funnel
curl -s -H "Authorization: Bearer $SOFA_TOKEN" \
  http://127.0.0.1:8080/api/v1/workers | jq '.pending_claims[].last_rejections'
```

Expected failure modes:

```bash
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/api/v1/workers
# 401 when a token is configured

# distributed mode without a reachable Dapr sidecar → 503
# {"error":"process registry is not configured"}
```

## 3. Inspect with the CLI

```bash
sofa workers list
```

```
PROCESS_ID  HOST/OS        STATUS   CPU (USED/ALLOC)  MEMORY (USED/ALLOC)  GPUS (USED/HEALTHY/TOTAL)  NOTES
cpu-1       cpu-1-host/linux  HEALTHY  3.5 / 16.0     3.0 / 16.0           0/0/0                      reserved-queue-#1,host-enabled
gpu-1       gpu-1-host/linux  HEALTHY  2.0 / 8.0      8.0 / 32.0           1/1/2                      -

Pending Queue
LEASE_KEY     RUN    NODE          CPU         MEMORY    GPUS  ATTEMPTS  REJECTIONS
claim-run-3   run-3  worker.train  8.0 cores   4.0 GiB   2     3         unhealthy_or_dead=0 host_disabled=0 constraint=2 cpu_memory=0 device=1 active_drain=1
```

```bash
sofa workers list --all        # include DEAD
sofa workers list --json       # raw envelope, pipe into jq
sofa workers list --server http://127.0.0.1:8080 --token "$SOFA_TOKEN"
```

## 4. Browser flow

1. Save a token (if required): click `API Token` in the top bar, paste, `Save`.
2. Click **Workers** in the nav (or open `/#/workers`).
3. The page polls every 5s and refreshes immediately when the tab becomes visible again.
4. **Desktop**:
   - Hover a colored segment → tooltip with `run_id` / `node_addr` / CPU / memory; every
     segment and GPU tile sharing that `run_id` highlights across all cards.
   - Click a segment or leased GPU tile → navigates to
     `/#/runs/<run_id>?node=<node_addr>`.
   - Click `Active Leases (N)` → compact lease list for precise selection.
5. **Touch** (`hover: none`):
   - First tap selects the lease, expands the inline ownership strip and shows
     `跳转节点 ↗`; it does **not** navigate.
   - Tap `跳转节点 ↗` to navigate.
6. **Triage**:
   - `Reserved for Queue #1` badge + amber hatched ghost segment = head-of-line drain
     reservation shadowing capacity.
   - GPU header `已占 X / 健康 Y · 队首预留需 Z 卡（顺风车可借余量: N 卡）` = occupancy,
     health, queue-#1 reservation, and how many healthy cards a sidecar run could borrow.
   - Red `Unhealthy` tiles carry `health_desc` — those cards are never counted as borrowable.
   - `Placement Failures Funnel` lists each queued node with its six rejection counters;
     click a queued node to jump back to that run's DAG node.

## 5. Run the slice's tests

```bash
go test ./internal/server/... ./internal/cli/... -count=1
npm --prefix web run typecheck
npm --prefix web test -- --run src/router.spec.ts src/api/client.spec.ts src/views/WorkersView.spec.ts
```

## 6. Rebuild the embedded UI

```bash
go run ./scripts/build-webui.go
git status --short internal/webui/dist   # should be empty on a clean tree
```
