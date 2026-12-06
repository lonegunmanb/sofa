# Quickstart: Slice 119 — SEP-3415 webhook delivery

## 1. Run the server in dev mode

```bash
sofa server --dev --listen 127.0.0.1:8080
```

`--dev` already permits plaintext `http://` callback URLs and loopback targets. On a distributed
server, opt in explicitly:

```bash
sofa server --listen 0.0.0.0:8080 --api-token "$SOFA_API_TOKEN" \
  --mcp-allow-insecure-webhooks
```

Plaintext remains opt-in; keep it off in production and use `https://` callbacks.

## 2. Generate a Standard Webhooks secret

```bash
python3 - <<'PY'
import base64, os
print("whsec_" + base64.b64encode(os.urandom(32)).decode())
PY
```

The service decodes 24–64 raw bytes after stripping `whsec_`; the ASCII form is never used as an
HMAC key.

## 3. Subscribe

```bash
curl -sS -X POST http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer $SOFA_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "jsonrpc": "2.0", "id": 1, "method": "events/subscribe",
    "params": {
      "name": "sofa.control.event",
      "delivery": {"mode": "webhook", "url": "http://127.0.0.1:9099/cb", "secret": "whsec_..."},
      "cursor": null,
      "ttlMs": 900000
    }
  }'
```

The callback receives a signed `verification` envelope first and must echo the challenge:

```python
from http.server import BaseHTTPRequestHandler, HTTPServer
import json

class H(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        if body.get("type") == "verification":
            self.wfile.write(json.dumps({"challenge": body["challenge"]}).encode())
        else:
            print("event", body["eventId"], "cursor", body["cursor"])

HTTPServer(("127.0.0.1", 9099), H).serve_forever()
```

## 4. Verify a signature

```python
import base64, hashlib, hmac

def verify(secret: str, msg_id: str, ts: str, body: bytes, header: str) -> bool:
    key = base64.b64decode(secret.removeprefix("whsec_"))
    expected = base64.b64encode(
        hmac.new(key, f"{msg_id}.{ts}.".encode() + body, hashlib.sha256).digest()
    ).decode()
    return any(part.strip() == f"v1,{expected}" for part in header.split(" "))
```

## 5. Persist the cursor

Store `cursor` from the delivery body (or the subscribe response) only after your handler returns
`2xx`. That value is the contiguous safe-to-persist watermark; it never moves past an event that is
still being retried.

## 6. Recover after a restart

Re-subscribe with the stored cursor. The server replays the backlog from the durable journal; if the
ring evicted it, you first receive `{"type": "gap", "cursor": "<fresh>"}` and should refresh a
snapshot before continuing.

## 7. Unsubscribe

```bash
curl -sS -X POST http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer $SOFA_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":2,"method":"events/unsubscribe","params":{
        "name":"sofa.control.event",
        "delivery":{"url":"http://127.0.0.1:9099/cb"}}}'
```

Subscriptions also expire at `refreshBefore` (≤ 30m), so a crashed client leaves no residue.
