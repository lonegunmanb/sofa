# Quickstart: 080b

Prerequisites: a running `sofa server` with `--api-token` (the snippets use `$TOKEN`), a run that
owns a pending decision card, and (`jq` optional, shown here for readability).

## 1. Find the card

```bash
curl -s -H "Authorization: Bearer $TOKEN" \
  'http://127.0.0.1:8080/api/v1/decisions?status=PENDING' | jq '.decisions[0]'
```

Note the `card_id`, `run_id`, `node_addr`, `priority`, `blocking_count`, and `blocking_nodes`.

## 2. Open the deep link payload (true `O(1)`)

```bash
RUN=run-7
NODE='worker.a'
CARD=card-1

curl -s -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8080/api/v1/decisions/$CARD?run=$RUN&node=$NODE" | jq
```

The server performs one `GetRunState` and at most one `GetNodeState`; no `ListDecisions` fan-out.

## 3. Answer a multi-question card

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  "http://127.0.0.1:8080/api/v1/decisions/$CARD/respond" \
  -d "{
        \"run_id\": \"$RUN\",
        \"node_addr\": \"$NODE\",
        \"answers\": {
          \"db\":   {\"selected_options\": [\"postgres\"], \"text\": \"16\"},
          \"auth\": {\"selected_options\": [\"oauth2\", \"saml\"], \"text\": \"both tiers\"}
        }
      }" | jq
```

An unknown question id or a double selection on a single-select question returns `400`.

## 4. Mint a widget ticket

```bash
TICKET=$(curl -s -X POST -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8080/api/v1/runs/$RUN/decisions/$CARD/widget-ticket?node_addr=$NODE" \
  | jq -r '.ticket')
```

## 5. Fetch the zero-egress widget

```bash
curl -sD - "http://127.0.0.1:8080/api/v1/runs/$RUN/decisions/$CARD/widget?ticket=$TICKET" \
  -o widget.html
```

Expected headers:

```
Content-Security-Policy: sandbox allow-scripts; ... connect-src 'none'; ...
Origin-Agent-Cluster: ?1
Referrer-Policy: no-referrer
X-Content-Type-Options: nosniff
Cache-Control: private, no-store
Content-Type: text/html; charset=utf-8
```

An artifact preview ticket for the same run returns `401` here.
