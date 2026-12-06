# PrinterBridge Phase 2 Design: Credentials, CUPS Queues, EWS Fallback, Host Agent

Status: design reviewed with Codex over 12 rounds; final whole-document review found no HIGH/MEDIUM issues. Phase 0 implemented (code reviewed with Codex over 5 rounds; no HIGH/MEDIUM issues remain). Phase 1 implemented (code reviewed with Codex over 11 rounds; no HIGH/MEDIUM/LOW issues remain). Phase 2 implemented (code reviewed with Codex over 2 rounds; no HIGH/MEDIUM/LOW issues remain). Phase 3 implemented (code reviewed with Codex over 4 rounds; no HIGH/MEDIUM/LOW issues remain; the HP LEDM adapter ships disabled until hardware-verified). Phase 4 implemented (code reviewed with Codex over 3 rounds; no HIGH/MEDIUM/LOW issues remain; agent routes require the server to terminate TLS itself — trusted-proxy mode is deferred; Windows Bidi supply reads are not implemented).
Constraints carried over from phase 1: pure Go, CGO_ENABLED=0; bbolt; secrets sealed with AES-256-GCM + AAD + master key file; APIs never return decrypted secrets; single admin; default bind 127.0.0.1:8787 (LAN needs TLS or --allow-insecure-http); API tokens read/operate.

Implementation order: Phase 0 → 1 → 2 → 3 → 4. Later: authenticated EWS per adapter, Windows Bidi (experimental).

---

## Phase 0 — Foundations

### 0.1 Typed endpoints
`PrinterRecord.Endpoint {Kind, ...}`:
- `network_printer {ipv4}`: current behavior (SNMP + IPP default paths, later EWS).
- `ipp_queue {scheme http|https, host, port, path}`: canonical form (lowercase scheme/host, explicit port, byte-exact path, no userinfo/query/fragment). Only that exact path is queried; no default paths; no SNMP/EWS against the host. Physical device connectivity is "unknown" unless the queue reports evidence (e.g. `offline-report`, `connecting-to-device`).
- `agent_queue {agent_id, local_queue_key}`: server-owned mapping (Phase 4).
Uniqueness key per kind. Existing records migrate to `network_printer`.

### 0.2 Structured observation outcome
- `Snapshot.Stages[] = {source: snmp|ipp|ews|agent, outcome: ok|partial|failed|skipped|unsupported, err_code, inventory_complete, inventory_scope}`; `inventory_scope` ∈ `snmp:prtMarkerSupplies | ipp:marker | ews:<adapter> | agent:<queue>`.
- Slot presence `{first_seen, last_seen_by_scope}` is separate from slot value `{level, source, observed_at, rule_id, rule_version, level_state}`.
- Reachability is decided only by the endpoint kind's primary stage (SNMP / IPP queue / agent report freshness). Optional stage failures (IPP supplement, EWS) never imply offline.
- A slot's Missing counter advances only from a complete inventory of the scope owning its presence.
- Cartridge-replacement heuristic compares same-source readings only.
- Values expire after max(3 × poll interval, 1 h): shown as "过期" and evaluated as `SampleUnknown`. The maintenance scheduler triggers this re-evaluation at expiry even without a new successful poll.
- Replaces string-based `DataQuality`.

### 0.3 Destination security policy (shared by IPP and EWS)
- Dial only the endpoint's approved scheme/host/port. Resolve once per poll and dial the pinned resolved IP (custom DialContext), so DNS rebinding cannot switch targets mid-poll.
- The resolved IP must be in "allowed networks" (default RFC1918 + configured scan-target CIDRs). Always deny loopback, link-local (169.254/16, fe80::/10), multicast, unspecified, and cloud metadata addresses.
- Proxy disabled. ≤3 redirects, same scheme+host+port only, never https→http. Response-advertised URIs (printer-uri-supported, form actions, foreign Location) are never followed.
- Caps: decompressed bytes counted; 2 MB per page, 4 MB per poll; overflow detected with a limit+1 read; truncation = failure. Bounded page/request counts. All timeouts derive from the per-device deadline.
- Credentials are sent only over verified TLS (0.4). Plain-HTTP auth requires a per-endpoint admin "allow insecure auth" flag (recorded who/when, shown as a warning). The existing `InsecureSkipVerify` stays only for anonymous IPP.
- URI userinfo is rejected.

### 0.4 TLS trust (per endpoint origin, `trust_revision`)
Mutually exclusive modes:
- `pinned`: accept iff leaf SPKI SHA-256 == approved pin; chain is not consulted.
- `ca`: chain to the admin CA bundle only (no system roots) AND hostname/IP SAN matches the endpoint origin.
- `system`: system roots + hostname; hostname endpoints only.
- `none`: anonymous only; authenticated requests refused.

Rules:
- Enforced in `tls.Config.VerifyConnection`, which runs on full and resumed handshakes; session resumption is disabled for authenticated transports.
- First contact with an unpinned self-signed endpoint: anonymous handshake only; store a pending `{endpoint_id, origin, spki_sha256, observed_at, trust_revision}`; the admin approves it in the UI. Approving a stale pending item returns 409.
- A fingerprint change stops authenticated requests and creates a new pending approval; anonymous collection may continue.
- Authenticated transports are keyed by (endpoint_id, trust_revision); retired transports refuse RoundTrip and close idle connections.

---

## Phase 1 — Credentials and bindings

### Data model
- `Credential {id, name, kind (snmp_v2c|snmp_v3|http_basic|ipp_basic), typed non-secret config, sealed fields (AAD "cred/<id>/<field>"), enabled, revision, created/updated}`
- `Binding {id, protocol (snmp|ipp|ews), selector {printer_id | cidr | default}, optional vendor filter, credential_id | deny, revision}`
- `UseResult {credential_id, endpoint_id, protocol, attempted_at, outcome_code}`: bounded ring per endpoint.
- `Lockout {device_id, account_key, consecutive_failures, cooldown_until, last_failure_at}`
- `IdentityAlias {identity (spki|engineID|serial) → device_id}`
- Agent enrollment codes and agent keys live in separate buckets, as SHA-256 hashes, outside the credential store.

### Resolution, per (endpoint, protocol)
- Order: explicit printer binding → longest-prefix CIDR → explicitly enabled default.
- Equal-prefix ties are rejected at save time. `deny` stops inheritance.
- The vendor filter only narrows a binding (device-controlled strings never grant).
- Exactly one credential per (endpoint, protocol) per poll; no fallback to weaker bindings on failure.
- Authenticated EWS is never used during discovery scans, only on admin-approved records.

### Identity before authentication
- Every poll with an authenticated stage starts with an anonymous identity probe where possible: anonymous IPP/EWS serial, or SNMP serial via an admin-declared public read community.
- On mismatch: skip authenticated stages, enter identity review, and suspend auth until the review is resolved.
- When identity cannot be established anonymously, authentication runs only with cryptographic transport identity: pinned/ca/system TLS, or SNMPv3 with an engineID pinned at approval. Otherwise the admin must give an explicit per-endpoint "accept unauthenticated identity" acknowledgement.
- SNMPv3 engineID pinning applies to all v3 bindings; a new engineID is never adopted automatically (it suspends auth and asks for approval).
- SNMPv2c is labeled "明文传输" in the UI. Docs state that serial matching is not cryptographic.

### Auth gate (lockout + policy barrier)
- Lockout key = (device_id, account_key).
  - device_id is a stable internal ID (the record ID), unchanged by identity review or trust rotation.
  - account_key = protocol + lowercased username, independent of which Credential record holds it.
- Lockout counting:
  - Only definitive auth failures count: HTTP 401/403 after valid TLS; IPP not-authenticated/forbidden; SNMPv3 usmStats WrongDigests/UnknownUserNames/DecryptionErrors.
  - Timeouts and network errors never count.
  - v2c has no lockout, because a wrong community is indistinguishable from a timeout.
  - After 2 consecutive failures, exponential cooldown from 15 min to a 6 h cap, shared by scans, polls and the Test button, persisted across restarts.
  - Counters and cooldowns belong to the account domain (device_id, account_key), never to a Credential record. Replacing a secret does NOT reset the domain. The only resets are:
    - an explicit admin "reset lockout" on the domain (audited), which cancels registered submissions for that domain under P.Lock;
    - a successful authenticated submission in that domain.
  - Only failures, cooldowns and timestamps are persisted. In-flight reservations exist only in memory, so a crash cannot block anything.
- Global policy RWMutex P. Each domain has a semaphore with one outstanding submission per lockout domain. Lock order: P before the bbolt tx. Semaphores are never acquired while holding P.
- Submission protocol, for every credential submission including each retry or challenge step:
  1. Under P.RLock, resolve the canonical domain D through the alias table. If D has an active merge op, release P, wait on op.done, and retry.
  2. Acquire D's semaphore, outside P.
  3. Under P.RLock:
     - Re-resolve; if the canonical domain changed or D now has a merge op, release P, release D's semaphore, and retry from step 1.
     - In a bbolt read tx, read the committed credential, binding-resolution, identity and trust revisions; check cooldown.
     - If valid, register `{key, revisions, cancel, transport_rev}` with context.WithTimeout(10 s). This registration is the submission-start boundary.
  4. Send with that context. Every dial, handshake, read, write and SNMP send/recv takes its deadline from the context.
  5. Deferred, network-free cleanup removes the registry entry and releases the semaphore on every exit path.
  6. Two separate commits:
     - **Auth accounting** is always committed, regardless of policy changes. A definitive auth failure (or a success) is applied to the canonical account domain the submission was registered under, resolved through the alias table at commit time, so a failure recorded during or after a merge lands in the surviving domain. It is applied in a write tx under P.RLock, so it serializes with admin resets and merges (both take P.Lock).
       - Reset ordering uses no epochs. Each registered submission has an in-memory registry entry with a `reset_invalidated` flag.
       - An admin reset of a domain runs under P.Lock:
         1. If the domain has an active merge op, it waits on op.done (outside P) and retries, so resets never overlap merges.
         2. It sets `reset_invalidated` on every registered submission whose canonical domain is the reset domain (resolved through aliases, so submissions registered under a since-merged domain are included).
         3. It cancels those submissions and clears the persisted counters in the same critical section.
       - Accounting runs before the deferred registry cleanup and skips any failure whose own entry is `reset_invalidated`. Merges never touch the flag.
       - Secret replacement does not invalidate anything.
     - **Observation data** (supplies, status, history) commits only if all captured revisions are still current; otherwise it is discarded as "superseded".
- Admin policy write (credential, binding, identity, trust; one helper):
  1. P.Lock.
  2. Commit the bbolt tx with revision bumps.
  3. Retire changed transports and cancel registered submissions whose revisions are now stale.
  4. P.Unlock.
  5. Wait, outside P and bounded at 10 s, for the cancelled submissions to clean up.
  6. Respond with `{in_flight_cancelled, drained}`. The UI shows "已取消 n 个进行中的请求" / "仍有请求在结束中"; the result is audited.
- Guarantee: any submission registered after a policy commit uses the new policy. A submission registered before it may still transmit until its cancellation takes effect, bounded by the 10 s lifetime. This exception is documented; sent bytes cannot be recalled, so rotate the secret on the device if exposure matters.
- Domain merge, when an approval links an identity already aliased to another device_id:
  1. P.Lock; resolve canonical X and Y. If X == Y, only add the alias.
  2. If X or Y has a merge op, capture its done channel, unlock, wait, and retry.
  3. Otherwise create an op and set X.merge = Y.merge = op.
  4. Commit the merged lockout state (max failures, later cooldown; the older device_id survives), the alias, and re-keyed entries.
  5. Cancel the submissions of both domains; P.Unlock.
  6. Drain by acquiring both semaphores in stable device_id order, then releasing them.
  7. P.Lock; the owner clears both merge fields and closes op.done exactly once; P.Unlock.
- Aliases are only ever added. A split requires an audited admin lockout reset.

### Migration
After the key loads, in one write tx:
1. Decrypt the old Settings SNMP fields (old AAD).
2. Reseal them as a default snmp credential plus a default binding.
3. Delete the old Settings secret fields and set the migration version.

From that version on, the Settings API no longer accepts or uses SNMP secrets; SNMP settings are managed only on the credentials page.

The migration is idempotent.

### API (admin session only, CSRF + Origin; any API token → 403)
> Route paths below are the design-time names. The shipped routes live under `/api/v1/` (for example `/api/v1/credentials`, `/api/v1/printers/{id}/tls-trust/approve`); see [api.md](api.md) and `internal/server/web.go`.

- `GET/POST /api/credentials`, `PATCH/DELETE /api/credentials/{id}`
  - The revision is required.
  - Each secret field takes `{"op":"keep"|"replace"|"clear","value"}`.
- `GET /api/credentials/{id}/usage`
  - A delete preview that includes inherited bindings.
  - DELETE re-checks it in the same tx against the preview's revisions.
- `GET/POST /api/bindings`, `PATCH/DELETE /api/bindings/{id}`
- `POST /api/credentials/{id}/test {endpoint_id}`
  - Existing, approved endpoints only.
  - Goes through the auth gate.
- `GET /api/trust/pending`, `POST /api/trust/{endpoint_id}/approve {spki, trust_revision}`
- Responses carry metadata and `has_<field>` flags only.
- Audit events (actor, action, time, no secret values) go to a bounded audit bucket that the UI can show.

### Ops
- README section: back up the DB and key file together, and how key rotation reseals everything.
- On Windows, check the data-dir ACL at startup and warn if Everyone or Users can read it.

---

## Phase 2 — CUPS / IPP queues
- `ipp_queue` endpoints (0.1), `ipp_basic` via bindings, transport per 0.3 and 0.4.
- The add-printer UI gets a "共享队列 (IPP/CUPS)" option with a URI field.
- No SNMP or EWS against queue hosts.

---

## Phase 3 — EWS fallback (anonymous first)

### Pipeline
- Runs after SNMP/IPP inside the same per-device deadline, with its own sub-budget of about 5 s.
- Fills only missing or unknown slots.
- Matches to existing slots by unique (color, type) or an explicit rule mapping. Ambiguous matches are dropped, never duplicated.

### Profile schema
- The `ews` block requires `enabled: true` and a `models` guard (regex on the model; optional firmware guard).
- Paths are relative, start with "/", contain no "..", and have no scheme, host or templating from device data.
- GET only, with no custom headers. Login flows come later, as one hard-coded style per adapter (no generic form automation).
- Each supply is a row selector plus row-relative field selectors.
- Limits: profile file 64 KB, ≤8 pages, ≤32 supply rules.

### Parsing
- XML uses `encoding/xml` token streaming, JSON uses `json.Decoder` tokens, and HTML uses the `x/net/html` Tokenizer.
- Depth (64) and node (50k) counters abort mid-stream. We build our own tree only after the counters pass.
- Our own restricted selector language: child/descendant steps, tag, attr-equals, nth, text().
  - Selectors compile at profile load.
  - Evaluation has a step budget of 200k node visits per page.
  - The context deadline is checked inside parser and selector loops.
- No antchfx dependency. No regex in extraction or selectors in v1. The `models` guard is the only regex: RE2 (Go `regexp`), compiled at load, pattern ≤ 256 bytes, matched against model strings ≤ 256 bytes.
- Exceeding any limit gives the outcome `failed:limit`.

### Scope and dumps
- The first release ships ONE hardware-verified adapter. Further adapters only after real dumps.
- `dump --ews` records extracted fields plus page-structure fingerprints only.
- `--ews-raw` is an explicit opt-in. It writes locally with structural redaction (form values, address-book/job tables, scripts, cookies, credential/token/user/email patterns) and prints a warning to inspect before sharing.
- Dumps never contain auth headers, cookies, or login bodies/responses.
- LastError and notification texts pass through a sanitizer (strip URL userinfo/query, truncate). Captured HTML is never rendered as HTML.

---

## Phase 4 — Host agent (USB printers on Windows/Linux)

### Transport
- Outbound HTTPS push with jitter and a bounded backlog (1 h / 1 MB).
- Agent routes `/agent/v1/*` have their own auth (agent key ≠ API token) and a protocol version header.
- Agent routes are enabled only if:
  - the server terminates TLS itself, or
  - trusted-proxy mode is on: backend on loopback/unix socket or mTLS with specific proxy cert identities; X-Forwarded-* honored only from configured proxy sources, with the proxy required to overwrite them.
- No insecure override, even with --allow-insecure-http.
- Cookie, Origin and external-origin logic share the same trusted-proxy policy.

### Enrollment
1. The admin creates a code: 128-bit, 15 min TTL, single use, stored hashed, attempts rate-limited.
2. Run `printerbridge agent enroll -server https://host:8787 [-server-fingerprint sha256:...]`. The code is read from stdin or a prompt only, never from argv or a URL.
3. The server returns agent_id plus an agent key, stored server-side as a hash.
4. The agent stores the key readable only by the service account: 0600 on Linux; on Windows, ACL SYSTEM/Administrators, verified at start.

Re-enrollment issues a new agent_id.

### Reports
- Before each report, the agent calls `POST /agent/v1/nonce` and gets a single-use nonce valid for 30 s (stored hashed).
- Report body: `{seq, boot_id, nonce, inventory_complete, queues:[{local_queue_key, display_name, driver, ieee1284_id?, status, reasons, supplies?, age_ms | age_unknown+observed_at}]}`.
  - agent_id comes from authentication, never from the body.
  - The body cannot name printer IDs.
  - ≤256 KB; at most 1 report per 30 s.
- age_ms is measured with the agent's monotonic clock at send time. Backlog that survives an agent restart is marked `age_unknown`.
- Sequencing (uint64, starting at 1; seq is fsync-persisted before first send):
  - == last+1: ingest.
  - <= last: acknowledged as a duplicate, not ingested.
  - > last+1: 409 `{expected}`.
- Gap record:
  - Validation: 1 <= from <= to, from == last+1 (with an overflow guard), to - from < 100000 (computed after the ordering check), to < MaxUint64.
  - Applied atomically and recorded. A re-sent identical recorded gap is acknowledged as a duplicate; anything else gets 409.
  - seq == MaxUint64 is rejected (re-enroll).
- Health/alert updates happen only when all of these hold:
  - the nonce is valid and unconsumed (consumed in the ingest tx);
  - receipt − nonce issue ≤ 30 s;
  - age known and ≤ 2 × the report interval.
- Other reports are history only (marked delayed or "时间不确定"; age_unknown points use observed_at clamped to [receipt − 1 h, receipt]).
- Delayed/history-only reports never mutate current lifecycle state. Queue creation and approval state, disappearance (even with `inventory_complete`), Missing counters, current status, and supply presence change only from fresh, health-eligible observations.
- Backlog coalescing, so a live report is never stuck behind replay:
  - When the agent reconnects with backlog, it first sends the newest snapshot as a fresh report. To keep sequencing strict, the agent durably records the backlog range [b_from, b_to] as "skipped" and sends a gap {b_from, b_to}, then the fresh report (seq b_to+1).
  - The skipped backlog content is then uploaded via a separate idempotent endpoint `POST /agent/v1/history` keyed by (agent_id, original seq). It is outside the live sequence, history-only, rate-limited separately, ≤1 h old, and dropped by the agent once acknowledged or expired.
  - Envelope vs content: each report = immutable content {seq, boot_id, queues with each observation's monotonic capture time and wall observed_at, inventory_complete} + per-attempt envelope {nonce, age_ms per queue}. A retry fetches a NEW nonce and recomputes age_ms from the original monotonic capture time (same boot_id only).
  - The server dedupes by (agent_id, seq) plus the SHA-256 of the canonical content, excluding envelope fields. Same seq + same hash → duplicate ack. Same seq + different hash (seq already committed with other content) → 409 `{conflict, expected}`. This is terminal for that content: the agent logs it, moves the content to the history upload (where it is deduped per original seq and may be dropped), and continues from `expected`. It never sends a gap for an already-committed seq.
  - A nonce problem never rejects a report. A missing, expired or consumed nonce only makes it history-only: it is still accepted and advances last_seq. So an expired nonce cannot strand a sequence number.
  - Agent auth failure (401: key revoked/invalid) stops reporting entirely; the agent logs "需要重新注册" and does not advance or rewrite its sequence. Re-enrollment starts a new agent_id and sequence space.
  - Staleness before send: if an unacknowledged report's observations are older than 2 × the interval when (re)sending, the agent may send a gap covering it (moving its content to the history upload) followed by a newly collected snapshot.
  - Restart: on start with a new boot_id, every unacknowledged live seq becomes one gap (moved to history upload as age_unknown), then a fresh snapshot follows.
  - Retry: history uploads are idempotent per original seq. An unacknowledged gap or report is retried unchanged until the server answers.
  - Reconciliation against `expected` (any 409 `{expected}`, or a status call `GET /agent/v1/state` that returns `{last_seq}`, which the agent makes on every start before sending). In one durable agent-side step:
    - Every pending item (report or gap) entirely below `expected` is treated as committed and acknowledged locally. The agent cannot tell whether a report's content was committed or a gap covered it, so it also queues that report's content for the idempotent history upload.
    - A pending gap [a, b] with a < expected ≤ b is replaced by its uncommitted suffix [expected, b].
    - A pending gap or report starting above `expected` causes the agent to cover [expected, its start − 1] with filler gaps first. This only happens if the agent lost state.
    - Every gap the agent sends (filler, backlog coalescing, restart) is split into chunks of at most 100,000 sequence numbers ([s, min(s+99999, b)]). The chunk list is stored durably before sending, and chunks are sent one at a time, each starting at the server's acknowledged `expected`, so each chunk starts at last+1 and satisfies the span limit.
    - Sending then resumes from `expected`.
  - The server-side validation rules are unchanged (a gap must start at last+1). Reconciliation always produces items that satisfy them.
  - The live report path therefore always advances: per reconnect, ⌈gap span / 100,000⌉ gap chunks (normally one, since a 1 h backlog at ≤1 report/30 s is ~120 seqs) followed by one fresh report. Gap requests count toward a separate, higher rate limit than reports, so chunking after state loss is not throttled to 1/30 s.
- History time = receipt − age_ms, and history is sorted on read.
- (agent_id, local_queue_key) maps to a server-owned PrinterRecord, auto-created as pending until the admin approves it. A queue counts as gone only when `inventory_complete`.
- Freshness: agent heartbeat, per-queue last fresh observation, and device status are tracked separately. The maintenance scheduler marks queues stale/offline after 3 × the interval with no fresh observation and feeds that into the existing failure-count/alert path. A heartbeat alone never marks a printer online.
- Identity: agent_id + local_queue_key. The IEEE 1284 serial is evidence for identity review.
- Freshness is an honest-agent guarantee. A compromised, unrevoked agent can lie about its own queues only; revocation is per agent.

### Collection
- Windows: winspool via syscall wrappers (EnumPrintersW/GetPrinterW level 2). Driver calls run in a killable helper subprocess with a timeout. Bidi (IBidiSpl via go-ole, Get only) is a later experimental option.
- Linux: local CUPS IPP (exact queue paths) first, then sysfs `ieee1284_id` metadata if present. No ioctl and no root in v1. Never open the print data stream.
- Agent-local CUPS transport (separate from the server-side destination policy in §0.3, which stays unchanged and keeps denying loopback):
  - Only the unix socket `/run/cups/cups.sock` (or a configured socket path) or the configured loopback origin `http://127.0.0.1:631` / `[::1]:631`.
  - Exact queue paths only. No redirects at all. Proxy disabled. Same byte, depth and time caps.
  - No credentials in v1: local CUPS status reads are anonymous.
  - This transport exists only inside the agent binary's collection code; the server never uses it.
- The UI states honestly that USB queues may show status only, with no toner levels.
