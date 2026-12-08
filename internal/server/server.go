// Package server runs the dispatch engine in wall-clock time behind an HTTP API.
//
// The engine is the same one the simulator drives; here a loop pumps it every 20 ms and each batch is sent to an
// endpoint in its own goroutine. Endpoints are the simulated models of configs/world.json with their latency scaled
// down, so the service behaves like the study without needing GPUs. Swap the Sender for a real model client to use
// it for real.
//
//	POST /v1/quote          cost quote for a statement before it runs
//	POST /v1/statements     run an AI function over rows; per-row values, or NULL with a reason
//	GET  /v1/statements/ID  what happened to a statement: rows, failures by reason, cost against quote
//	POST /v1/faults         inject a fault window on a model (rehearse an incident)
//	GET  /metrics           Prometheus text format
//	GET  /healthz
package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/backend"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/dispatch"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

type Server struct {
	mu      sync.Mutex
	eng     *dispatch.Engine
	be      *backend.Sim
	w       *workload.World
	start   time.Time
	speed   float64 // wall seconds per simulated second of model latency
	nextID  int
	stmts   map[int]*run
	byStmt  map[*dispatch.Stmt]*run
	log     *slog.Logger
	metrics map[string]float64
	quit    chan struct{}
}

type run struct {
	id      int
	st      *dispatch.Stmt
	fn      string
	prompt  string
	labels  []string
	rows    []string
	values  []any
	errs    []string
	done    chan struct{}
	closed  bool
	created time.Time
}

func New(w *workload.World, d dispatch.Design, p dispatch.Policy, speed float64, log *slog.Logger) *Server {
	s := &Server{w: w, start: time.Now(), speed: speed, stmts: map[int]*run{}, byStmt: map[*dispatch.Stmt]*run{}, log: log, metrics: map[string]float64{}, quit: make(chan struct{})}
	s.be = backend.New(w, "none", 7)
	s.eng = dispatch.New(w, d, p, 7)
	s.eng.OnRow = s.onRow
	go s.loop()
	return s
}

func (s *Server) Close() { close(s.quit) }

func (s *Server) now() float64 { return time.Since(s.start).Seconds() }

func (s *Server) loop() {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
			s.mu.Lock()
			now := s.now()
			bs := s.eng.Pump(now)
			s.settle()
			s.mu.Unlock()
			for _, b := range bs {
				go s.send(now, b)
			}
		}
	}
}

func (s *Server) send(now float64, b *dispatch.Batch) {
	s.mu.Lock()
	att := 0
	for _, it := range b.Items {
		if it.Attempt > att {
			att = it.Attempt
		}
	}
	out := s.be.Send(now, b.Lane.Model.Name, b.ID, att, b.Rows, b.TimeoutS)
	s.mu.Unlock()
	time.Sleep(time.Duration(out.LatencyS * s.speed * float64(time.Second)))
	s.mu.Lock()
	defer s.mu.Unlock()
	if out.Billed {
		s.be.Release(b.Lane.Model.Name)
	}
	s.metrics["batches_total{outcome=\""+out.Kind.String()+"\"}"]++
	s.eng.Complete(s.now(), b, out)
	s.settle()
}

// answer is the simulated model's output for a row: deterministic in the prompt and the value.
func answer(fn, prompt, value string, labels []string) any {
	h := workload.Hash(workload.StrHash(fn), workload.StrHash(prompt), workload.StrHash(value))
	switch fn {
	case "AI_FILTER":
		return h%2 == 0
	case "AI_CLASSIFY":
		if len(labels) == 0 {
			return nil
		}
		return labels[h%uint64(len(labels))]
	case "AI_EXTRACT":
		return map[string]string{"answer": fmt.Sprintf("extract-%x", h%4096)}
	default:
		return fmt.Sprintf("completion-%x", h%65536)
	}
}

func (s *Server) onRow(st *dispatch.Stmt, row int, reason string) {
	r := s.byStmt[st]
	if r == nil || row >= len(r.values) {
		return
	}
	if reason == "" {
		r.values[row] = answer(r.fn, r.prompt, r.rows[row], r.labels)
		r.errs[row] = ""
	} else {
		r.values[row] = nil
		r.errs[row] = reason
	}
}

// settle closes statements the engine has finished. Rows a failed statement never reached get its error.
func (s *Server) settle() {
	for _, r := range s.stmts {
		if r.st.Done && !r.closed {
			r.closed = true
			for i := range r.errs {
				if r.values[i] == nil && r.errs[i] == "" {
					if r.st.Success {
						r.errs[i] = "deadline"
					} else {
						r.errs[i] = "statement_failed"
					}
				}
			}
			s.metrics["statements_total{success=\""+strconv.FormatBool(r.st.Success)+"\"}"]++
			s.log.Info("statement.done", "statement", r.id, "function", r.fn, "rows", len(r.rows), "ok", r.st.OK, "failed", r.st.Failed, "success", r.st.Success, "credits", round(r.st.Spent), "quote_hi", round(r.st.QuoteHi), "seconds", round(time.Since(r.created).Seconds()))
			close(r.done)
		}
	}
}

func round(x float64) float64 { return math.Round(x*1e4) / 1e4 }

type Request struct {
	Function  string   `json:"function"`
	Prompt    string   `json:"prompt"`
	Input     string   `json:"input"`
	Rows      []string `json:"rows"`
	Labels    []string `json:"labels,omitempty"`
	Account   int      `json:"account"`
	DeadlineS float64  `json:"deadline_s"`
}

func (s *Server) statement(req Request, id int) (*workload.Statement, error) {
	fn := strings.ToUpper(req.Function)
	known := false
	for _, f := range s.w.Functions {
		known = known || f.Name == fn
	}
	if !known {
		return nil, fmt.Errorf("unknown function %q", req.Function)
	}
	if req.Input == "" {
		req.Input = "text"
	}
	model := ""
	for _, in := range s.w.Inputs {
		if in.Name == req.Input {
			model = in.Model
		}
	}
	if model == "" {
		return nil, fmt.Errorf("unknown input type %q", req.Input)
	}
	if len(req.Rows) == 0 || len(req.Rows) > 200000 {
		return nil, fmt.Errorf("rows: between 1 and 200000")
	}
	if req.DeadlineS <= 0 {
		req.DeadlineS = 120
	}
	rows := make([]workload.Row, len(req.Rows))
	for i, v := range req.Rows {
		tin := len(v)/4 + 16
		rows[i] = workload.Row{Index: i, TokensIn: tin, TokensOut: 4, Content: workload.StrHash(v), Bad: v == ""}
	}
	return workload.NewExplicit(s.w, id, req.Account, fn, req.Input, model, req.Prompt, req.DeadlineS, rows), nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "design": s.eng.D.Name})
	})
	mux.HandleFunc("POST /v1/quote", func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		st, err := s.statement(req, -1)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		est, hi := dispatch.Quote(st, s.w.ModelByName(st.Model), s.eng.P.QuoteSampleRows, s.eng.P.QuoteOverhead)
		writeJSON(w, 200, map[string]any{"credits_est": round(est), "credits_hi": round(hi), "rows": st.Rows, "model": st.Model})
	})
	mux.HandleFunc("POST /v1/statements", func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		s.mu.Lock()
		s.nextID++
		id := s.nextID
		ws, err := s.statement(req, id)
		if err != nil {
			s.mu.Unlock()
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ru := &run{id: id, fn: ws.Function, prompt: req.Prompt, labels: req.Labels, rows: req.Rows, values: make([]any, len(req.Rows)), errs: make([]string, len(req.Rows)), done: make(chan struct{}), created: time.Now()}
		ru.st = s.eng.Arrive(s.now(), ws)
		s.stmts[id] = ru
		s.byStmt[ru.st] = ru
		s.mu.Unlock()
		select {
		case <-ru.done:
		case <-r.Context().Done():
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		res := make([]map[string]any, len(ru.rows))
		for i := range ru.rows {
			m := map[string]any{"row": i, "value": ru.values[i]}
			if ru.errs[i] != "" {
				m["error"] = ru.errs[i]
			}
			res[i] = m
		}
		writeJSON(w, 200, map[string]any{"statement_id": id, "success": ru.st.Success, "error": ru.st.Error, "ok": ru.st.OK, "failed": ru.st.Failed, "credits": round(ru.st.Spent), "quote_hi": round(ru.st.QuoteHi), "results": res})
	})
	mux.HandleFunc("GET /v1/statements/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		s.mu.Lock()
		defer s.mu.Unlock()
		ru, ok := s.stmts[id]
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "no such statement"})
			return
		}
		writeJSON(w, 200, map[string]any{"statement_id": id, "function": ru.fn, "rows": len(ru.rows), "done": ru.st.Done, "success": ru.st.Success, "error": ru.st.Error, "ok": ru.st.OK, "failed": ru.st.Failed, "cached": ru.st.Cached, "failures_by_reason": ru.st.Reasons, "credits": round(ru.st.Spent), "quote_est": round(ru.st.QuoteEst), "quote_hi": round(ru.st.QuoteHi)})
	})
	mux.HandleFunc("POST /v1/faults", func(w http.ResponseWriter, r *http.Request) {
		var f struct {
			Model     string  `json:"model"`
			Seconds   float64 `json:"seconds"`
			LatencyX  float64 `json:"latency_x"`
			Error     float64 `json:"error"`
			CapacityX float64 `json:"capacity_x"`
		}
		if err := json.NewDecoder(r.Body).Decode(&f); err != nil || f.Seconds <= 0 {
			writeJSON(w, 400, map[string]string{"error": "model, seconds > 0, latency_x, error, capacity_x"})
			return
		}
		if f.LatencyX == 0 {
			f.LatencyX = 1
		}
		if f.CapacityX == 0 {
			f.CapacityX = 1
		}
		s.mu.Lock()
		now := s.now()
		s.be.AddFault(workload.Fault{Model: f.Model, StartMin: now / 60, Minutes: f.Seconds / 60, LatencyX: f.LatencyX, Error: f.Error, CapacityX: f.CapacityX})
		s.mu.Unlock()
		s.log.Info("fault.injected", "model", f.Model, "seconds", f.Seconds, "error", f.Error)
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		st := s.eng.Stats
		lines := []string{
			fmt.Sprintf("sid_sends_total %d", st.Sends),
			fmt.Sprintf("sid_retries_total %d", st.Retries),
			fmt.Sprintf("sid_hedges_total %d", st.Hedges),
			fmt.Sprintf("sid_cache_hits_total %d", st.CacheHits),
			fmt.Sprintf("sid_breaker_opens_total %d", st.BreakerOpen),
			fmt.Sprintf("sid_credits_total %g", st.Credits),
			fmt.Sprintf("sid_active_statements %d", s.eng.Active()),
		}
		keys := make([]string, 0, len(s.eng.Lanes))
		for k := range s.eng.Lanes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			l := s.eng.Lanes[k]
			lines = append(lines, fmt.Sprintf("sid_lane_inflight{model=%q} %d", k, l.Inflight), fmt.Sprintf("sid_lane_limit{model=%q} %g", k, l.Limit))
		}
		mk := make([]string, 0, len(s.metrics))
		for k := range s.metrics {
			mk = append(mk, k)
		}
		sort.Strings(mk)
		for _, k := range mk {
			lines = append(lines, fmt.Sprintf("sid_%s %g", k, s.metrics[k]))
		}
		w.Header().Set("content-type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
	})
	return mux
}
