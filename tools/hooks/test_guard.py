from pathlib import Path

from guard import check


def edit(path, text="x", root=None):
    return {"tool_name": "Write", "tool_input": {"file_path": str(path), "content": text}}


def test_generated_and_frozen_files(tmp_path):
    assert "generated" in check(edit(tmp_path / "README.md"), tmp_path)
    assert "generated" in check(edit(tmp_path / "docs/charts/success.svg"), tmp_path)
    assert "held-out" in check(edit(tmp_path / "results/heldout.json"), tmp_path)
    assert check(edit(tmp_path / "configs/claims.json"), tmp_path) is None
    (tmp_path / "results").mkdir()
    (tmp_path / "results/heldout.lock").write_text("{}")
    assert "frozen" in check(edit(tmp_path / "configs/claims.json"), tmp_path)


def test_code_rules(tmp_path):
    assert "row values" in check(edit(tmp_path / "internal/server/x.go", 's.log.Info("x", "rows", r.rows)'), tmp_path)
    assert check(edit(tmp_path / "internal/server/x.go", 's.log.Info("x", "rows", len(r.rows))'), tmp_path) is None
    assert check(edit(tmp_path / "internal/server/x.go", 's.log.Info("x", "prompt", ru.prompt)'), tmp_path) is not None
    assert check(edit(tmp_path / "internal/server/x.go", 's.log.Info("x", "statement", r.id)'), tmp_path) is None
    assert "math/rand" in check(edit(tmp_path / "internal/dispatch/x.go", 'import "math/rand"'), tmp_path)
    assert check(edit(tmp_path / "internal/lab/x.go", 'import "math/rand"'), tmp_path) is None
    assert "secret" in check(edit(tmp_path / "a.txt", "AKIAABCDEFGHIJKLMNOP"), tmp_path)
    assert "outside" in check(edit(Path("/etc/passwd")), tmp_path)


def test_shell_rules():
    bash = lambda c: {"tool_name": "Bash", "tool_input": {"command": c}}
    assert check(bash("go run ./cmd/sid heldout")) is not None
    assert check(bash("rm -f results/heldout.lock")) is not None
    assert check(bash("curl https://example.com")) is not None
    assert check(bash("curl -s localhost:8080/metrics")) is None
    assert check(bash("go run ./cmd/sid dev")) is None
