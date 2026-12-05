"""The generated layer against the contract it came from: the drift check, and every operation reachable by its name."""

import json
import pathlib
import subprocess
import sys

import pytest

from kynon import Kynon
from kynon._generated.operations import OPS

ROOT = pathlib.Path(__file__).resolve().parent.parent
SPEC = json.loads((ROOT / "contract" / "public-api.json").read_text())


def _contract_ops():
    return {op["operationId"]: (m.upper(), p, op) for p, ops in SPEC["paths"].items() for m, op in ops.items()}


def test_the_generated_layer_is_what_the_contract_generates():
    """The drift check: regenerate from `contract/public-api.json` and compare - the SDK can never trail it unnoticed."""
    out = subprocess.run(
        [sys.executable, str(ROOT / "scripts" / "generate.py"), "--check"], capture_output=True, text=True
    )
    assert out.returncode == 0, out.stdout + out.stderr


def test_every_public_operation_is_an_sdk_method_with_its_contracts_facts():
    ops = _contract_ops()
    assert set(OPS) == set(ops), "an operation is missing from, or not in, the contract"
    client = Kynon("kyn_a_b", base_url="https://x.test")
    for name, (method, path, op) in ops.items():
        o = OPS[name]
        assert (o.method, o.path, o.reach) == (method, path, op["x-sdk"]["reach"])
        assert o.pagination == op["x-sdk"].get("pagination") and o.idempotent == bool(op["x-sdk"].get("idempotent"))
        target = client
        *resources, verb = name.split(".")
        for r in resources:
            target = getattr(target, r)
        assert callable(getattr(target, verb)), name
        if o.pagination:
            assert callable(getattr(target, verb + "_iter")), name


def test_the_streams_are_the_contracts():
    kinds = {n: o.kind for n, o in OPS.items() if o.kind in ("chat", "sse")}
    assert kinds["chat.stream"] == "chat"
    assert {n for n, k in kinds.items() if k == "chat"} == {
        n for n, (_, _, op) in _contract_ops().items() if op["x-sdk"].get("stream")
    }


def test_the_chat_events_are_the_contracts_union():
    from kynon import events

    union = SPEC["components"]["schemas"]["ChatEvent"]["discriminator"]["mapping"]
    assert set(events._EVENT_TYPES) == set(union)


@pytest.mark.parametrize("name", ["sessions.list", "sentiment.analyses.list", "skills.list"])
def test_a_paginated_operations_items_field_is_a_field_of_its_model(name):
    o = OPS[name]
    field = o.pagination["items"]
    assert field in o.model.model_fields, (name, field)
