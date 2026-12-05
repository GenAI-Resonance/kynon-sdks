# Kynon Python SDK

Python 3.10+, sync and async, typed (pydantic v2). Generated from the platform's public API contract
(`contract/public-api.json`), with a small hand-written core for auth, retries, typed errors, pagination and the chat stream.

```python
from kynon import Kynon

client = Kynon("kyn_...", base_url="https://your-kynon-deployment")   # or KYNON_API_KEY and KYNON_BASE_URL
for session in client.sessions.list_iter(limit=50):                   # pages lazily
    print(session.session_id, session.title)

for event in client.chat.stream({"query": "Summarise today's alerts"}):
    if event.type == "message":
        print(event.content, end="")
    elif event.type == "done":
        break
```

* **An API key first.** `Kynon(api_key=...)` acts as the member who made it, within its scopes. A route that is a *person's*
  (approving a held call, minting keys, accepting the Terms) refuses a key: the SDK raises `KeyNotAllowed`. Sign in for
  those: `Kynon(base_url=...).sign_in(email, password)` (`TotpRequired` means call again with `totp_code`). The client
  refreshes the token pair **single-flight**: the server treats a refresh token presented twice as stolen.
* **An account that signs in through an identity provider** has no password here: make its key in the console.
* **Retries** (default 2): GET, PUT and DELETE, and the POSTs the contract marks safe to retry (`x-sdk.idempotent`), on
  429 and 503 (waiting the server's `Retry-After`) and on connection errors. Any other POST is never re-sent;
  `agents.runs.create` carries an `Idempotency-Key` and is retried under it.
* **Errors** are typed (`kynon.errors`): `NotFound`, `Conflict`, `RateLimited` (`retry_after`), `TermsNotAccepted`,
  `TotpRequired`, `StreamInterrupted` (a chat turn cannot be resumed and is never re-sent: its `turn_id` says which to read
  back), `ConnectionFailed`...
* **The chat stream** yields typed events (`TurnEvent`, `MessageEvent`, `ToolStartEvent`, `PlanEvent`, `DoneEvent`...); a type
  this SDK does not know arrives as `UnknownEvent`.
* **Async:** `AsyncKynon`, the same operations awaited; `async for` over the pages and the stream.
* Every public operation is `client.<resource>.<method>`, named by the contract (`sessions.list`, `agents.runs.create`).

## Versions

The SDK has its own semantic version (`0.2.0`, from `0.2.0`) and declares the API versions it supports: `kynon.SUPPORTED_API`
(`>=0.139,<1.0`; the API only adds in minor versions, so a newer minor is fine). `client.check_api_version()` returns the
server's API version and warns when it is outside that range.

| SDK | Supported API | First backend serving the minimum |
|---|---|---|
| 0.2.0 | >=0.139, <1.0 | kynon-backend 8.2.5 |

## Development

`python scripts/generate.py` regenerates `src/kynon/_generated` from `contract/public-api.json`; `--check` is the drift
check (a test runs it). The contract is the backend's `docs/contracts/public-api.json` at a commit: copy it here,
regenerate, commit. Licensed under Apache-2.0.
