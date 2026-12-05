"""The hand-written core: auth, retries, typed errors, pagination and the streams (sdk-design §5). One sync class and its
async twin share every pure part (`_prepare`, `_parse`, `_delay`, `_page`, `_Tokens`); only the waiting differs.

THE RULES THIS FILE HOLDS, each pinned by tests:
* A refresh token presented twice reads to the server as theft and revokes every renewal of the account, so a refresh is
  SINGLE-FLIGHT: one in flight per client, every other caller waits for it and uses its result.
* A POST is retried only where the contract says it is safe (`Operation.retryable`); a chat turn is never re-sent.
* A key never appears in an error or a log: only its `kyn_<id>_` prefix would, and nothing here prints either.
"""

from __future__ import annotations

import asyncio
import base64
import json
import os
import random
import threading
import time
import urllib.parse
import uuid
import warnings
from collections.abc import AsyncIterator, Iterator
from typing import Any

import httpx
from pydantic import TypeAdapter, ValidationError

from kynon import errors
from kynon._ops import Operation
from kynon.events import FrameParser, chat_event, frames, sse_event

USER_AGENT = "kynon-python/0.139.0"
_MAX_WAIT_S = 60.0
_REFRESH_AHEAD_S = 30.0
_ADAPTERS: dict[str, TypeAdapter[Any]] = {}


def token_expiry(token: str | None) -> float | None:
    """A sign-in token's own `exp` (never a constant: the server's lifetime is configured), or None when unreadable."""
    try:
        payload = token.split(".")[1]  # type: ignore[union-attr]
        return float(json.loads(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))["exp"])
    except (AttributeError, IndexError, KeyError, TypeError, ValueError):
        return None


class _Tokens:
    """What the client signs calls with: an API key, or a sign-in token pair."""

    def __init__(self, api_key: str | None, access: str | None, refresh: str | None) -> None:
        self.api_key = api_key
        self.access = access
        self.refresh = refresh

    @property
    def bearer(self) -> str | None:
        return self.api_key or self.access

    @property
    def is_key(self) -> bool:
        return self.api_key is not None

    def due(self, now: float) -> bool:
        exp = token_expiry(self.access)
        return self.api_key is None and self.refresh is not None and exp is not None and exp - now < _REFRESH_AHEAD_S

    def store(self, answer: dict[str, Any]) -> None:
        self.access = answer.get("access_token") or self.access
        self.refresh = answer.get("refresh_token") or self.refresh


def _prepare(base_url: str, op: Operation, tokens: _Tokens, idem: str | None, kw: dict[str, Any]) -> dict[str, Any]:
    """The httpx request for `op` with the generated method's arguments `kw`."""
    path = op.path
    for wire, value in (kw.get("path") or {}).items():
        if value is None:
            raise ValueError(f"{op.name}: {wire} is required")
        path = path.replace("{" + wire + "}", urllib.parse.quote(str(value), safe=""))
    headers = {
        "User-Agent": USER_AGENT,
        "Accept": "text/event-stream" if op.kind in ("chat", "sse") else "application/json",
    }
    if tokens.bearer and op.reach != "open":
        headers["Authorization"] = f"Bearer {tokens.bearer}"
    for wire, value in (kw.get("headers") or {}).items():
        if value is not None:
            headers[wire] = str(value)
    if op.idempotency_key and op.idempotency_key not in headers:
        headers[op.idempotency_key] = idem or uuid.uuid4().hex
    req: dict[str, Any] = {
        "method": op.method,
        "url": base_url + path,
        "headers": headers,
        "params": {op.query_names.get(k, k): v for k, v in (kw.get("query") or {}).items() if v is not None},
    }
    if op.multipart:
        req["files"], req["data"] = kw.get("files"), kw.get("data")
    elif kw.get("body") is not None:
        body = kw["body"]
        req["json"] = (
            body.model_dump(mode="json", exclude_unset=True, by_alias=True) if hasattr(body, "model_dump") else body
        )
    return req


def _adapter(op: Operation) -> TypeAdapter[Any]:
    if op.name not in _ADAPTERS:
        _ADAPTERS[op.name] = TypeAdapter(op.model if op.model is not None else Any)
    return _ADAPTERS[op.name]


def _parse(op: Operation, resp: httpx.Response) -> Any:
    if op.kind == "none" or resp.status_code == 204:
        return None
    if op.kind == "binary":
        return resp.content
    try:
        return _adapter(op).validate_python(resp.json())
    except (ValidationError, ValueError) as e:
        raise errors.ResponseShapeError(
            f"{op.name}: the answer does not fit the SDK's model ({type(e).__name__}): {e}"
        ) from e


def _error(op: Operation, resp: httpx.Response, tokens: _Tokens) -> errors.ApiError:
    try:
        body = resp.json()
    except ValueError:
        body = None
    after = resp.headers.get("Retry-After")
    try:
        wait = float(after) if after is not None else None
    except ValueError:
        wait = None
    return errors.from_answer(resp.status_code, body, wait, key_on_a_person_route=tokens.is_key and op.reach == "token")


def _delay(attempt: int, resp: httpx.Response | None) -> float:
    """How long before attempt `attempt` + 1: the server's `Retry-After` where it gave one, else backoff with jitter."""
    after = resp.headers.get("Retry-After") if resp is not None else None
    try:
        if after is not None:
            return max(0.0, min(float(after), _MAX_WAIT_S))
    except ValueError:
        pass
    return min(0.5 * (2**attempt), 8.0) * (0.5 + random.random() / 2)


def _item(page: Any, field: str | None) -> Any:
    if field is None:
        return None
    if isinstance(page, dict):
        return page.get(field)
    return getattr(page, field, None)


def _next_args(op: Operation, kw: dict[str, Any], page: Any, got: int) -> dict[str, Any] | None:
    """The arguments of the page after `page`, or None when it was the last (the contract's `x-sdk.pagination`)."""
    spec = op.pagination or {}
    query = dict(kw.get("query") or {})
    if spec["style"] == "cursor":
        nxt = _item(page, spec.get("next"))
        if not nxt:
            return None
        query["cursor"] = nxt
        return {**kw, "query": query}
    start = int(query.get("offset") or 0)
    if spec.get("next"):
        nxt = _item(page, spec["next"])
        if nxt is None:
            return None
        query["offset"] = nxt
    else:
        if got == 0:
            return None
        total = _item(page, spec.get("total"))
        if total is not None and start + got >= total:
            return None
        query["offset"] = start + got
    return {**kw, "query": query}


def _page_items(op: Operation, page: Any) -> list[Any]:
    field = (op.pagination or {})["items"]
    items = page if field == "$" else _item(page, field)
    return list(items or [])


def _warn_deprecated(op: Operation) -> None:
    if op.deprecated:
        warnings.warn(f"{op.name} is deprecated", DeprecationWarning, stacklevel=4)


class SyncCore:
    def __init__(
        self,
        base_url: str,
        tokens: _Tokens,
        *,
        timeout: float = 60.0,
        max_retries: int = 2,
        http_client: httpx.Client | None = None,
        sleep: Any = time.sleep,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.tokens = tokens
        self.max_retries = max_retries
        self._http = http_client or httpx.Client(timeout=httpx.Timeout(timeout, connect=10.0))
        self._owns = http_client is None
        self._sleep = sleep
        self._refresh_lock = threading.Lock()

    def close(self) -> None:
        if self._owns:
            self._http.close()

    # -- tokens -----------------------------------------------------------------------------------------------------
    def _refresh(self, failed: str | None) -> bool:
        """Refresh the pair if `failed` is still the current access token. SINGLE-FLIGHT: callers queue on the lock, and
        one that finds the token already changed (a refresh that finished while it waited) uses that and does not post."""
        with self._refresh_lock:
            if self.tokens.access != failed:
                return True
            if not self.tokens.refresh:
                return False
            try:
                resp = self._http.post(
                    f"{self.base_url}/api/v1/auth/refresh",
                    json={"refresh_token": self.tokens.refresh},
                    headers={"User-Agent": USER_AGENT},
                )
                answer = resp.json() if resp.status_code < 400 else None
            except (httpx.HTTPError, ValueError) as e:
                raise errors.ConnectionFailed(f"refresh: {type(e).__name__}") from e
            if not isinstance(answer, dict):
                return False
            self.tokens.store(answer)
            return True

    # -- calls ------------------------------------------------------------------------------------------------------
    def call(self, op: Operation, **kw: Any) -> Any:
        _warn_deprecated(op)
        idem = uuid.uuid4().hex if op.idempotency_key else None
        if self.tokens.due(time.time()):
            self._refresh(self.tokens.access)
        attempt, refreshed = 0, False
        while True:
            req = _prepare(self.base_url, op, self.tokens, idem, kw)
            sent_with = self.tokens.access
            try:
                resp = self._http.request(**req)
            except httpx.HTTPError as e:
                if op.retryable and attempt < self.max_retries:
                    self._sleep(_delay(attempt, None))
                    attempt += 1
                    continue
                raise errors.ConnectionFailed(f"{op.name}: {type(e).__name__}") from e
            if resp.status_code == 401 and not refreshed and not self.tokens.is_key and op.reach != "open":
                refreshed = True
                if self._refresh(sent_with):
                    continue
            if resp.status_code in (429, 503) and op.retryable and attempt < self.max_retries:
                self._sleep(_delay(attempt, resp))
                attempt += 1
                continue
            if resp.status_code >= 400:
                raise _error(op, resp, self.tokens)
            return _parse(op, resp)

    def paginate(self, op: Operation, **kw: Any) -> Iterator[Any]:
        while kw is not None:
            page = self.call(op, **kw)
            items = _page_items(op, page)
            yield from items
            kw = _next_args(op, kw, page, len(items))  # type: ignore[assignment]

    def stream(self, op: Operation, **kw: Any) -> Iterator[Any]:
        """The events of a stream. Never re-sent: a stream that drops raises `StreamInterrupted`."""
        _warn_deprecated(op)
        if self.tokens.due(time.time()):
            self._refresh(self.tokens.access)
        turn_id, done, refreshed = None, False, False
        while True:
            req = _prepare(self.base_url, op, self.tokens, None, kw)
            sent_with = self.tokens.access
            try:
                ctx = self._http.stream(**req)
                resp = ctx.__enter__()
            except httpx.HTTPError as e:
                raise errors.ConnectionFailed(f"{op.name}: {type(e).__name__}") from e
            if resp.status_code == 401 and not refreshed and not self.tokens.is_key and op.reach != "open":
                refreshed = True
                resp.read()
                ctx.__exit__(None, None, None)
                if self._refresh(sent_with):
                    continue
                raise _error(op, resp, self.tokens)
            break
        try:
            if resp.status_code >= 400:
                resp.read()
                raise _error(op, resp, self.tokens)
            try:
                for event, data, ident in frames(resp.iter_lines()):
                    if op.kind == "chat":
                        ev = chat_event(event, data)
                        if getattr(ev, "type", None) == "turn":
                            turn_id = getattr(ev, "turn_id", None)
                        done = done or getattr(ev, "type", None) == "done"
                        yield ev
                    else:
                        yield sse_event(event, data, ident)
            except httpx.HTTPError as e:
                raise errors.StreamInterrupted(f"{op.name}: the stream dropped ({type(e).__name__})", turn_id) from e
            if op.kind == "chat" and not done:
                raise errors.StreamInterrupted(f"{op.name}: the stream ended without its done", turn_id)
        finally:
            ctx.__exit__(None, None, None)


class AsyncCore:
    def __init__(
        self,
        base_url: str,
        tokens: _Tokens,
        *,
        timeout: float = 60.0,
        max_retries: int = 2,
        http_client: httpx.AsyncClient | None = None,
        sleep: Any = asyncio.sleep,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.tokens = tokens
        self.max_retries = max_retries
        self._http = http_client or httpx.AsyncClient(timeout=httpx.Timeout(timeout, connect=10.0))
        self._owns = http_client is None
        self._sleep = sleep
        self._refresh_lock: asyncio.Lock | None = None

    async def close(self) -> None:
        if self._owns:
            await self._http.aclose()

    async def _refresh(self, failed: str | None) -> bool:
        if self._refresh_lock is None:
            self._refresh_lock = asyncio.Lock()
        async with self._refresh_lock:
            if self.tokens.access != failed:
                return True
            if not self.tokens.refresh:
                return False
            try:
                resp = await self._http.post(
                    f"{self.base_url}/api/v1/auth/refresh",
                    json={"refresh_token": self.tokens.refresh},
                    headers={"User-Agent": USER_AGENT},
                )
                answer = resp.json() if resp.status_code < 400 else None
            except (httpx.HTTPError, ValueError) as e:
                raise errors.ConnectionFailed(f"refresh: {type(e).__name__}") from e
            if not isinstance(answer, dict):
                return False
            self.tokens.store(answer)
            return True

    async def call(self, op: Operation, **kw: Any) -> Any:
        _warn_deprecated(op)
        idem = uuid.uuid4().hex if op.idempotency_key else None
        if self.tokens.due(time.time()):
            await self._refresh(self.tokens.access)
        attempt, refreshed = 0, False
        while True:
            req = _prepare(self.base_url, op, self.tokens, idem, kw)
            sent_with = self.tokens.access
            try:
                resp = await self._http.request(**req)
            except httpx.HTTPError as e:
                if op.retryable and attempt < self.max_retries:
                    await self._sleep(_delay(attempt, None))
                    attempt += 1
                    continue
                raise errors.ConnectionFailed(f"{op.name}: {type(e).__name__}") from e
            if resp.status_code == 401 and not refreshed and not self.tokens.is_key and op.reach != "open":
                refreshed = True
                if await self._refresh(sent_with):
                    continue
            if resp.status_code in (429, 503) and op.retryable and attempt < self.max_retries:
                await self._sleep(_delay(attempt, resp))
                attempt += 1
                continue
            if resp.status_code >= 400:
                raise _error(op, resp, self.tokens)
            return _parse(op, resp)

    async def paginate(self, op: Operation, **kw: Any) -> AsyncIterator[Any]:
        while kw is not None:
            page = await self.call(op, **kw)
            items = _page_items(op, page)
            for item in items:
                yield item
            kw = _next_args(op, kw, page, len(items))  # type: ignore[assignment]

    async def stream(self, op: Operation, **kw: Any) -> AsyncIterator[Any]:
        _warn_deprecated(op)
        if self.tokens.due(time.time()):
            await self._refresh(self.tokens.access)
        turn_id, done, refreshed = None, False, False
        while True:
            req = _prepare(self.base_url, op, self.tokens, None, kw)
            sent_with = self.tokens.access
            try:
                ctx = self._http.stream(**req)
                resp = await ctx.__aenter__()
            except httpx.HTTPError as e:
                raise errors.ConnectionFailed(f"{op.name}: {type(e).__name__}") from e
            if resp.status_code == 401 and not refreshed and not self.tokens.is_key and op.reach != "open":
                refreshed = True
                await resp.aread()
                await ctx.__aexit__(None, None, None)
                if await self._refresh(sent_with):
                    continue
                raise _error(op, resp, self.tokens)
            break
        try:
            if resp.status_code >= 400:
                await resp.aread()
                raise _error(op, resp, self.tokens)
            try:
                async for event, data, ident in _frames_async(resp):
                    if op.kind == "chat":
                        ev = chat_event(event, data)
                        if getattr(ev, "type", None) == "turn":
                            turn_id = getattr(ev, "turn_id", None)
                        done = done or getattr(ev, "type", None) == "done"
                        yield ev
                    else:
                        yield sse_event(event, data, ident)
            except httpx.HTTPError as e:
                raise errors.StreamInterrupted(f"{op.name}: the stream dropped ({type(e).__name__})", turn_id) from e
            if op.kind == "chat" and not done:
                raise errors.StreamInterrupted(f"{op.name}: the stream ended without its done", turn_id)
        finally:
            await ctx.__aexit__(None, None, None)


async def _frames_async(resp: httpx.Response) -> AsyncIterator[tuple[str | None, str, str | None]]:
    parser = FrameParser()
    async for line in resp.aiter_lines():
        if (frame := parser.feed(line)) is not None:
            yield frame
    if (frame := parser.end()) is not None:
        yield frame


def _env(*names: str) -> str | None:
    for n in names:
        if os.environ.get(n):
            return os.environ[n]
    return None
