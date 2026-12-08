package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/dispatch"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newTestServer(t *testing.T) (*httptest.Server, *syncBuf) {
	t.Helper()
	w, err := workload.Load("../../configs/world.json")
	if err != nil {
		t.Fatal(err)
	}
	dc, err := dispatch.LoadConfig("../../configs/designs.json")
	if err != nil {
		t.Fatal(err)
	}
	d, err := dc.Design("platform")
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	s := New(w, d, dc.Policy, 0.01, slog.New(slog.NewJSONHandler(logs, nil)))
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); s.Close() })
	return ts, logs
}

func post(t *testing.T, url string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func rows(n int, prefix string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + strings.Repeat("x", i%7)
	}
	return out
}

func TestStatementReturnsEveryRow(t *testing.T) {
	ts, logs := newTestServer(t)
	in := rows(300, "confidential-customer-text-")
	in[17] = "" // an empty value is bad input: NULL for that row, the statement still succeeds
	code, m := post(t, ts.URL+"/v1/statements", map[string]any{"function": "ai_filter", "prompt": "Is this a complaint?", "rows": in, "deadline_s": 60})
	if code != 200 {
		t.Fatalf("status %d: %v", code, m)
	}
	if m["success"] != true {
		t.Fatalf("statement failed: %v", m["error"])
	}
	res := m["results"].([]any)
	if len(res) != len(in) {
		t.Fatalf("got %d results for %d rows", len(res), len(in))
	}
	nulls := 0
	for i, r := range res {
		row := r.(map[string]any)
		if row["value"] == nil {
			nulls++
			if row["error"] == nil {
				t.Fatalf("row %d is NULL without a reason", i)
			}
			continue
		}
		if _, ok := row["value"].(bool); !ok {
			t.Fatalf("AI_FILTER row %d returned %T", i, row["value"])
		}
	}
	if r17 := res[17].(map[string]any); r17["value"] != nil || r17["error"] != "bad_input" {
		t.Fatalf("empty row should be NULL with bad_input, got %v", r17)
	}
	if nulls > 3 {
		t.Fatalf("%d NULL rows in a healthy run", nulls)
	}
	if m["credits"].(float64) > m["quote_hi"].(float64) {
		t.Fatalf("spent %v over quote %v", m["credits"], m["quote_hi"])
	}
	if strings.Contains(logs.String(), "confidential-customer-text") {
		t.Fatal("row text reached the logs")
	}
	if !strings.Contains(logs.String(), "statement.done") {
		t.Fatal("no statement.done log line")
	}

	id := int(m["statement_id"].(float64))
	resp, err := http.Get(ts.URL + "/v1/statements/" + itoa(id))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var d map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&d)
	if d["done"] != true || int(d["rows"].(float64)) != len(in) {
		t.Fatalf("statement detail: %v", d)
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestClassifyUsesTheLabels(t *testing.T) {
	ts, _ := newTestServer(t)
	labels := []string{"billing", "delivery", "other"}
	code, m := post(t, ts.URL+"/v1/statements", map[string]any{"function": "AI_CLASSIFY", "prompt": "topic", "labels": labels, "rows": rows(40, "ticket ")})
	if code != 200 || m["success"] != true {
		t.Fatalf("status %d: %v", code, m)
	}
	for _, r := range m["results"].([]any) {
		v := r.(map[string]any)["value"]
		if v == nil {
			continue
		}
		ok := false
		for _, l := range labels {
			ok = ok || v == l
		}
		if !ok {
			t.Fatalf("label %v not in %v", v, labels)
		}
	}
}

func TestQuoteAndValidation(t *testing.T) {
	ts, _ := newTestServer(t)
	code, q := post(t, ts.URL+"/v1/quote", map[string]any{"function": "AI_COMPLETE", "prompt": "summarise", "rows": rows(1000, "a long-ish document body ")})
	if code != 200 {
		t.Fatalf("quote status %d: %v", code, q)
	}
	if q["credits_hi"].(float64) <= q["credits_est"].(float64) || q["credits_est"].(float64) <= 0 {
		t.Fatalf("quote %v", q)
	}
	if q["model"] != "text-llm" {
		t.Fatalf("text input should route to text-llm, got %v", q["model"])
	}
	for _, bad := range []map[string]any{
		{"function": "AI_DANCE", "rows": []string{"a"}},
		{"function": "AI_FILTER", "rows": []string{}},
		{"function": "AI_FILTER", "input": "video", "rows": []string{"a"}},
	} {
		if code, m := post(t, ts.URL+"/v1/statements", bad); code != 400 {
			t.Fatalf("%v: want 400, got %d %v", bad, code, m)
		}
	}
	resp, _ := http.Post(ts.URL+"/v1/statements", "application/json", strings.NewReader("{not json"))
	if resp.StatusCode != 400 {
		t.Fatalf("bad json: %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = http.Get(ts.URL + "/v1/statements/9999")
	if resp.StatusCode != 404 {
		t.Fatalf("unknown statement: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestOutageGivesRowNullsNotAHang(t *testing.T) {
	ts, logs := newTestServer(t)
	if code, m := post(t, ts.URL+"/v1/faults", map[string]any{"model": "vision-llm", "seconds": 3600, "error": 1.0}); code != 200 {
		t.Fatalf("fault: %d %v", code, m)
	}
	code, m := post(t, ts.URL+"/v1/statements", map[string]any{"function": "AI_EXTRACT", "input": "image", "prompt": "invoice total", "rows": rows(50, "img"), "deadline_s": 20})
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if m["success"] == true {
		t.Fatal("a statement against a dead model should fail, not report success")
	}
	for _, r := range m["results"].([]any) {
		row := r.(map[string]any)
		if row["value"] != nil || row["error"] == nil {
			t.Fatalf("row should be NULL with a reason: %v", row)
		}
	}
	if !strings.Contains(logs.String(), "fault.injected") {
		t.Fatal("fault not logged")
	}
	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{"sid_sends_total", "sid_breaker_opens_total", `sid_lane_limit{model="vision-llm"}`, `sid_statements_total{success="false"}`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("metrics missing %s:\n%s", want, b)
		}
	}
}
