import base64
import json
import time

import httpx
import pytest

from kynon import AsyncKynon, Kynon

BASE = "https://kynon.test"


def jwt(exp_in: float) -> str:
    enc = lambda d: base64.urlsafe_b64encode(json.dumps(d).encode()).rstrip(b"=").decode()  # noqa: E731
    return f"{enc({'alg': 'none'})}.{enc({'exp': time.time() + exp_in})}.sig"


class Server:
    """A scripted server: `routes` maps (METHOD, path) to a list of responses (httpx.Response or a callable(request))."""

    def __init__(self):
        self.routes: dict = {}
        self.seen: list[httpx.Request] = []

    def on(self, method, path, *responses):
        self.routes[(method, path)] = list(responses)
        return self

    def handler(self, request: httpx.Request):
        self.seen.append(request)
        queue = self.routes.get((request.method, request.url.path))
        assert queue, f"unscripted {request.method} {request.url.path}"
        item = queue.pop(0) if len(queue) > 1 else queue[0]
        return item(request) if callable(item) else item

    def count(self, method, path):
        return sum(1 for r in self.seen if r.method == method and r.url.path == path)


@pytest.fixture
def server():
    return Server()


def js(status=200, body=None, **headers):
    return httpx.Response(status, json=body, headers=headers)


@pytest.fixture
def client(server):
    c = Kynon("kyn_abc_secret", base_url=BASE, http_client=httpx.Client(transport=httpx.MockTransport(server.handler)))
    c._core._sleep = lambda s: server.__dict__.setdefault("slept", []).append(s)
    return c


@pytest.fixture
def make_async(server):
    def make(**kw):
        c = AsyncKynon(
            base_url=BASE, http_client=httpx.AsyncClient(transport=httpx.MockTransport(server.handler)), **kw
        )

        async def nap(s):
            server.__dict__.setdefault("slept", []).append(s)

        c._core._sleep = nap
        return c

    return make


@pytest.fixture
def loose(monkeypatch):
    """Answers read as plain JSON: for a test about retries or paging, not about what an answer's model holds."""
    import kynon._core as core
    from pydantic import TypeAdapter
    from typing import Any

    monkeypatch.setattr(core, "_adapter", lambda op: TypeAdapter(Any))
