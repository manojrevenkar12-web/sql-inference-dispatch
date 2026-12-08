package dispatch_test

import (
	"testing"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/backend"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/dispatch"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/sim"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

func load(t *testing.T) (*workload.World, *dispatch.Config) {
	t.Helper()
	w, err := workload.Load("../../configs/world.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := dispatch.LoadConfig("../../configs/designs.json")
	if err != nil {
		t.Fatal(err)
	}
	return w, c
}

func small(w *workload.World) workload.World {
	x := w.ForSplit("dev")
	x.Minutes = 8
	x.StatementsPerMinute = 6
	return x
}

func design(t *testing.T, c *dispatch.Config, name string) dispatch.Design {
	t.Helper()
	d, err := c.Design(name)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAblationOverridesOnlyItsSetting(t *testing.T) {
	_, c := load(t)
	p, a := design(t, c, "platform"), design(t, c, "minus_breaker")
	if a.Breaker || !p.Breaker {
		t.Fatal("breaker should be off only in the ablation")
	}
	a.Breaker, a.Name = p.Breaker, p.Name
	if a != p {
		t.Fatalf("ablation changed more than the breaker: %+v vs %+v", a, p)
	}
}

func TestSimulationReplaysExactly(t *testing.T) {
	w, c := load(t)
	x := small(w)
	a := sim.Run(&x, "dev", 5, design(t, c, "platform"), c.Policy)
	b := sim.Run(&x, "dev", 5, design(t, c, "platform"), c.Policy)
	if len(a.Statements) == 0 || len(a.Statements) != len(b.Statements) || a.Stats.Sends != b.Stats.Sends || a.Stats.Credits != b.Stats.Credits {
		t.Fatalf("two runs differ: %+v vs %+v", a.Stats, b.Stats)
	}
	for i := range a.Statements {
		if a.Statements[i].Seconds != b.Statements[i].Seconds || a.Statements[i].OK != b.Statements[i].OK {
			t.Fatalf("statement %d differs", i)
		}
	}
}

func TestBackpressureBoundsQueuedRows(t *testing.T) {
	w, c := load(t)
	x := small(w)
	d := design(t, c, "platform")
	r := sim.Run(&x, "dev", 2, d, c.Policy)
	u := sim.Run(&x, "dev", 2, design(t, c, "minus_backpressure"), c.Policy)
	if r.Stats.PeakQueued >= u.Stats.PeakQueued {
		t.Fatalf("backpressure should hold fewer rows in memory: %d vs %d", r.Stats.PeakQueued, u.Stats.PeakQueued)
	}
}

func stmt(w *workload.World, id, rows int, bad map[int]bool) *workload.Statement {
	rs := make([]workload.Row, rows)
	for i := range rs {
		rs[i] = workload.Row{Index: i, TokensIn: 300, TokensOut: 2, Content: workload.Hash(uint64(id), uint64(i)), Bad: bad[i]}
	}
	return workload.NewExplicit(w, id, id, "AI_FILTER", "text", "text-llm", "is this a complaint?", 600, rs)
}

type pend struct {
	at  float64
	b   *dispatch.Batch
	out backend.Outcome
}

// driver runs an engine against the simulated backend; batches in flight survive between calls.
type driver struct {
	e  *dispatch.Engine
	be *backend.Sim
	q  []pend
}

func (d *driver) run(from, until float64) {
	for now := from; now < until; now += 0.05 {
		keep := d.q[:0]
		var due []pend
		for _, p := range d.q {
			if p.at <= now {
				due = append(due, p)
			} else {
				keep = append(keep, p)
			}
		}
		d.q = keep
		for _, p := range due {
			if p.out.Billed {
				d.be.Release(p.b.Lane.Model.Name)
			}
			d.e.Complete(now, p.b, p.out)
		}
		for _, b := range d.e.Pump(now) {
			out := d.be.Send(now, b.Lane.Model.Name, b.ID, b.Items[0].Attempt, b.Rows, b.TimeoutS)
			d.q = append(d.q, pend{now + out.LatencyS, b, out})
		}
		if d.e.Active() == 0 && len(d.q) == 0 {
			return
		}
	}
}

func drive(e *dispatch.Engine, be *backend.Sim, from, until float64) {
	(&driver{e: e, be: be}).run(from, until)
}

func TestFairShareLetsASmallStatementPassALargeOne(t *testing.T) {
	w, c := load(t)
	x := small(w)
	for _, name := range []string{"platform", "minus_fair_share"} {
		d := design(t, c, name)
		d.Adaptive, d.Concurrency = false, 2 // a tight endpoint so ordering matters
		e := dispatch.New(&x, d, c.Policy, 1)
		dr := &driver{e: e, be: backend.New(&x, "none", 1)}
		big := e.Arrive(0, stmt(&x, 1, 20000, nil))
		dr.run(0, 1)
		little := e.Arrive(1, stmt(&x, 2, 100, nil))
		dr.run(1, 3000)
		if !big.Done || !little.Done {
			t.Fatalf("%s: statements did not finish", name)
		}
		fair := little.End < big.End
		if name == "platform" && !fair {
			t.Fatalf("with fair share the 100-row statement should finish first (%.1f vs %.1f)", little.End, big.End)
		}
		if name == "minus_fair_share" && fair {
			t.Fatalf("first come, first served should finish the big statement first")
		}
	}
}

func TestCorruptRowIsNullNotAFailedStatement(t *testing.T) {
	w, c := load(t)
	x := small(w)
	for _, name := range []string{"platform", "minus_row_errors"} {
		e := dispatch.New(&x, design(t, c, name), c.Policy, 1)
		reasons := map[int]string{}
		e.OnRow = func(_ *dispatch.Stmt, row int, reason string) { reasons[row] = reason }
		st := e.Arrive(0, stmt(&x, 1, 300, map[int]bool{7: true}))
		drive(e, backend.New(&x, "none", 1), 0, 600)
		if name == "platform" && (!st.Success || reasons[7] != "bad_input" || st.Failed != 1) {
			t.Fatalf("platform: want success with row 7 NULL for bad_input, got success=%v reasons[7]=%q failed=%d", st.Success, reasons[7], st.Failed)
		}
		if name == "minus_row_errors" && st.Success {
			t.Fatal("strict semantics: one corrupt row fails the statement")
		}
	}
}

func TestBreakerStopsSendingIntoAnOutage(t *testing.T) {
	w, c := load(t)
	x := small(w)
	sends := map[string]int{}
	for _, name := range []string{"platform", "minus_breaker"} {
		d := design(t, c, name)
		d.RetryBudget = 0 // isolate the breaker: nothing else stops the retries
		e := dispatch.New(&x, d, c.Policy, 3)
		be := backend.New(&x, "none", 3)
		be.AddFault(workload.Fault{Model: "text-llm", StartMin: 0, Minutes: 2, LatencyX: 1, Error: 1, CapacityX: 1})
		dr := &driver{e: e, be: be}
		for k := 0; k < 60; k++ { // a statement a second keeps arriving during the outage
			e.Arrive(float64(k), stmt(&x, k, 400, nil))
			dr.run(float64(k), float64(k+1))
		}
		sends[name] = e.Stats.Sends
	}
	if sends["platform"]*3 > sends["minus_breaker"] {
		t.Fatalf("during a full outage the breaker should cut sends to a third or less: %v", sends)
	}
}

func TestQuoteCoversTheCostOfAHealthyRun(t *testing.T) {
	w, c := load(t)
	x := small(w)
	e := dispatch.New(&x, design(t, c, "platform"), c.Policy, 1)
	st := e.Arrive(0, stmt(&x, 1, 2000, nil))
	drive(e, backend.New(&x, "none", 1), 0, 600)
	if !st.Done || st.Spent > st.QuoteHi || st.Spent < 0.5*st.QuoteEst {
		t.Fatalf("spent %.5f, quote %.5f (upper %.5f)", st.Spent, st.QuoteEst, st.QuoteHi)
	}
}

func TestRepeatedValuesAreAnsweredFromCache(t *testing.T) {
	w, c := load(t)
	x := small(w)
	e := dispatch.New(&x, design(t, c, "platform"), c.Policy, 1)
	first := e.Arrive(0, stmt(&x, 1, 500, nil))
	drive(e, backend.New(&x, "none", 1), 0, 300)
	again := stmt(&x, 1, 500, nil)
	again.ID = 2
	st := e.Arrive(300, again)
	drive(e, backend.New(&x, "none", 1), 300, 600)
	if !st.Done || !st.Success || st.End-st.Start > 1 {
		t.Fatalf("a statement answered entirely from cache must finish at once: done %v success %v after %.1fs", st.Done, st.Success, st.End-st.Start)
	}
	if !first.Done || st.Cached != 500 || st.Spent != 0 {
		t.Fatalf("the same values from the same account should cost nothing the second time: cached %d spent %.5f", st.Cached, st.Spent)
	}
}
