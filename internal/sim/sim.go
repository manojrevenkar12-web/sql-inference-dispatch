// Package sim runs the dispatch engine against the simulated endpoints in virtual time.
//
// Statements arrive, the engine is pumped every tick (50 ms) and on every arrival, batches complete at the time the
// endpoint says they do. Nothing reads a wall clock, so a world replays exactly.
package sim

import (
	"container/heap"
	"math"
	"sort"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/backend"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/dispatch"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

const Tick = 0.05

type done struct {
	at  float64
	seq uint64
	b   *dispatch.Batch
	out backend.Outcome
}

type queue []done

func (q queue) Len() int { return len(q) }
func (q queue) Less(i, j int) bool {
	if q[i].at != q[j].at {
		return q[i].at < q[j].at
	}
	return q[i].seq < q[j].seq
}
func (q queue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *queue) Push(x any)   { *q = append(*q, x.(done)) }
func (q *queue) Pop() any {
	old := *q
	x := old[len(old)-1]
	*q = old[:len(old)-1]
	return x
}

// StatementResult is what a statement looked like to the person who ran it.
type StatementResult struct {
	ID        int            `json:"id"`
	Account   int            `json:"account"`
	Size      string         `json:"size"`
	Function  string         `json:"function"`
	Input     string         `json:"input"`
	Rows      int            `json:"rows"`
	ArriveS   float64        `json:"arrive_s"`
	Seconds   float64        `json:"seconds"`
	Success   bool           `json:"success"`
	OK        int            `json:"ok"`
	Failed    int            `json:"failed"`
	Cached    int            `json:"cached"`
	Reasons   map[string]int `json:"reasons,omitempty"`
	Credits   float64        `json:"credits"`
	QuoteEst  float64        `json:"quote_est"`
	QuoteHi   float64        `json:"quote_hi"`
	Error     string         `json:"error,omitempty"`
	Unfinised bool           `json:"unfinished,omitempty"`
}

type Result struct {
	Design     string            `json:"design"`
	Statements []StatementResult `json:"statements"`
	Stats      dispatch.Stats    `json:"stats"`
	EndS       float64           `json:"end_s"`
}

// Run plays one world through one design.
func Run(w *workload.World, split string, seed uint64, d dispatch.Design, p dispatch.Policy) Result {
	stmts := workload.Statements(w, seed)
	be := backend.New(w, split, seed)
	eng := dispatch.New(w, d, p, seed)
	q := &queue{}
	var seq uint64
	next := 0
	now := 0.0
	horizon := w.Minutes*60 + 6000 // allow the last statements to finish or pass their deadline
	send := func(t float64, bs []*dispatch.Batch) {
		for _, b := range bs {
			att := 0
			for _, it := range b.Items {
				if it.Attempt > att {
					att = it.Attempt
				}
			}
			out := be.Send(t, b.Lane.Model.Name, b.ID, att, b.Rows, b.TimeoutS)
			seq++
			heap.Push(q, done{at: t + out.LatencyS, seq: seq, b: b, out: out})
		}
	}
	tick := 0.0
	for now < horizon {
		// next event: arrival, completion or tick
		t := tick
		if next < len(stmts) && stmts[next].ArriveS < t {
			t = stmts[next].ArriveS
		}
		if q.Len() > 0 && (*q)[0].at < t {
			t = (*q)[0].at
		}
		now = t
		switch {
		case q.Len() > 0 && (*q)[0].at == t:
			d := heap.Pop(q).(done)
			if d.out.Billed {
				be.Release(d.b.Lane.Model.Name)
			}
			eng.Complete(now, d.b, d.out)
		case next < len(stmts) && stmts[next].ArriveS == t:
			eng.Arrive(now, stmts[next])
			next++
			send(now, eng.Pump(now))
		default:
			send(now, eng.Pump(now))
			tick += Tick
		}
		if next >= len(stmts) && eng.Active() == 0 && q.Len() == 0 {
			break
		}
	}
	res := Result{Design: d.Name, Stats: eng.Stats, EndS: now}
	fin := map[int]*dispatch.Stmt{}
	for _, st := range eng.Finished {
		fin[st.S.ID] = st
	}
	for _, s := range stmts {
		st, ok := fin[s.ID]
		r := StatementResult{ID: s.ID, Account: s.Account, Size: s.Size, Function: s.Function, Input: s.Input, Rows: s.Rows, ArriveS: round(s.ArriveS)}
		if !ok {
			r.Unfinised = true
			r.Error = "did not finish"
			res.Statements = append(res.Statements, r)
			continue
		}
		r.Seconds, r.Success, r.OK, r.Failed, r.Cached = round(st.End-st.Start), st.Success, st.OK, st.Failed, st.Cached
		r.Credits, r.QuoteEst, r.QuoteHi, r.Error = round(st.Spent), round(st.QuoteEst), round(st.QuoteHi), st.Error
		if len(st.Reasons) > 0 {
			r.Reasons = st.Reasons
		}
		res.Statements = append(res.Statements, r)
	}
	sort.Slice(res.Statements, func(i, j int) bool { return res.Statements[i].ID < res.Statements[j].ID })
	res.Stats.Credits = round(res.Stats.Credits)
	return res
}

func round(x float64) float64 { return math.Round(x*1e6) / 1e6 }
