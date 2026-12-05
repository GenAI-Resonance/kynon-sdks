"""The hand-written core, by outcomes: what is sent, what is raised, what is retried, how a refresh and a page behave."""

import threading
import warnings

import httpx
import pytest

import kynon
from kynon import errors
from tests.conftest import BASE, Server, jwt, js

PAGE = lambda n, start=0: [{"session_id": f"s{i}", "title": f"t{i}"} for i in range(start, start + n)]  # noqa: E731


def test_a_key_is_sent_as_a_bearer_and_path_and_query_are_encoded(client, server, loose):
    server.on("GET", "/api/v1/automation/sessions/a/b", js(200, {"session_id": "a/b", "title": "t"}))
    client.sessions.get("a/b")
    req = server.seen[0]
    assert req.headers["authorization"] == "Bearer kyn_abc_secret"
    assert req.url.raw_path.decode() == "/api/v1/automation/sessions/a%2Fb"
    assert req.headers["user-agent"].startswith("kynon-python/")


def test_an_open_operation_sends_no_credentials(client, server):
    server.on("GET", "/", js(200, {"api_version": "0.139.0"}))
    assert client.server.info()["api_version"] == "0.139.0"
    assert "authorization" not in server.seen[0].headers


def test_an_unset_query_value_is_dropped_and_a_python_name_maps_to_its_wire_name(client, server):
    server.on("GET", "/api/v1/alerts/history", js(200, {"alerts": [], "total": 0}))
    client.alerts.history.list(limit=5, from_="2026-01-01")
    q = dict(server.seen[0].url.params)
    assert q == {"limit": "5", "from": "2026-01-01"}


def test_typed_answers_keep_a_key_the_sdk_does_not_know(client, server):
    server.on(
        "GET",
        "/api/v1/automation/sessions",
        js(200, {"limit": 1, "offset": 0, "total": 1, "sessions": PAGE(1), "new_field": 7}),
    )
    page = client.sessions.list()
    assert page.sessions[0].session_id == "s0" and page.new_field == 7


# -- errors ---------------------------------------------------------------------------------------------------------
def test_each_refusal_is_its_own_type_with_the_servers_words(client, server):
    server.on(
        "POST",
        "/api/v1/auth/login",
        js(401, {"error": "totp_required", "detail": {"error": "totp_required", "methods": ["totp", "passkey"]}}),
    )
    with pytest.raises(errors.TotpRequired) as e:
        client.auth.login({"email": "a@b.co", "password": "x"})
    assert e.value.methods == ["totp", "passkey"] and e.value.status == 401 and e.value.code == "totp_required"

    server.on("GET", "/api/v1/automation/sessions/zz", js(404, {"error": "not_found", "detail": "No such chat"}))
    with pytest.raises(errors.NotFound) as e:
        client.sessions.get("zz")
    assert e.value.message == "No such chat"

    server.on("GET", "/api/v1/billing/spend", js(403, {"error": "terms_not_accepted", "detail": "Accept the Terms"}))
    with pytest.raises(errors.TermsNotAccepted):
        client.billing.spend.get()


def test_a_key_refused_on_a_persons_route_is_key_not_allowed(client, server):
    server.on("GET", "/api/v1/billing/spend", js(403, {"error": "forbidden", "detail": "A key cannot do this"}))
    with pytest.raises(errors.KeyNotAllowed):  # `billing.spend` is reach "token"
        client.billing.spend.get()
    server.on("GET", "/api/v1/automation/sessions", js(403, {"error": "forbidden", "detail": "no"}))
    with pytest.raises(errors.PermissionDenied) as e:  # reach "key": a plain refusal
        client.sessions.list()
    assert not isinstance(e.value, errors.KeyNotAllowed)


def test_a_key_never_appears_in_an_error(client, server):
    server.on("GET", "/api/v1/automation/sessions", js(500, {"error": "server_error", "detail": "boom"}))
    with pytest.raises(errors.ServerError) as e:
        client.sessions.list()
    assert "secret" not in str(e.value) and "secret" not in repr(e.value)


def test_a_connection_that_never_answers_is_connection_failed_after_the_retries(client, server):
    def boom(req):
        raise httpx.ConnectError("down")

    server.on("GET", "/api/v1/automation/sessions", boom)
    with pytest.raises(errors.ConnectionFailed):
        client.sessions.list()
    assert server.count("GET", "/api/v1/automation/sessions") == 3  # 1 + max_retries 2


# -- retries --------------------------------------------------------------------------------------------------------
def test_a_get_is_retried_on_503_and_429_waiting_what_the_server_says(client, server):
    ok = {"limit": 1, "offset": 0, "total": 0, "sessions": []}
    server.on(
        "GET",
        "/api/v1/automation/sessions",
        js(429, {"error": "rate_limited"}, **{"Retry-After": "3"}),
        js(503, {"error": "unavailable"}),
        js(200, ok),
    )
    client.sessions.list()
    assert server.count("GET", "/api/v1/automation/sessions") == 3
    assert server.slept[0] == 3.0 and 0 < server.slept[1] <= 1.0


def test_a_post_that_creates_is_never_retried(client, server):
    server.on("POST", "/api/v1/automation/sessions", js(503, {"error": "unavailable"}), js(201, {"session_id": "s"}))
    with pytest.raises(errors.ApiError):
        client.sessions.create({"title": "x"})
    assert server.count("POST", "/api/v1/automation/sessions") == 1


def test_a_post_the_contract_marks_idempotent_is_retried(client, server, loose):
    server.on("POST", "/api/v1/llm/validate", js(503, {"error": "unavailable"}), js(200, {"ok": True}))
    client.llm.validate({"provider": "p"})
    assert server.count("POST", "/api/v1/llm/validate") == 2


def test_a_run_is_retried_under_one_idempotency_key(client, server, loose):
    server.on("POST", "/api/v1/agents/a/runs", js(503, {"error": "unavailable"}), js(201, {"run_id": "r"}))
    client.agents.runs.create("a", {"input": "x"})
    keys = {r.headers["idempotency-key"] for r in server.seen}
    assert len(server.seen) == 2 and len(keys) == 1
    client.agents.runs.create("a", {"input": "x"}, idempotency_key="mine")
    assert server.seen[-1].headers["idempotency-key"] == "mine"


# -- refresh --------------------------------------------------------------------------------------------------------
def _theft_aware_server(valid_access: dict):
    """A server for which a refresh token presented twice is theft: every later refresh is refused, as the real one's."""
    s = Server()
    state = {"spent": set(), "n": 0}

    def refresh(req):
        import json

        tok = json.loads(req.content)["refresh_token"]
        if tok in state["spent"]:
            state["theft"] = True
            return js(401, {"error": "invalid_token", "detail": "reuse"})
        state["spent"].add(tok)
        state["n"] += 1
        valid_access["now"] = jwt(1800)
        return js(200, {"access_token": valid_access["now"], "refresh_token": f"r{state['n']}", "role": "User"})

    def sessions(req):
        got = req.headers["authorization"].removeprefix("Bearer ")
        if got != valid_access["now"]:
            return js(401, {"error": "unauthenticated", "detail": "expired"})
        return js(200, {"limit": 1, "offset": 0, "total": 0, "sessions": []})

    s.on("POST", "/api/v1/auth/refresh", refresh).on("GET", "/api/v1/automation/sessions", sessions)
    return s, state


def test_concurrent_callers_with_an_expired_token_refresh_exactly_once():
    valid = {"now": "unset"}
    server, state = _theft_aware_server(valid)
    stale = jwt(1800)  # a token the server no longer honours
    c = kynon.Kynon(
        base_url=BASE,
        access_token=stale,
        refresh_token="r0",
        http_client=httpx.Client(transport=httpx.MockTransport(server.handler)),
    )
    results, gate = [], threading.Barrier(8)

    def worker():
        gate.wait()
        try:
            results.append(c.sessions.list())
        except Exception as e:  # noqa: BLE001
            results.append(e)

    threads = [threading.Thread(target=worker) for _ in range(8)]
    [t.start() for t in threads]
    [t.join() for t in threads]
    assert all(not isinstance(r, Exception) for r in results), results
    assert state["n"] == 1 and not state.get("theft"), "one refresh in flight; a second would sign the account out"
    assert server.count("POST", "/api/v1/auth/refresh") == 1


def test_a_token_near_its_own_expiry_is_refreshed_before_the_call():
    valid = {"now": "unset"}
    server, state = _theft_aware_server(valid)
    c = kynon.Kynon(
        base_url=BASE,
        access_token=jwt(5),
        refresh_token="r0",
        http_client=httpx.Client(transport=httpx.MockTransport(server.handler)),
    )
    c.sessions.list()
    assert state["n"] == 1 and server.count("GET", "/api/v1/automation/sessions") == 1  # no wasted 401


def test_a_refresh_the_server_refuses_ends_in_the_401_not_a_loop():
    server = (
        Server()
        .on("GET", "/api/v1/automation/sessions", js(401, {"error": "unauthenticated", "detail": "x"}))
        .on("POST", "/api/v1/auth/refresh", js(401, {"error": "invalid_token", "detail": "x"}))
    )
    c = kynon.Kynon(
        base_url=BASE,
        access_token=jwt(1800),
        refresh_token="r0",
        http_client=httpx.Client(transport=httpx.MockTransport(server.handler)),
    )
    with pytest.raises(errors.AuthenticationError):
        c.sessions.list()
    assert server.count("POST", "/api/v1/auth/refresh") == 1


def test_sign_in_keeps_the_tokens_and_uses_them(server):
    access = jwt(1800)
    server.on("POST", "/api/v1/auth/login", js(200, {"access_token": access, "refresh_token": "r", "role": "User"}))
    server.on("GET", "/api/v1/automation/sessions", js(200, {"limit": 1, "offset": 0, "total": 0, "sessions": []}))
    c = kynon.Kynon(base_url=BASE, http_client=httpx.Client(transport=httpx.MockTransport(server.handler)))
    c.sign_in("a@b.co", "pw")
    c.sessions.list()
    assert server.seen[-1].headers["authorization"] == f"Bearer {access}"


def test_the_client_needs_a_base_url_and_not_both_credentials(monkeypatch):
    monkeypatch.delenv("KYNON_BASE_URL", raising=False)
    with pytest.raises(ValueError):
        kynon.Kynon("k")
    with pytest.raises(ValueError):
        kynon.Kynon("k", base_url=BASE, access_token="t")


# -- pagination -----------------------------------------------------------------------------------------------------
def test_offset_with_total_pages_until_the_total(client, server):
    def pages(req):
        off = int(req.url.params.get("offset", 0))
        n = min(2, 5 - off)
        return js(200, {"limit": 2, "offset": off, "total": 5, "sessions": PAGE(n, off)})

    server.on("GET", "/api/v1/automation/sessions", pages)
    got = [s.session_id for s in client.sessions.list_iter(limit=2)]
    assert got == ["s0", "s1", "s2", "s3", "s4"] and server.count("GET", "/api/v1/automation/sessions") == 3


def test_a_bare_list_ends_at_an_empty_page(client, server, loose):
    def runs(req):
        off = int(req.url.params.get("offset", 0))
        return js(200, [{"run_id": f"r{i}"} for i in range(off, min(off + 3, 7))])

    server.on("GET", "/api/v1/workflow/runs", runs)
    assert len(list(client.workflow.runs.list_iter(limit=3))) == 7


def test_next_offset_decides_where_a_page_goes_next(client, server, loose):
    def search(req):
        off = int(req.url.params.get("offset", 0))
        return js(
            200,
            {
                "query": "q",
                "scanned": 1,
                "complete": off >= 20,
                "results": [{"session_id": f"x{off}"}],
                "next_offset": None if off >= 20 else off + 10,
            },
        )

    server.on("GET", "/api/v1/automation/sessions/search", search)
    got = list(client.sessions.search_iter(q="q"))
    assert [g["session_id"] for g in got] == ["x0", "x10", "x20"]


def test_a_cursor_is_handed_back_until_none(client, server, loose):
    def browse(req):
        cur = req.url.params.get("cursor")
        nxt = {None: "c1", "c1": "c2", "c2": None}[cur]
        return js(200, {"items": [{"name": f"f-{cur}"}], "next_cursor": nxt})

    server.on("GET", "/api/v1/sources/box/browse", browse)
    assert len(list(client.sources.browse.list_iter("box"))) == 3


def test_an_empty_page_stops_the_iterator_whatever_the_total_says(client, server):
    server.on("GET", "/api/v1/automation/sessions", js(200, {"limit": 2, "offset": 0, "total": 99, "sessions": []}))
    assert list(client.sessions.list_iter()) == []
    assert server.count("GET", "/api/v1/automation/sessions") == 1


# -- the chat stream ------------------------------------------------------------------------------------------------
def sse(*frames: tuple[str, str]) -> bytes:
    return b"".join(f"event: {e}\ndata: {d}\n\n".encode() for e, d in frames)


CHAT = [
    ("turn", '{"type":"turn","turn_id":"t1"}'),
    ("model", '{"type":"model","model":"m"}'),
    ("active_skills", '{"type":"active_skills","active_skills":[]}'),
    ("message", '"Hel"'),
    ("message", '"lo"'),
    ("plan", '{"type":"plan","steps":["a","b"],"done":1}'),
    ("tool_start", '{"type":"tool_start","name":"w"}'),
    ("tool_end", '{"type":"tool_end","name":"w","status":"success"}'),
    ("something_new", '{"type":"something_new","x":1}'),
    ("done", '{"type":"done","error":null,"answer_seq":4}'),
]


def test_the_chat_stream_is_typed_events_in_order_with_tokens_and_unknowns(client, server):
    body = b": heartbeat\n\n" + sse(*CHAT)
    server.on(
        "POST",
        "/api/v1/automation/chat/stream",
        httpx.Response(200, content=body, headers={"content-type": "text/event-stream"}),
    )
    events = list(client.chat.stream({"query": "hi"}))
    assert [type(e).__name__ for e in events] == [
        "TurnEvent", "ModelEvent", "ActiveSkillsEvent", "MessageEvent", "MessageEvent", "PlanEvent", "ToolStartEvent", "ToolEndEvent", "UnknownEvent", "DoneEvent",
    ]  # fmt: skip
    assert "".join(e.content for e in events if e.type == "message") == "Hello"
    assert events[5].steps == ["a", "b"] and events[7].status.value == "success" and events[-1].answer_seq == 4
    assert events[8].type == "something_new" and events[8].data["x"] == 1
    assert server.seen[0].headers["accept"] == "text/event-stream"


def test_a_stream_that_drops_names_the_turn_and_is_not_re_sent(client, server):
    class Dropping(httpx.SyncByteStream):
        def __iter__(self):
            yield sse(*CHAT[:4])
            raise httpx.ReadError("cut")

    server.on("POST", "/api/v1/automation/chat/stream", httpx.Response(200, stream=Dropping()))
    seen = []
    with pytest.raises(errors.StreamInterrupted) as e:
        for ev in client.chat.stream({"query": "hi"}):
            seen.append(ev.type)
    assert e.value.turn_id == "t1" and seen == ["turn", "model", "active_skills", "message"]
    assert server.count("POST", "/api/v1/automation/chat/stream") == 1


def test_a_stream_that_ends_without_done_is_interrupted(client, server):
    server.on("POST", "/api/v1/automation/chat/stream", httpx.Response(200, content=sse(*CHAT[:2])))
    with pytest.raises(errors.StreamInterrupted) as e:
        list(client.chat.stream({"query": "hi"}))
    assert e.value.turn_id == "t1"


def test_error_events_are_events_and_a_refused_stream_raises_before_any(client, server):
    frames = [("error", '{"type":"error","content":"boom"}'), ("done", '{"type":"done","error":"boom"}')]
    server.on("POST", "/api/v1/automation/chat/stream", httpx.Response(200, content=sse(*frames)))
    events = list(client.chat.stream({"query": "hi"}))
    assert events[0].type == "error" and events[0].content == "boom" and events[1].error == "boom"
    server.on(
        "POST",
        "/api/v1/automation/chat/stream",
        js(429, {"error": "rate_limited", "detail": "slow"}, **{"Retry-After": "7"}),
    )
    with pytest.raises(errors.RateLimited) as e:
        list(client.chat.stream({"query": "hi"}))
    assert e.value.retry_after == 7.0


def test_another_event_stream_yields_raw_frames(client, server):
    server.on(
        "GET",
        "/api/v1/workflow/runs/r1/events",
        httpx.Response(200, content=b'id: 3\nevent: step\ndata: {"a": 1}\n\nevent: end\ndata: ok\n\n'),
    )
    got = list(client.workflow.runs.events.list("r1"))
    assert [(g.event, g.data, g.id) for g in got] == [("step", {"a": 1}, "3"), ("end", "ok", None)]


# -- the async twin -------------------------------------------------------------------------------------------------
def test_the_async_client_calls_pages_and_streams(server, make_async):
    import asyncio

    server.on(
        "GET",
        "/api/v1/automation/sessions",
        lambda r: js(
            200,
            {
                "limit": 2,
                "offset": int(r.url.params.get("offset", 0)),
                "total": 3,
                "sessions": PAGE(
                    2 if int(r.url.params.get("offset", 0)) == 0 else 1, int(r.url.params.get("offset", 0))
                ),
            },
        ),
    )
    server.on(
        "POST",
        "/api/v1/automation/chat/stream",
        httpx.Response(200, content=sse(*CHAT[:1], ("done", '{"type":"done"}'))),
    )

    async def go():
        async with make_async(api_key="kyn_a_b") as c:
            ids = [s.session_id async for s in c.sessions.list_iter(limit=2)]
            evs = [e.type async for e in c.chat.stream({"query": "x"})]
            return ids, evs

    ids, evs = asyncio.run(go())
    assert ids == ["s0", "s1", "s2"] and evs == ["turn", "done"]


def test_async_concurrent_callers_refresh_exactly_once(make_async):
    import asyncio

    valid = {"now": "unset"}
    server, state = _theft_aware_server(valid)
    c = kynon.AsyncKynon(
        base_url=BASE,
        access_token=jwt(1800),
        refresh_token="r0",
        http_client=httpx.AsyncClient(transport=httpx.MockTransport(server.handler)),
    )

    async def go():
        return await asyncio.gather(*[c.sessions.list() for _ in range(8)], return_exceptions=True)

    out = asyncio.run(go())
    assert all(not isinstance(r, Exception) for r in out), out
    assert state["n"] == 1 and not state.get("theft")


def test_a_deprecated_operation_warns():
    from kynon._core import _warn_deprecated
    from kynon._ops import Operation

    op = Operation("x.y", "GET", "/", "open", "json", None, None, False, None, True, False)
    with warnings.catch_warnings(record=True) as w:
        warnings.simplefilter("always")
        _warn_deprecated(op)
    assert w and issubclass(w[0].category, DeprecationWarning)


def test_check_api_version_warns_outside_the_supported_range(server, client):
    import warnings

    import kynon

    assert kynon.SUPPORTED_API == ">=0.139,<1.0"
    for served, warns in [("0.139.0", False), ("0.140.2", False), ("0.138.9", True), ("1.0.0", True)]:
        server.on("GET", "/", js(200, {"api_version": served}))
        with warnings.catch_warnings(record=True) as seen:
            warnings.simplefilter("always")
            assert client.check_api_version() == served
        assert bool(seen) is warns, served
