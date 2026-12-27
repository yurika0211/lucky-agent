#!/usr/bin/env python3
"""Capture synthetic terminal receipts and count model-visible fields (no model calls)."""

import argparse
import json
import os
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory

SCRIPT_DIR = Path(__file__).resolve().parent


def sample(checkout, output):
    agent = checkout.resolve(strict=True) / "agent"
    fixture = SCRIPT_DIR / "testdata" / "terminal_sample.go.txt"
    virtual = agent / "token_probe_test.go"
    if virtual.exists():
        raise ValueError(f"unexpected file at {virtual}")
    with TemporaryDirectory() as tmp:
        overlay = Path(tmp) / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(virtual): str(fixture)}}), encoding="utf-8")
        raw = Path(tmp) / "result.json"
        subprocess.run(
            ["go", "test", "-mod=readonly", "-race", "-count=1", "-overlay", str(overlay),
             "-run", "^TestTerminalTokenSample$", "."],
            cwd=agent, env=dict(os.environ, GOWORK="off", SAMPLE=str(raw)), check=True,
        )
        with output.open("xb") as f:
            f.write(raw.read_bytes())


def count(paths):
    import tiktoken

    encoding = tiktoken.get_encoding("cl100k_base")
    for path in paths:
        data = json.loads(path.read_text(encoding="utf-8"))
        sizes = {key: len(encoding.encode(data[key])) for key in ("start", "notice", "status", "delta")}
        sizes["start_plus_notice"] = sizes["start"] + sizes["notice"]
        sizes["including_status"] = sizes["start_plus_notice"] + sizes["status"]
        print(path.name, data["start_ms"], data["elapsed_ms"], sizes)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="mode", required=True)
    capture = sub.add_parser("capture", help="Run the same synthetic command in a local checkout")
    capture.add_argument("checkout", type=Path)
    capture.add_argument("output", type=Path)
    compare = sub.add_parser("count", help="Count saved samples with tiktoken")
    compare.add_argument("paths", type=Path, nargs="+")
    args = parser.parse_args()
    if args.mode == "capture":
        sample(args.checkout, args.output)
    else:
        count(args.paths)


if __name__ == "__main__":
    main()
