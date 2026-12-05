"""What the generated layer knows of one operation - a row of `_generated/operations.py` - and what the core asks of it."""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any


@dataclass(frozen=True)
class Operation:
    name: str
    method: str
    path: str
    #: "key" (an API key or a sign-in token), "token" (a sign-in token only) or "open" (no sign-in)
    reach: str
    #: json | binary | none | chat (the typed chat stream) | sse (any other event stream)
    kind: str
    #: the answer's annotation for `kind == "json"` (a model, a list of them, a dict, Any)
    model: Any
    pagination: dict[str, str] | None
    idempotent: bool
    idempotency_key: str | None
    deprecated: bool
    multipart: bool
    #: python argument name -> wire name, where they differ (`from_` -> `from`)
    query_names: dict[str, str] = field(default_factory=dict)

    @property
    def retryable(self) -> bool:
        """Safe to send twice: a GET, PUT or DELETE by its method, a POST only where the contract says so, or where the
        server dedupes it by an `Idempotency-Key` we send (a retried POST can start a second chat turn or run)."""
        return self.method in ("GET", "PUT", "DELETE", "HEAD") or self.idempotent or self.idempotency_key is not None
