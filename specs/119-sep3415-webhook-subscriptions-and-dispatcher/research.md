# Research: Slice 119 — SEP-3415 short-TTL webhooks

## R1 — SEP-3415 webhook delivery model (Appendix A)

The extension standardizes a short-lived server-side subscription: the client supplies a callback
`url`, a Standard Webhooks `whsec_` secret and a cursor; the server answers with a handle, an ISO-8601
`refreshBefore` and the cursor to persist. Because the subscription is explicitly soft state, the
server may forget it at any time; recovery is "call `events/subscribe` again with your cursor". This
is exactly why the design forbids a durable `MCPSubscriptionActor` and `ConfigActor` secret writes:
the client, not the server, is the source of truth.

## R2 — Standard Webhooks v1 signature format

`webhook-id` + `webhook-timestamp` + raw body are joined as
`msgID + "." + timestamp + "." + body`, HMAC-SHA256 is computed with the **Base64-decoded** secret,
and the header is `webhook-signature: v1,<base64>`. Multiple space-separated `v1,` entries are legal,
which is what makes a grace-period key rotation possible. Using the ASCII `whsec_...` string as the
HMAC key produces signatures no standard library accepts — a silent, hard-to-diagnose interop break.

## R3 — Why a safe-to-persist watermark, not "last sent"

Deliveries are concurrent and retried. If a client persisted the cursor of event 6 while event 5 is
still backing off, event 5 would be lost forever after a reconnect. The dispatcher therefore tracks
an ordered in-flight queue and only advances the reported cursor past the **contiguous** terminal
prefix (success, terminal rejection, or exhausted retries).

## R4 — Cursor encoding in slice 118

Cursors are `v1:<journal_epoch>:<seq>` (`mcpjournal.EncodeCursor`). `EventIngestor.Poll` fills
`EventOccurrence.Cursor` (but that field is `json:"-"`, so it never leaks into standard payloads),
and returns `Truncated` when the epoch rotated or the ring evicted below the cursor. `QueryEntries`
still returns the retained window from its first entry, so a truncated poll gives the dispatcher
both the fresh position and the surviving backlog.

## R5 — DNS pinning and SSRF

Resolving in `DialContext` closes the classic TOCTOU gap: validating hostnames at subscribe time
does not stop a DNS rebind before the actual POST. Resolving once per connect attempt and dialing the
literal `ip:port` means the address that was validated is the address that is dialed. `Proxy` must be
nil: a proxy would perform its own resolution and bypass every check.

## R6 — Blocked ranges

`169.254.0.0/16` (AWS/GCP/Azure/OpenStack metadata) and `fe80::/10` are always blocked;
`net.IP.IsUnspecified`/`IsMulticast` catches `0.0.0.0` and multicast. Loopback is blocked outside
`--dev`; inside `--dev` it is allowed except on the control plane's own ports. Private LAN addresses
(`10/8`, `192.168/16`, `172.16/12`) are deliberately allowed: callbacks inside a corporate network
are a first-class use case, and blocking them would make the feature unusable behind NAT.

## R7 — daprd port availability

`daprhost.Manager` allocates the sidecar's HTTP/gRPC ports during `Start`, after `server.New` has
already built the dispatcher. The blueprint's invariant is therefore "pass a closure, never a
snapshot": `BlockedLocalPorts func() []int` is evaluated at dial time, so a webhook fired seconds
after startup sees the real ports.

## R8 — JSON-RPC error codes

`-32602` (InvalidParams) covers malformed delivery objects, bad schemes and undecodable secrets.
`-32024` (Forbidden) covers an unauthenticated principal. `-32027` (CallbackEndpointError) is the
SEP-3415 code for a failed synchronous verification; its `data.reason` is the machine-readable part a
client can branch on, so the six-value enum is enforced in one place.

## R9 — Reply body of a callback is untrusted

`lastError`/`data.reason` must never echo a remote body: a malicious endpoint could inject secrets
back into the control plane's JSON-RPC response. Only classifications cross the boundary.

## R10 — Test seam

The dialer takes injectable `LookupIPAddr` and `DialContext` functions so the matrix (private LAN
allowed, metadata blocked, loopback dev/non-dev, dynamic port, no redirect) is unit-testable without
network access. The dispatcher takes injectable poll interval, retry base and request timeout so the
out-of-order watermark test runs in milliseconds.

## R11 — Why a redirect is never followed

A `302` to `http://169.254.169.254/...` is the textbook SSRF pivot: the initial host is legitimate and
validated, and the redirect target is not. `CheckRedirect: func(...) error { return
http.ErrUseLastResponse }` returns the `3xx` to the caller, which classifies it as a terminal
`http_4xx` failure (the six-value enum has no `redirect` member).
