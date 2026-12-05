"""What the Go and Java generators share: reading the contract (`public-api.json`) into plain facts - the operations with
their parameters, body and answer, the resource tree they hang on, and word-splitting for names. Standard library only.

The contract already says everything an operation needs (`x-sdk`: resource, method, reach, pagination, idempotency,
stream), so a generator is a few hundred lines of this, not a template engine.
"""

from __future__ import annotations

import json
import pathlib
import re


def load(path: pathlib.Path) -> dict:
    return json.loads(path.read_text(encoding="utf-8"))


def ref_name(s: dict) -> str | None:
    return s["$ref"].rsplit("/", 1)[-1] if "$ref" in s else None


def words(name: str) -> list[str]:
    """`turn_id`, `Idempotency-Key`, `LLMProviderRead` -> ['turn', 'id'], ['idempotency', 'key'], ['llm', 'provider', 'read']."""
    out: list[str] = []
    for chunk in re.split(r"[^0-9A-Za-z]+", name):
        out += [w.lower() for w in re.findall(r"[A-Z]+(?![a-z])|[A-Z]?[a-z]+|[0-9]+", chunk)]
    return out or ["value"]


def answer_kind(op: dict, x: dict) -> tuple[str, dict | None]:
    """(kind, schema) of the success answer: json | binary | none | chat | sse."""
    code = next((c for c in op["responses"] if c.startswith("2")), "200")
    content = op["responses"][code].get("content", {})
    if "text/event-stream" in content:
        return ("chat" if x.get("stream") else "sse"), None
    if "application/json" in content:
        return "json", content["application/json"].get("schema", {})
    return ("binary", None) if content else ("none", None)


def operations(spec: dict) -> list[dict]:
    out = []
    for path, methods in spec["paths"].items():
        for method, op in methods.items():
            x = op["x-sdk"]
            body = None
            req = op.get("requestBody")
            if req:
                ctype, content = next(iter(req["content"].items()))
                body = {"content": ctype, "required": bool(req.get("required")), "schema": content.get("schema", {})}
            kind, schema = answer_kind(op, x)
            out.append(
                {
                    "name": op["operationId"],
                    "method": method.upper(),
                    "path": path,
                    "reach": x["reach"],
                    "kind": kind,
                    "schema": schema,
                    "params": [
                        {"wire": p["name"], "in": p["in"], "required": bool(p.get("required")), "schema": p.get("schema", {})}
                        for p in op.get("parameters", [])
                    ],
                    "body": body,
                    "pagination": x.get("pagination"),
                    "idempotent": bool(x.get("idempotent")),
                    "idempotency_key": x.get("idempotency_key"),
                    "deprecated": bool(op.get("deprecated")),
                }
            )
    return sorted(out, key=lambda o: o["name"])


def tree(ops: list[dict]) -> dict:
    """The resource tree: {"children": {segment: node}, "methods": [(verb, op)]}. A name that is both a resource and a
    method (`agents.runs` and `agents.runs.create` with a verb `runs`) cannot be a call: refused here."""
    root: dict = {"children": {}, "methods": []}
    for o in ops:
        *segments, verb = o["name"].split(".")
        node = root
        for seg in segments:
            node = node["children"].setdefault(seg, {"children": {}, "methods": []})
        node["methods"].append((verb, o))

    def check(node: dict, path: list[str]) -> None:
        for verb, _ in node["methods"]:
            if verb in node["children"]:
                raise SystemExit(f"a name is both a resource and a method: {'.'.join(path + [verb])}")
        for seg, child in node["children"].items():
            check(child, path + [seg])

    check(root, [])
    return root


def walk(node: dict, path: list[str] | None = None):
    """(path, node) for every resource below the root, parents first, in name order."""
    path = path or []
    for seg in sorted(node["children"]):
        yield path + [seg], node["children"][seg]
        yield from walk(node["children"][seg], path + [seg])
