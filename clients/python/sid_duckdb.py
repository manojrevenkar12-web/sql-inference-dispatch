"""Call sql-inference-dispatch from DuckDB SQL.

    import duckdb, sid_duckdb
    con = duckdb.connect()
    sid_duckdb.register(con, "http://localhost:8080")
    con.sql("SELECT id, ai_filter('Is this a complaint?', body) FROM tickets")

Each function is a vectorised (Arrow) UDF: DuckDB hands it one vector of up to 2048 rows, and the vector goes to the
dispatcher as one statement. A row the dispatcher could not answer comes back as NULL, and the query keeps going;
a statement the dispatcher failed (more than 1% of its rows hit model failures) raises, so a broken model does
not quietly turn a whole column into NULLs.

Inside Snowflake the engine would hand the dispatcher the whole statement at once. DuckDB's UDF interface only
shows a vector at a time, so here one SQL query becomes one dispatcher statement per vector.
"""

from __future__ import annotations

import json
import urllib.error
import urllib.request

import duckdb
import pyarrow as pa

__all__ = ["Client", "DispatchError", "register"]


class DispatchError(RuntimeError):
    """The dispatcher failed the statement; message carries its reason."""


class Client:
    def __init__(self, url: str, account: int = 0, deadline_s: float = 120.0, timeout_s: float = 600.0):
        self.url = url.rstrip("/")
        self.account = account
        self.deadline_s = deadline_s
        self.timeout_s = timeout_s
        self.statements: list[dict] = []

    def _post(self, path: str, body: dict) -> dict:
        req = urllib.request.Request(
            self.url + path, data=json.dumps(body).encode(), headers={"content-type": "application/json"}
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout_s) as r:
                return json.load(r)
        except urllib.error.HTTPError as e:
            raise DispatchError(f"{path}: HTTP {e.code}: {e.read().decode(errors='replace')}") from None

    def quote(self, function: str, prompt: str, rows: list[str], input: str = "text") -> dict:
        return self._post("/v1/quote", {"function": function, "prompt": prompt, "input": input, "rows": rows})

    def run(self, function: str, prompt: str, rows: list[str | None], input: str = "text", labels=None) -> list:
        # NULL inputs stay NULL without a model call, as SQL functions do.
        idx = [i for i, v in enumerate(rows) if v is not None]
        out: list = [None] * len(rows)
        if not idx:
            return out
        body = {
            "function": function,
            "prompt": prompt,
            "input": input,
            "rows": [rows[i] for i in idx],
            "account": self.account,
            "deadline_s": self.deadline_s,
        }
        if labels:
            body["labels"] = list(labels)
        res = self._post("/v1/statements", body)
        self.statements.append({k: res.get(k) for k in ("statement_id", "success", "ok", "failed", "credits", "quote_hi")})
        if not res.get("success"):
            raise DispatchError(res.get("error") or "statement failed")
        for r in res["results"]:
            out[idx[r["row"]]] = r.get("value")
        return out


def _first(arr: pa.Array) -> str:
    for v in arr.to_pylist():
        if v is not None:
            return v
    return ""


def register(con: duckdb.DuckDBPyConnection, url: str, **kw) -> Client:
    """Register ai_filter, ai_classify, ai_extract and ai_complete on a DuckDB connection."""
    c = Client(url, **kw)

    def ai_filter(prompt: pa.Array, value: pa.Array) -> pa.Array:
        return pa.array(c.run("AI_FILTER", _first(prompt), value.to_pylist()), type=pa.bool_())

    def ai_classify(prompt: pa.Array, value: pa.Array, labels: pa.Array) -> pa.Array:
        ls = [x for x in _first(labels).split(",") if x]
        return pa.array(c.run("AI_CLASSIFY", _first(prompt), value.to_pylist(), labels=ls), type=pa.string())

    def ai_extract(prompt: pa.Array, value: pa.Array) -> pa.Array:
        vals = c.run("AI_EXTRACT", _first(prompt), value.to_pylist())
        return pa.array([None if v is None else json.dumps(v) for v in vals], type=pa.string())

    def ai_complete(prompt: pa.Array, value: pa.Array) -> pa.Array:
        return pa.array(c.run("AI_COMPLETE", _first(prompt), value.to_pylist()), type=pa.string())

    V = duckdb.sqltype("VARCHAR")
    kw_ = dict(type="arrow", null_handling="special", side_effects=True)
    con.create_function("ai_filter", ai_filter, [V, V], duckdb.sqltype("BOOLEAN"), **kw_)
    con.create_function("ai_classify", ai_classify, [V, V, V], V, **kw_)
    con.create_function("ai_extract", ai_extract, [V, V], V, **kw_)
    con.create_function("ai_complete", ai_complete, [V, V], V, **kw_)
    return c
