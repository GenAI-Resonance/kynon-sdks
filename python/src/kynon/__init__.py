"""Kynon's Python SDK: `from kynon import Kynon`. Generated from the platform's public contract
(`contract/public-api.json`), with a hand-written core for auth, retries, errors, pagination and the chat stream.

Copyright © 2026 GenAI Resonance LLP. Licensed under the Apache License, Version 2.0.
"""

from kynon import errors
from kynon.client import API_VERSION, MIN_API_VERSION, SUPPORTED_API, AsyncKynon, Kynon
from kynon.errors import *  # noqa: F401,F403
from kynon.events import ChatStreamEvent, SseEvent, UnknownEvent

__version__ = "0.2.0"
__all__ = [
    "API_VERSION",
    "MIN_API_VERSION",
    "SUPPORTED_API",
    "AsyncKynon",
    "ChatStreamEvent",
    "Kynon",
    "SseEvent",
    "UnknownEvent",
    "errors",
    "__version__",
]
