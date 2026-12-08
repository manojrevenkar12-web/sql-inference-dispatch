// Package dispatch turns AI-function calls inside SQL statements into batches for model endpoints.
//
// The engine is a state machine with time passed in: Pump(now) decides what to send, Complete(now, ...) takes the
// result. It never reads a clock, sleeps or starts goroutines, so the same code runs in the discrete-event
// simulator (virtual time, reproducible) and in the HTTP service (wall-clock time).
//
// What it does for the platform design: pulls rows from the scan only as fast as they can be served (backpressure),
// batches them by rows and tokens, shares endpoint capacity fairly between accounts, finds each endpoint's safe
// concurrency (AIMD), retries with backoff inside a budget, opens a circuit breaker on a failing endpoint, hedges
// stragglers inside a budget, reuses answers for repeated values, quotes a statement's cost before it runs and
// keeps retries inside the quote, and fails a row (NULL with a reason) instead of the whole statement.
package dispatch

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/backend"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

type Design struct {
	Name             string  `json:"-"`
	BatchRows        int     `json:"batch_rows"`
	BatchTokens      int     `json:"batch_tokens"`
	MaxWaitS         float64 `json:"max_wait_s"`
	Concurrency      int     `json:"concurrency"`
	Adaptive         bool    `json:"adaptive"`
	Retries          int     `json:"retries"`
	Backoff          bool    `json:"backoff"`
	RetryBudget      float64 `json:"retry_budget"`
	Breaker          bool    `json:"breaker"`
	Hedge            bool    `json:"hedge"`
	Fair             bool    `json:"fair"`
	Cache            bool    `json:"cache"`
	BackpressureRows int     `json:"backpressure_rows"`
	RowErrors        bool    `json:"row_errors"`
	Quote            bool    `json:"quote"`
	TimeoutS         float64 `json:"timeout_s"`
}

type Policy struct {
	RowErrorTolerance  float64 `json:"row_error_tolerance"`
	BreakerWindow      int     `json:"breaker_window"`
	BreakerErrorRate   float64 `json:"breaker_error_rate"`
	BreakerCooldownS   float64 `json:"breaker_cooldown_s"`
	HedgeBudget        float64 `json:"hedge_budget"`
	HedgeAfterQuantile float64 `json:"hedge_after_quantile"`
	QuoteSampleRows    int     `json:"quote_sample_rows"`
	QuoteOverhead      float64 `json:"quote_overhead"`
	AIMDDecrease       float64 `json:"aimd_decrease"`
	AIMDMin            float64 `json:"aimd_min"`
	AIMDStart          float64 `json:"aimd_start"`
}

type Config struct {
	Designs   map[string]json.RawMessage            `json:"designs"`
	Ablations map[string]map[string]json.RawMessage `json:"ablations"`
	Policy    Policy                                `json:"policy"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// Names lists the designs and ablations in a fixed order.
func (c *Config) Names() []string {
	var base, abl []string
	for k := range c.Designs {
		base = append(base, k)
	}
	for k := range c.Ablations {
		abl = append(abl, k)
	}
	sort.Strings(base)
	sort.Strings(abl)
	return append(base, abl...)
}

// Design resolves a design or an ablation (the platform with some settings overridden).
func (c *Config) Design(name string) (Design, error) {
	var d Design
	if raw, ok := c.Designs[name]; ok {
		if err := json.Unmarshal(raw, &d); err != nil {
			return d, err
		}
		d.Name = name
		return d, nil
	}
	over, ok := c.Ablations[name]
	if !ok {
		return d, fmt.Errorf("unknown design %q", name)
	}
	if err := json.Unmarshal(c.Designs["platform"], &d); err != nil {
		return d, err
	}
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(c.Designs["platform"], &m)
	for k, v := range over {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	if err := json.Unmarshal(b, &d); err != nil {
		return d, err
	}
	d.Name = name
	return d, nil
}

// ------------------------------------------------------------------------------------------- state

type Item struct {
	Row     int
	Attempt int
	ReadyAt float64
	Since   float64
}

type Batch struct {
	ID       uint64
	Stmt     *Stmt
	Lane     *Lane
	Items    []Item
	Rows     []workload.Row
	SentAt   float64
	TimeoutS float64
	Hedge    bool
	Twin     *Batch
	Done     bool
	Probe    bool
}

type Stmt struct {
	S        *workload.Statement
	Lane     *Lane
	Start    float64
	Deadline float64
	cursor   int
	ready    []Item
	delayed  []Item
	inflight int

	OK, Failed, Cached int
	Reasons            map[string]int
	Spent              float64
	served             float64
	infraFailed        int
	QuoteEst, QuoteHi  float64
	End                float64
	Done, Success      bool
	Error              string
	inflightB          map[uint64]*Batch
}

func (s *Stmt) Queued() int { return len(s.ready) + len(s.delayed) }

type Lane struct {
	Model    workload.Model
	Inflight int
	Limit    float64
	results  []bool
	ri       int
	filled   int
	open     bool
	openTill float64
	cooldown float64
	probing  bool
	lat      []float64
	li       int
	lastDrop float64
	slow     bool
	ratio    float64 // smoothed latency over the endpoint's idle latency for the same work
	Sent     int
	SentRows int
	Retried  int
	Hedged   int
	batches  map[uint64]*Batch
}

func (l *Lane) quantile(q float64) float64 {
	if len(l.lat) == 0 {
		return 2.0
	}
	c := append([]float64(nil), l.lat...)
	sort.Float64s(c)
	return c[int(math.Min(float64(len(c)-1), q*float64(len(c))))]
}

type Stats struct {
	Sends       int     `json:"sends"`
	Retries     int     `json:"retries"`
	Hedges      int     `json:"hedges"`
	RateLimited int     `json:"rate_limited"`
	Unavailable int     `json:"unavailable"`
	TimedOut    int     `json:"timed_out"`
	Credits     float64 `json:"credits"`
	PeakQueued  int     `json:"peak_queued_rows"`
	CacheHits   int     `json:"cache_hits"`
	BreakerOpen int     `json:"breaker_opens"`
	OKPerMinute []int   `json:"ok_rows_per_minute"`
}

func (s *Stats) okAt(now float64, n int) {
	m := int(now / 60)
	for len(s.OKPerMinute) <= m {
		s.OKPerMinute = append(s.OKPerMinute, 0)
	}
	s.OKPerMinute[m] += n
}

type Engine struct {
	D        Design
	P        Policy
	W        *workload.World
	Lanes    map[string]*Lane
	laneKeys []string
	active   []*Stmt
	Finished []*Stmt
	cache    map[uint64]bool
	service  map[int]float64 // per-account tokens served, decayed
	lastDec  float64
	nextID   uint64
	seed     uint64
	Stats    Stats
	// OnRow, if set, is told the outcome of every row (reason is empty for a success)
	OnRow func(st *Stmt, row int, reason string)
}

func New(w *workload.World, d Design, p Policy, seed uint64) *Engine {
	e := &Engine{D: d, P: p, W: w, Lanes: map[string]*Lane{}, cache: map[uint64]bool{}, service: map[int]float64{}, seed: seed}
	for _, m := range w.Models {
		e.Lanes[m.Name] = &Lane{Model: m, Limit: p.AIMDStart, slow: true, cooldown: p.BreakerCooldownS, results: make([]bool, p.BreakerWindow), batches: map[uint64]*Batch{}}
		e.laneKeys = append(e.laneKeys, m.Name)
	}
	sort.Strings(e.laneKeys)
	return e
}

func (e *Engine) Active() int { return len(e.active) }

// ------------------------------------------------------------------------------------------- arrival and quote

// Quote estimates a statement's compute cost before it runs, from an evenly spaced sample of its rows.
func Quote(s *workload.Statement, m workload.Model, sample int, overhead float64) (est, hi float64) {
	k := sample
	if s.Rows < k {
		k = s.Rows
	}
	var sum, sq float64
	for j := 0; j < k; j++ {
		r := s.Row(j * s.Rows / k)
		c := backend.Credits(m, r.TokensIn, r.TokensOut)
		sum += c
		sq += c * c
	}
	mean := sum / float64(k)
	sd := math.Sqrt(math.Max(0, sq/float64(k)-mean*mean))
	est = mean * float64(s.Rows)
	half := 1.96 * sd / math.Sqrt(float64(k)) * float64(s.Rows)
	if k == s.Rows {
		half = 0
	}
	return est, (est + half) * (1 + overhead)
}

func (e *Engine) Arrive(now float64, s *workload.Statement) *Stmt {
	lane := e.Lanes[s.Model]
	st := &Stmt{S: s, Lane: lane, Start: now, Deadline: now + s.DeadlineS, Reasons: map[string]int{}, inflightB: map[uint64]*Batch{}}
	st.QuoteEst, st.QuoteHi = Quote(s, lane.Model, e.P.QuoteSampleRows, e.P.QuoteOverhead)
	e.active = append(e.active, st)
	return st
}

// ------------------------------------------------------------------------------------------- pump

func (e *Engine) limit(l *Lane) int {
	if e.D.Adaptive {
		return int(l.Limit)
	}
	if e.D.Concurrency > 0 {
		return e.D.Concurrency
	}
	return math.MaxInt32
}

func (e *Engine) timeout(l *Lane) float64 {
	if e.D.TimeoutS > 0 {
		return e.D.TimeoutS
	}
	return math.Min(120, math.Max(8, 6*l.quantile(0.95)))
}

func (e *Engine) scan(now float64, st *Stmt) {
	// retries whose backoff has passed become ready
	if len(st.delayed) > 0 {
		keep := st.delayed[:0]
		for _, it := range st.delayed {
			if it.ReadyAt <= now {
				st.ready = append(st.ready, it)
			} else {
				keep = append(keep, it)
			}
		}
		st.delayed = keep
	}
	avail := int(math.Min(float64(st.S.Rows), math.Floor((now-st.Start)*e.W.ScanRowsPerS)+1))
	for st.cursor < avail {
		if e.D.BackpressureRows > 0 && st.Queued()+st.inflight >= e.D.BackpressureRows {
			break
		}
		r := st.S.Row(st.cursor)
		if e.D.Cache && e.cache[st.S.CacheKey(r)] {
			st.OK++
			st.Cached++
			e.Stats.okAt(now, 1)
			if e.OnRow != nil {
				e.OnRow(st, st.cursor, "")
			}
			e.Stats.CacheHits++
		} else {
			st.ready = append(st.ready, Item{Row: st.cursor, ReadyAt: now, Since: now})
		}
		st.cursor++
	}
	// a statement whose last rows all came from the cache has nothing in flight to finish it
	e.finish(now, st)
}

func (e *Engine) readyToSend(now float64, st *Stmt) bool {
	n := len(st.ready)
	if n == 0 || st.Done {
		return false
	}
	if n >= e.D.BatchRows {
		return true
	}
	if e.D.BatchTokens > 0 {
		tok := 0
		for _, it := range st.ready {
			tok += st.S.Row(it.Row).TokensIn
			if tok >= e.D.BatchTokens {
				return true
			}
		}
	}
	if now-st.ready[0].Since >= e.D.MaxWaitS {
		return true
	}
	return st.cursor >= st.S.Rows // nothing more will come from the scan
}

func (e *Engine) form(now float64, st *Stmt, l *Lane) *Batch {
	e.nextID++
	b := &Batch{ID: workload.Hash(e.seed, uint64(st.S.ID), e.nextID), Stmt: st, Lane: l, SentAt: now, TimeoutS: e.timeout(l)}
	tok := 0
	k := 0
	for k < len(st.ready) && len(b.Items) < e.D.BatchRows {
		it := st.ready[k]
		r := st.S.Row(it.Row)
		if e.D.BatchTokens > 0 && len(b.Items) > 0 && tok+r.TokensIn > e.D.BatchTokens {
			break
		}
		tok += r.TokensIn
		b.Items = append(b.Items, it)
		b.Rows = append(b.Rows, r)
		k++
	}
	st.ready = st.ready[k:]
	st.inflight += len(b.Items)
	return b
}

func (e *Engine) pick(now float64, l *Lane) *Stmt {
	var best *Stmt
	bestScore := math.Inf(1)
	for _, st := range e.active {
		if st.Lane != l || !e.readyToSend(now, st) {
			continue
		}
		score := float64(st.S.ID)
		if e.D.Fair {
			// processor sharing between statements: the one served least recently goes next, so a 200-row
			// statement is not stuck behind a 200,000-row one; ties go to the older statement
			score = st.served*1e6 + float64(st.S.ID)
		}
		if score < bestScore {
			best, bestScore = st, score
		}
	}
	return best
}

// Pump advances time to now: pulls rows, expires statements past their deadline, and returns the batches to send.
func (e *Engine) Pump(now float64) []*Batch {
	// decay fair-share service with a 60 s half-life
	if dt := now - e.lastDec; dt > 0 {
		f := math.Pow(0.5, dt/60)
		for k := range e.service {
			e.service[k] *= f
		}
		for _, st := range e.active {
			st.served *= f
		}
		e.lastDec = now
	}
	queued := 0
	for _, st := range e.active {
		if now >= st.Deadline && !st.Done {
			e.expire(now, st)
			continue
		}
		e.scan(now, st)
		queued += st.Queued()
	}
	if queued > e.Stats.PeakQueued {
		e.Stats.PeakQueued = queued
	}
	var out []*Batch
	for _, key := range e.laneKeys {
		l := e.Lanes[key]
		probe := false
		if e.D.Breaker && l.open {
			if now < l.openTill || l.probing {
				continue
			}
			probe = true
		}
		if !e.D.Fair {
			// first come, first served: drain statements in arrival order
			for _, st := range e.active {
				if st.Lane != l {
					continue
				}
				for l.Inflight < e.limit(l) && e.readyToSend(now, st) {
					b := e.form(now, st, l)
					out = append(out, e.launch(b, probe))
					if probe {
						break
					}
				}
				if probe && l.probing {
					break
				}
			}
		} else {
			for l.Inflight < e.limit(l) {
				st := e.pick(now, l)
				if st == nil {
					break
				}
				b := e.form(now, st, l)
				tok := 0
				for _, r := range b.Rows {
					tok += r.TokensIn
				}
				e.service[st.S.Account] += float64(tok)
				st.served += float64(tok)
				out = append(out, e.launch(b, probe))
				if probe {
					break
				}
			}
		}
		if e.D.Hedge && !l.open {
			out = append(out, e.hedges(now, l)...)
		}
	}
	e.reap()
	return out
}

func (e *Engine) launch(b *Batch, probe bool) *Batch {
	l := b.Lane
	l.Inflight++
	l.Sent++
	l.SentRows += len(b.Items)
	e.Stats.Sends++
	b.Probe = probe
	if probe {
		l.probing = true
	}
	l.batches[b.ID] = b
	b.Stmt.inflightB[b.ID] = b
	return b
}

func (e *Engine) hedges(now float64, l *Lane) []*Batch {
	after := math.Max(0.5, l.quantile(e.P.HedgeAfterQuantile))
	var out []*Batch
	ids := make([]uint64, 0, len(l.batches))
	for id := range l.batches {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		b := l.batches[id]
		if b.Hedge || b.Twin != nil || b.Done || now-b.SentAt < after {
			continue
		}
		if l.Inflight >= e.limit(l) || float64(l.Hedged) >= e.P.HedgeBudget*float64(l.Sent) {
			break
		}
		if e.D.Quote && b.Stmt.Spent > b.Stmt.QuoteHi*0.9 {
			continue
		}
		e.nextID++
		t := &Batch{ID: workload.Hash(e.seed, b.ID, e.nextID, 77), Stmt: b.Stmt, Lane: l, Items: b.Items, Rows: b.Rows, SentAt: now, TimeoutS: b.TimeoutS, Hedge: true, Twin: b}
		b.Twin = t
		l.Hedged++
		e.Stats.Hedges++
		l.Inflight++
		e.Stats.Sends++
		l.batches[t.ID] = t
		out = append(out, t)
	}
	return out
}

// ------------------------------------------------------------------------------------------- completion

func (e *Engine) record(l *Lane, ok bool) {
	if !e.D.Breaker {
		return
	}
	l.results[l.ri] = ok
	l.ri = (l.ri + 1) % len(l.results)
	if l.filled < len(l.results) {
		l.filled++
	}
}

func (e *Engine) errRate(l *Lane) float64 {
	if l.filled == 0 {
		return 0
	}
	bad := 0
	for i := 0; i < l.filled; i++ {
		if !l.results[i] {
			bad++
		}
	}
	return float64(bad) / float64(l.filled)
}

// Complete takes the outcome of a batch the caller sent.
func (e *Engine) Complete(now float64, b *Batch, out backend.Outcome) {
	l := b.Lane
	l.Inflight--
	delete(l.batches, b.ID)
	st := b.Stmt
	if out.Billed {
		c := backend.Credits(l.Model, out.TokensIn, out.TokensOut)
		st.Spent += c
		e.Stats.Credits += c
	}
	switch out.Kind {
	case backend.RateLimited:
		e.Stats.RateLimited++
	case backend.Unavailable:
		e.Stats.Unavailable++
	case backend.TimedOut:
		e.Stats.TimedOut++
	}
	ok := out.Kind == backend.OK
	if b.Probe {
		l.probing = false
		if ok {
			l.open = false
			l.filled, l.ri = 0, 0
			l.cooldown = e.P.BreakerCooldownS
		} else {
			l.openTill = now + l.cooldown
			l.cooldown = math.Min(60, l.cooldown*2)
		}
	}
	if b.Done {
		return // the twin of a hedged batch already answered
	}
	if b.Twin != nil && b.Twin.Done {
		return
	}
	if !ok && b.Twin != nil && !b.Twin.Done {
		// the other copy is still running; let it answer
		b.Done = true
		delete(st.inflightB, b.ID)
		return
	}
	b.Done = true
	if b.Twin != nil {
		b.Twin.Done = true
		delete(st.inflightB, b.Twin.ID)
	}
	delete(st.inflightB, b.ID)
	if st.Done {
		return
	}
	st.inflight -= len(b.Items)
	e.record(l, ok)
	if ok {
		if len(l.lat) < 256 {
			l.lat = append(l.lat, out.LatencyS)
		} else {
			l.lat[l.li] = out.LatencyS
			l.li = (l.li + 1) % 256
		}
		if e.D.Adaptive {
			// congestion shows up as latency well above what the endpoint takes for this much work when idle;
			// smoothing keeps one straggler from looking like a queue
			r := out.LatencyS / nominal(l.Model, b.Rows)
			if l.ratio == 0 {
				l.ratio = r
			}
			l.ratio = 0.9*l.ratio + 0.1*r
			if l.ratio > 2.5 && now-l.lastDrop > out.LatencyS {
				l.Limit = math.Max(e.P.AIMDMin, l.Limit*e.P.AIMDDecrease)
				l.lastDrop = now
				l.slow = false
			} else if l.slow {
				l.Limit = math.Min(1024, l.Limit+1)
			} else {
				l.Limit = math.Min(1024, l.Limit+1/l.Limit)
			}
		}
		for i, it := range b.Items {
			if out.BadRows[i] {
				e.fail(now, st, it, "bad_input")
			} else {
				st.OK++
				e.Stats.okAt(now, 1)
				if e.D.Cache {
					e.cache[st.S.CacheKey(b.Rows[i])] = true
				}
				if e.OnRow != nil {
					e.OnRow(st, it.Row, "")
				}
			}
			if st.Done {
				break
			}
		}
	} else {
		if e.D.Adaptive && (out.Kind == backend.RateLimited || out.Kind == backend.TimedOut) && now-l.lastDrop > math.Max(0.2, l.quantile(0.5)) {
			l.Limit = math.Max(e.P.AIMDMin, l.Limit*e.P.AIMDDecrease)
			l.lastDrop = now
			l.slow = false
		}
		if e.D.Breaker && !l.open && l.filled >= len(l.results)/2 && e.errRate(l) >= e.P.BreakerErrorRate {
			l.open = true
			l.openTill = now + l.cooldown
			e.Stats.BreakerOpen++
		}
		for _, it := range b.Items {
			e.retry(now, st, l, it, out.Kind.String())
			if st.Done {
				break
			}
		}
	}
	e.finish(now, st)
}

// nominal is how long the endpoint takes for these rows when it is idle, from its published profile.
func nominal(m workload.Model, rows []workload.Row) float64 {
	tin, maxOut := 0, 0
	for _, r := range rows {
		tin += r.TokensIn
		if r.TokensOut > maxOut {
			maxOut = r.TokensOut
		}
	}
	return (m.BaseMs + m.PrefillMsPerKtok*float64(tin)/1000 + m.DecodeMsPerTok*float64(maxOut)) / 1000
}

func (e *Engine) retry(now float64, st *Stmt, l *Lane, it Item, reason string) {
	if it.Attempt+1 > e.D.Retries {
		e.fail(now, st, it, reason)
		return
	}
	if e.D.RetryBudget > 0 && float64(l.Retried) > e.D.RetryBudget*float64(l.SentRows)+1000 {
		e.fail(now, st, it, "retry_budget")
		return
	}
	if e.D.Quote && st.Spent > st.QuoteHi {
		e.fail(now, st, it, "cost_quote")
		return
	}
	l.Retried++
	e.Stats.Retries++
	it.Attempt++
	if e.D.Backoff {
		u := workload.U(e.seed, uint64(st.S.ID), uint64(it.Row), uint64(it.Attempt))
		it.ReadyAt = now + 0.25*math.Pow(2, float64(it.Attempt-1))*(0.5+u)
		st.delayed = append(st.delayed, it)
	} else {
		it.ReadyAt = now
		st.ready = append(st.ready, it)
	}
}

func (e *Engine) fail(now float64, st *Stmt, it Item, reason string) {
	st.Failed++
	st.Reasons[reason]++
	if e.OnRow != nil {
		e.OnRow(st, it.Row, reason)
	}
	if !e.D.RowErrors {
		e.close(now, st, false, "row failed: "+reason)
		return
	}
	if reason != "bad_input" {
		st.infraFailed++
	}
	// a corrupt input is the data's problem: that row is NULL with its reason and the statement carries on;
	// failures of the platform or the models count against the statement's tolerance
	if float64(st.infraFailed) > e.P.RowErrorTolerance*float64(st.S.Rows)+0.5 {
		e.close(now, st, false, fmt.Sprintf("more than %.0f%% of rows failed; most common: %s", e.P.RowErrorTolerance*100, topReason(st.Reasons)))
	}
}

func topReason(m map[string]int) string {
	best, n := "", -1
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if m[k] > n {
			best, n = k, m[k]
		}
	}
	return best
}

func (e *Engine) expire(now float64, st *Stmt) {
	left := st.S.Rows - st.OK - st.Failed
	if e.D.RowErrors && float64(st.infraFailed+left) <= e.P.RowErrorTolerance*float64(st.S.Rows)+0.5 {
		st.Failed += left
		st.Reasons["deadline"] += left
		e.close(now, st, true, "")
		return
	}
	st.Reasons["deadline"] += left
	e.close(now, st, false, "deadline passed")
}

func (e *Engine) finish(now float64, st *Stmt) {
	if st.Done || st.OK+st.Failed < st.S.Rows {
		return
	}
	e.close(now, st, !e.D.RowErrors && st.Failed == 0 || e.D.RowErrors && float64(st.infraFailed) <= e.P.RowErrorTolerance*float64(st.S.Rows)+0.5, "")
}

func (e *Engine) close(now float64, st *Stmt, ok bool, msg string) {
	if st.Done {
		return
	}
	st.Done, st.Success, st.End, st.Error = true, ok, now, msg
	st.ready, st.delayed = nil, nil
	// batches still in flight for this statement keep their slots until they return; their answers are dropped
}

func (e *Engine) reap() {
	keep := e.active[:0]
	for _, st := range e.active {
		if st.Done {
			e.Finished = append(e.Finished, st)
		} else {
			keep = append(keep, st)
		}
	}
	e.active = keep
}
