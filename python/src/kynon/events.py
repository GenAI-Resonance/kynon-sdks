"""The chat stream's events and the server-sent-events frame parser (sdk-design §5; `x-sdk.stream` in the contract).

A frame is `event: <name>` and `data: <json>`. A token's data is a BARE JSON STRING (`event: message`, `data: "Hel"`) and
becomes a `MessageEvent`; every other frame's data is an object carrying its own `type`. An event type this SDK does not
know arrives as `UnknownEvent`, so an older SDK keeps working when the server adds one.
"""

from __future__ import annotations

import json
from collections.abc import Iterable, Iterator
from dataclasses import dataclass
from typing import Any, Union

from pydantic import ValidationError

from kynon._generated import models as m

#: Every typed event: the contract's `ChatEvent` union.
_EVENT_TYPES = {
    arm.model_fields["type"].annotation.__args__[0]: arm for arm in m.ChatEvent.model_fields["root"].annotation.__args__
}


@dataclass(frozen=True)
class UnknownEvent:
    """An event whose type this SDK does not know (or whose data did not fit its model): its raw data, kept."""

    type: str
    data: Any


@dataclass(frozen=True)
class SseEvent:
    """A frame of any other event stream (a run's events, a session's): its `event:` name, parsed data and `id:`."""

    event: str | None
    data: Any
    id: str | None = None


ChatStreamEvent = Union[tuple(_EVENT_TYPES.values()) + (UnknownEvent,)]  # type: ignore[valid-type]  # noqa: UP007


class FrameParser:
    """The SSE line grammar, one line at a time (so the sync and the async readers share it): `feed(line)` answers a
    finished frame (event, data, id) on its blank line, else None; `end()` the last frame a stream ended inside."""

    def __init__(self) -> None:
        self._event: str | None = None
        self._id: str | None = None
        self._data: list[str] = []

    def end(self) -> tuple[str | None, str, str | None] | None:
        done = (self._event, "\n".join(self._data), self._id) if self._data else None
        self._event, self._id, self._data = None, None, []
        return done

    def feed(self, line: str) -> tuple[str | None, str, str | None] | None:
        if line == "":
            return self.end()
        if line.startswith(":"):  # a comment: the server's heartbeat
            return None
        name, _, value = line.partition(":")
        value = value[1:] if value.startswith(" ") else value
        if name == "data":
            self._data.append(value)
        elif name == "event":
            self._event = value
        elif name == "id":
            self._id = value
        return None


def frames(lines: Iterable[str]) -> Iterator[tuple[str | None, str, str | None]]:
    """(event, data, id) per frame of an SSE stream's lines (no line endings)."""
    parser = FrameParser()
    for line in lines:
        if (frame := parser.feed(line)) is not None:
            yield frame
    if (frame := parser.end()) is not None:
        yield frame


def _json(text: str) -> Any:
    try:
        return json.loads(text)
    except ValueError:
        return text


def chat_event(event: str | None, data: str) -> ChatStreamEvent:
    """One chat frame as a typed event."""
    if data == "[DONE]":
        return m.DoneEvent(type="done")
    parsed = _json(data)
    if not isinstance(parsed, dict):  # a token: the bare string
        return m.MessageEvent(type="message", content=str(parsed))
    parsed.setdefault("type", event or "unknown")
    arm = _EVENT_TYPES.get(parsed["type"])
    if arm is None:
        return UnknownEvent(parsed["type"], parsed)
    try:
        return arm.model_validate(parsed)
    except ValidationError:
        return UnknownEvent(parsed["type"], parsed)


def sse_event(event: str | None, data: str, ident: str | None) -> SseEvent:
    return SseEvent(event, _json(data), ident)
