"""End-to-end: DuckDB SQL -> sid_duckdb -> dispatchd (built from this repo) -> simulated models."""

import json
import os
import socket
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

import duckdb
import pytest

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / "clients" / "python"))
import sid_duckdb  # noqa: E402


def _port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


@pytest.fixture(scope="module")
def url(tmp_path_factory):
    binary = tmp_path_factory.mktemp("bin") / "dispatchd"
    subprocess.run(["go", "build", "-o", str(binary), "./cmd/dispatchd"], cwd=ROOT, check=True)
    port = _port()
    log = tmp_path_factory.mktemp("log") / "dispatchd.log"
    # Logs go to a file: a pipe nobody reads fills up and blocks the server mid-write.
    fh = open(log, "w")
    proc = subprocess.Popen(
        [str(binary), "-addr", f"127.0.0.1:{port}", "-configs", str(ROOT / "configs"), "-speed", "0.01"],
        stdout=fh,
        stderr=subprocess.STDOUT,
    )
    base = f"http://127.0.0.1:{port}"
    for _ in range(100):
        try:
            urllib.request.urlopen(base + "/healthz", timeout=1)
            break
        except OSError:
            time.sleep(0.05)
    yield base
    proc.terminate()
    proc.wait(timeout=10)
    fh.close()
    out = log.read_text()
    assert "statement.done" in out
    assert "confidential" not in out, "row text reached the service logs"


@pytest.fixture()
def con():
    c = duckdb.connect()
    c.sql(
        "CREATE TABLE tickets AS SELECT i AS id, CASE WHEN i % 50 = 0 THEN NULL "
        "ELSE 'confidential ticket body ' || i END AS body FROM range(5000) t(i)"
    )
    return c


def test_filter_over_a_table(url, con):
    client = sid_duckdb.register(con, url)
    rows = con.sql("SELECT id, body, ai_filter('Is this a complaint?', body) AS hit FROM tickets ORDER BY id").fetchall()
    assert len(rows) == 5000
    assert all(hit is None for _, body, hit in rows if body is None), "NULL input must give NULL"
    answered = [hit for _, body, hit in rows if body is not None and hit is not None]
    assert len(answered) >= 0.99 * 4900
    assert {True, False} <= set(answered)
    assert client.statements and all(s["success"] for s in client.statements)
    assert all(s["credits"] <= s["quote_hi"] for s in client.statements)
    # The same SQL gives the same answers: the simulated model is deterministic in prompt and value.
    again = con.sql("SELECT id, ai_filter('Is this a complaint?', body) FROM tickets ORDER BY id").fetchall()
    assert [r[1] for r in again] == [r[2] for r in rows]


def test_classify_and_extract(url, con):
    sid_duckdb.register(con, url)
    got = con.sql(
        "SELECT ai_classify('topic', body, 'billing,delivery,other') AS c, ai_extract('order id', body) AS e "
        "FROM tickets WHERE body IS NOT NULL LIMIT 200"
    ).fetchall()
    assert {c for c, _ in got if c} <= {"billing", "delivery", "other"}
    assert all("answer" in json.loads(e) for _, e in got if e)


def test_dead_model_raises_instead_of_nulls(url, con):
    client = sid_duckdb.register(con, url, deadline_s=15)
    q = client.quote("AI_COMPLETE", "summarise", ["a"] * 100)
    assert q["credits_hi"] > q["credits_est"] > 0
    req = urllib.request.Request(
        url + "/v1/faults",
        data=json.dumps({"model": "text-llm", "seconds": 30, "error": 1.0}).encode(),
        headers={"content-type": "application/json"},
    )
    urllib.request.urlopen(req)
    with pytest.raises(duckdb.Error, match="DispatchError|failed|model"):
        con.sql("SELECT ai_complete('summarise', body) FROM tickets LIMIT 300").fetchall()
