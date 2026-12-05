#!/usr/bin/env python3
"""The one place the backend's contract enters this repository.

`contract/public-api.json` is a copy of kynon-backend's `docs/contracts/public-api.json` at a commit. Each SDK keeps its
own copy beside its code (so its container and its package build see it): this script copies the root file to them, and
`--check` fails when any differs (CI runs it, and every SDK's drift test then checks its generated code against its own
copy).

    python scripts/sync_contract.py [--check]
"""

import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
SOURCE = ROOT / "contract" / "public-api.json"
COPIES = [ROOT / d / "contract" / "public-api.json" for d in ("python", "go", "java")]


def main() -> int:
    check = "--check" in sys.argv
    want = SOURCE.read_bytes()
    stale = [c for c in COPIES if not c.exists() or c.read_bytes() != want]
    if check:
        for c in stale:
            print(f"STALE: {c.relative_to(ROOT)} differs from contract/public-api.json: run scripts/sync_contract.py")
        return 1 if stale else 0
    for c in COPIES:
        c.parent.mkdir(parents=True, exist_ok=True)
        c.write_bytes(want)
    print("copied to " + ", ".join(str(c.parent.parent.name) for c in COPIES))
    return 0


if __name__ == "__main__":
    sys.exit(main())
