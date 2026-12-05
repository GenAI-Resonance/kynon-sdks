"""`Kynon` and `AsyncKynon`: the clients. Operations are the generated resources (`client.sessions.list()`); this adds how
a client is made, signed in and closed."""

from __future__ import annotations

import warnings
from typing import Any

import httpx

from kynon import errors
from kynon._core import AsyncCore, SyncCore, _env, _Tokens
from kynon._generated.resources import AsyncResources, Resources

#: The API versions this SDK supports (sdk-design §4): the one it was generated from is the minimum, because the API
#: only adds in minor versions, and a new major version (1.0) is outside the range.
MIN_API_VERSION = "0.139"
MAX_API_VERSION_EXCLUSIVE = "1.0"
API_VERSION = MIN_API_VERSION
SUPPORTED_API = f">={MIN_API_VERSION},<{MAX_API_VERSION_EXCLUSIVE}"


def _config(api_key: str | None, base_url: str | None, access_token: str | None, refresh_token: str | None):
    key = api_key or _env("KYNON_API_KEY", "DAA_API_KEY")
    url = base_url or _env("KYNON_BASE_URL")
    if not url:
        raise ValueError("base_url is required (or KYNON_BASE_URL): the address of your Kynon deployment")
    if key and (access_token or refresh_token):
        raise ValueError("give an API key or sign-in tokens, not both")
    return url, _Tokens(key, access_token, refresh_token)


def _mm(v: str) -> tuple[int, int] | None:
    try:
        major, minor = (int(x) for x in v.split(".")[:2])
        return major, minor
    except ValueError:
        return None


def _supported(server: str) -> bool:
    got, lo, hi = _mm(server), _mm(MIN_API_VERSION), _mm(MAX_API_VERSION_EXCLUSIVE)
    return got is None or (lo <= got < hi)  # type: ignore[operator]


class Kynon(Resources):
    """The synchronous client. `Kynon(api_key=..., base_url=...)`, or sign in: `Kynon(base_url=...).sign_in(email, pw)`."""

    def __init__(
        self,
        api_key: str | None = None,
        *,
        base_url: str | None = None,
        access_token: str | None = None,
        refresh_token: str | None = None,
        timeout: float = 60.0,
        max_retries: int = 2,
        http_client: httpx.Client | None = None,
    ) -> None:
        url, tokens = _config(api_key, base_url, access_token, refresh_token)
        self._core = SyncCore(url, tokens, timeout=timeout, max_retries=max_retries, http_client=http_client)
        super().__init__(self._core)

    def sign_in(self, email: str, password: str, *, totp_code: str | None = None) -> Kynon:
        """Sign in with a password. Raises `TotpRequired` when two-step is on: call again with `totp_code`. Tokens are kept
        and refreshed by the client (single-flight)."""
        body: dict[str, Any] = {"email": email, "password": password}
        if totp_code:
            body["totp_code"] = totp_code
        answer = self.auth.login(body)
        self._core.tokens.api_key = None
        self._core.tokens.store(answer.model_dump() if hasattr(answer, "model_dump") else dict(answer))
        return self

    def check_api_version(self) -> str:
        """The server's API version; warns when it is outside the range this SDK supports (`SUPPORTED_API`)."""
        got = str((self.server.info() or {}).get("api_version", ""))
        if got and not _supported(got):
            warnings.warn(f"the server speaks API {got}; this SDK supports API {SUPPORTED_API}", stacklevel=2)
        return got

    def close(self) -> None:
        self._core.close()

    def __enter__(self) -> Kynon:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


class AsyncKynon(AsyncResources):
    """The asynchronous client: the same operations, awaited."""

    def __init__(
        self,
        api_key: str | None = None,
        *,
        base_url: str | None = None,
        access_token: str | None = None,
        refresh_token: str | None = None,
        timeout: float = 60.0,
        max_retries: int = 2,
        http_client: httpx.AsyncClient | None = None,
    ) -> None:
        url, tokens = _config(api_key, base_url, access_token, refresh_token)
        self._core = AsyncCore(url, tokens, timeout=timeout, max_retries=max_retries, http_client=http_client)
        super().__init__(self._core)

    async def sign_in(self, email: str, password: str, *, totp_code: str | None = None) -> AsyncKynon:
        body: dict[str, Any] = {"email": email, "password": password}
        if totp_code:
            body["totp_code"] = totp_code
        answer = await self.auth.login(body)
        self._core.tokens.api_key = None
        self._core.tokens.store(answer.model_dump() if hasattr(answer, "model_dump") else dict(answer))
        return self

    async def close(self) -> None:
        await self._core.close()

    async def __aenter__(self) -> AsyncKynon:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.close()


__all__ = ["API_VERSION", "AsyncKynon", "Kynon", "errors"]
