"""Claude Code PreToolUse hook: the repository's hard rules, checked before a coding agent acts.

Exit 2 blocks the tool call and the message on stderr says why. Rules (see AGENTS.md):
- README.md and docs/charts are generated, never edited by hand;
- the held-out record is never touched, and the claims are frozen once the held-out lock exists;
- no log line carries row values, prompts or answers;
- math/rand stays out of the engine and the simulator (same luck for every design);
- no network fetches from the shell, no running the held-out study, no secrets in the tree.
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
GENERATED = {"README.md"}
GENERATED_DIRS = ("docs/charts/",)
FROZEN = {"results/heldout.json", "results/heldout.lock"}
DETERMINISTIC = ("internal/dispatch/", "internal/sim/", "internal/backend/", "internal/workload/")
SECRET = re.compile(r"(sk-ant-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|-----BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY-----)")
NETWORK = re.compile(r"(^|[;&|]\s*)(curl|wget)\s+(?!-s\s+localhost|-s\s+127\.0\.0\.1|localhost|127\.0\.0\.1)")
ROW_LOG = re.compile(r"\.(Info|Warn|Error|Debug)\([^\n]*(?<!len\()\b(r\.rows|ru\.rows|req\.Rows|r\.values|ru\.values|req\.Prompt|r\.prompt|ru\.prompt)\b")


def check(event: dict, root: Path = ROOT) -> str | None:
    tool = event.get("tool_name", "")
    args = event.get("tool_input", {}) or {}
    if tool in ("Edit", "Write", "MultiEdit"):
        path = Path(args.get("file_path", ""))
        try:
            rel = path.resolve().relative_to(root.resolve()).as_posix()
        except ValueError:
            return f"{path} is outside the repository"
        if rel in GENERATED or rel.startswith(GENERATED_DIRS):
            return f"{rel} is generated: edit docs/README.template.md or internal/lab/report.go, then run `go run ./cmd/sid readme`"
        if rel in FROZEN:
            return f"{rel} is the held-out record and must not be edited"
        if rel == "configs/claims.json" and (root / "results/heldout.lock").exists():
            return "the held-out run has happened: the claims are frozen"
        text = args.get("content") or args.get("new_string") or ""
        for e in args.get("edits") or []:
            text += "\n" + (e.get("new_string") or "")
        if SECRET.search(text):
            return "this edit contains what looks like a secret"
        if rel.endswith(".go") and ROW_LOG.search(text):
            return "log lines must not carry row values, prompts or answers (AGENTS.md invariant 6)"
        if rel.startswith(DETERMINISTIC) and '"math/rand' in text:
            return "math/rand breaks same-luck comparisons: use workload.Hash / workload.U (AGENTS.md invariant 2)"
    if tool == "Bash":
        cmd = args.get("command", "")
        if re.search(r"\bsid\s+heldout\b", cmd):
            return "the held-out study runs once, by a person, after the claims are committed"
        if re.search(r"\brm\b[^\n]*results/heldout", cmd):
            return "the held-out record must not be deleted"
        if NETWORK.search(cmd):
            return "no network fetches from the shell; talk to the local service only"
    return None


def main() -> int:
    reason = check(json.load(sys.stdin))
    if reason:
        print(reason, file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
