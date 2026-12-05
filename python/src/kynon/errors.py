"""Typed errors: one type per kind of refusal, the server's own words kept as the message (sdk-design §6).

Every `/api/` error answer carries a top-level `error` code beside `detail` (`code` here); the type is chosen by the code
where the code names a kind, else by the status.
"""

from __future__ import annotations

from typing import Any


class KynonError(Exception):
    """Base of everything this library raises."""


class ConnectionFailed(KynonError):
    """No answer came: the connection failed or timed out (after the retries a retryable call gets)."""


class ResponseShapeError(KynonError):
    """The server answered something the SDK's models do not hold - an SDK older than the server, most often."""


class StreamInterrupted(KynonError):
    """A chat stream ended without its `done`. A turn cannot be resumed and the POST is never re-sent: read the turn's
    outcome from its session. `turn_id` is the stream's first frame, when it arrived."""

    def __init__(self, message: str, turn_id: str | None = None) -> None:
        super().__init__(message)
        self.turn_id = turn_id


class ApiError(KynonError):
    """An answer with an error status."""

    def __init__(self, status: int, code: str | None, message: str, body: Any = None, retry_after: float | None = None):
        super().__init__(f"{status} {code or ''}: {message}".replace(" : ", ": "))
        self.status = status
        self.code = code
        self.message = message
        self.body = body
        self.retry_after = retry_after


class BadRequest(ApiError):  # 400, 413, 415, 422
    pass


class AuthenticationError(ApiError):  # 401
    pass


class TotpRequired(AuthenticationError):
    """Two-step is on for the account: post the same sign-in again with `totp_code` (`methods`: which factors)."""

    @property
    def methods(self) -> list[str]:
        detail = (self.body or {}).get("detail") if isinstance(self.body, dict) else None
        found = detail.get("methods") if isinstance(detail, dict) else None
        return list(found) if isinstance(found, list) else ["totp"]


class TotpUsed(AuthenticationError):
    """That code was already used: wait for the next one."""


class PermissionDenied(ApiError):  # 403
    pass


class KeyNotAllowed(PermissionDenied):
    """The route is a person's (reach `token`) and the call carried an API key: a key cannot approve a held call, mint
    keys or accept the Terms. Sign in with `sign_in` for these."""


class TermsNotAccepted(PermissionDenied):
    """The member has not accepted the Terms (or the tenant's own). A key cannot accept them: accept in the console, or
    with `client.terms.accept(...)` signed in as a person. The SDK never accepts on the caller's behalf."""


class NotFound(ApiError):  # 404
    pass


class Conflict(ApiError):  # 409
    pass


class RateLimited(ApiError):  # 429; `retry_after` seconds
    pass


class ServerError(ApiError):  # 5xx
    pass


_BY_CODE: dict[str, type[ApiError]] = {
    "totp_required": TotpRequired,
    "totp_used": TotpUsed,
    "terms_not_accepted": TermsNotAccepted,
    "tenant_terms_not_accepted": TermsNotAccepted,
    "accept_current_first": TermsNotAccepted,
    "rate_limited": RateLimited,
    "quota_exceeded": RateLimited,
}
_BY_STATUS: dict[int, type[ApiError]] = {
    400: BadRequest, 413: BadRequest, 415: BadRequest, 422: BadRequest,
    401: AuthenticationError, 403: PermissionDenied, 404: NotFound, 409: Conflict, 429: RateLimited,
}  # fmt: skip


def from_answer(status: int, body: Any, retry_after: float | None, *, key_on_a_person_route: bool = False) -> ApiError:
    """The error an answer with `status` and a parsed `body` (or None) is."""
    code = body.get("error") if isinstance(body, dict) and isinstance(body.get("error"), str) else None
    detail = body.get("detail") if isinstance(body, dict) else None
    if isinstance(detail, str):
        message = detail
    elif isinstance(detail, dict):
        message = str(detail.get("message") or detail.get("detail") or detail.get("error") or detail)
    elif isinstance(body, dict) and isinstance(body.get("message"), str):
        message = body["message"]
    else:
        message = str(detail if detail is not None else body or "")
    cls = _BY_CODE.get(code or "") or _BY_STATUS.get(status) or (ServerError if status >= 500 else ApiError)
    if cls is PermissionDenied and key_on_a_person_route:
        cls = KeyNotAllowed
    return cls(status, code, message, body, retry_after)
