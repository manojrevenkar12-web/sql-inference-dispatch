"""Claude Code PostToolUse hook: after an edit to engine code or settings, say what must be regenerated."""

from __future__ import annotations

import json
import sys

WATCH = ("/internal/dispatch/", "/internal/backend/", "/internal/workload/", "/internal/sim/", "/configs/")


def main() -> int:
    event = json.load(sys.stdin)
    path = (event.get("tool_input") or {}).get("file_path", "")
    if any(w in path for w in WATCH):
        print("Engine or settings changed: run `go test -race ./...` and `go run ./cmd/sid dev`; if the hash moved, run `go run ./cmd/sid readme` and commit results/dev.json, README.md and docs/charts with the change.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
