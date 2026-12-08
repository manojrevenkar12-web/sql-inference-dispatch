// Package lab runs the study: every design on every world of a split, the quality gate, the claims check and the
// one locked held-out run. Results are written to results/ and the README is generated from them.
package lab

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/dispatch"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/gate"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/sim"
	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

type LabConfig struct {
	Seeds     map[string][]uint64 `json:"seeds"`
	Bootstrap int                 `json:"bootstrap"`
	Gate      gate.Config         `json:"gate"`
}

type Paths struct{ Root string }

func (p Paths) f(parts ...string) string { return filepath.Join(append([]string{p.Root}, parts...)...) }

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func Hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:16]
}

// ---------------------------------------------------------------------------------------------- summary

type Pair [2]int // successes, total

type DesignSummary struct {
	Statements       int                `json:"statements"`
	Succeeded        int                `json:"succeeded"`
	SuccessRate      float64            `json:"success_rate"`
	BySize           map[string]Pair    `json:"by_size"`
	ByInput          map[string]Pair    `json:"by_input"`
	SmallP50         float64            `json:"small_p50_s"`
	SmallP99         float64            `json:"small_p99_s"`
	SmallWithin30s   float64            `json:"small_answered_within_30s"`
	MediumWithin10m  float64            `json:"medium_answered_within_10m"`
	MediumP50        float64            `json:"medium_p50_s"`
	LargeP50         float64            `json:"large_p50_s"`
	RowsOK           int                `json:"rows_ok"`
	RowsFailed       int                `json:"rows_failed"`
	RowsUnserved     int                `json:"rows_unserved"`
	Credits          float64            `json:"credits"`
	CreditsPerKOK    float64            `json:"credits_per_1k_ok_rows"`
	WithinQuote      float64            `json:"within_quote_share"`
	OverQuote        int                `json:"over_quote"`
	Sends            int                `json:"sends"`
	Retries          int                `json:"retries"`
	Hedges           int                `json:"hedges"`
	RateLimited      int                `json:"rate_limited"`
	TimedOut         int                `json:"timed_out"`
	PeakQueued       int                `json:"peak_queued_rows"`
	CacheHits        int                `json:"cache_hits"`
	BreakerOpens     int                `json:"breaker_opens"`
	FailureReasons   map[string]int     `json:"failure_reasons"`
	OKPerMinuteWorld []int              `json:"ok_rows_per_minute_first_world"`
	Errors           map[string]int     `json:"statement_errors"`
	Extra            map[string]float64 `json:"extra,omitempty"`
}

func quantile(x []float64, q float64) float64 {
	if len(x) == 0 {
		return -1
	}
	c := append([]float64(nil), x...)
	sort.Float64s(c)
	return c[int(math.Min(float64(len(c)-1), math.Floor(q*float64(len(c)))))]
}

func summarise(results []sim.Result) DesignSummary {
	s := DesignSummary{BySize: map[string]Pair{}, ByInput: map[string]Pair{}, FailureReasons: map[string]int{}, Errors: map[string]int{}}
	var small, medium, large []float64
	within, quoted := 0, 0
	nSmall, fastSmall, nMed, fastMed := 0, 0, 0, 0
	for wi, r := range results {
		if wi == 0 {
			s.OKPerMinuteWorld = r.Stats.OKPerMinute
		}
		s.Sends += r.Stats.Sends
		s.Retries += r.Stats.Retries
		s.Hedges += r.Stats.Hedges
		s.RateLimited += r.Stats.RateLimited
		s.TimedOut += r.Stats.TimedOut
		s.CacheHits += r.Stats.CacheHits
		s.BreakerOpens += r.Stats.BreakerOpen
		if r.Stats.PeakQueued > s.PeakQueued {
			s.PeakQueued = r.Stats.PeakQueued
		}
		for _, st := range r.Statements {
			s.Statements++
			p := s.BySize[st.Size]
			q := s.ByInput[st.Input]
			p[1]++
			q[1]++
			if st.Success {
				s.Succeeded++
				p[0]++
				q[0]++
			} else {
				e := st.Error
				if strings.HasPrefix(e, "more than") {
					e = "too many rows failed"
				}
				if strings.HasPrefix(e, "row failed") {
					e = "a row failed (strict)"
				}
				s.Errors[e]++
			}
			s.BySize[st.Size] = p
			s.ByInput[st.Input] = q
			// latency is measured on statements that succeeded; a fast failure is not a fast answer
			switch st.Size {
			case "small":
				nSmall++
				if st.Success {
					small = append(small, st.Seconds)
					if st.Seconds <= 30 {
						fastSmall++
					}
				}
			case "medium":
				nMed++
				if st.Success {
					medium = append(medium, st.Seconds)
					if st.Seconds <= 600 {
						fastMed++
					}
				}
			case "large":
				if st.Success {
					large = append(large, st.Seconds)
				}
			}
			s.RowsOK += st.OK
			s.RowsFailed += st.Failed
			s.RowsUnserved += st.Rows - st.OK - st.Failed
			for k, v := range st.Reasons {
				s.FailureReasons[k] += v
			}
			s.Credits += st.Credits
			if !st.Unfinised {
				quoted++
				if st.Credits <= st.QuoteHi+1e-9 {
					within++
				} else {
					s.OverQuote++
				}
			}
		}
	}
	s.SuccessRate = float64(s.Succeeded) / float64(s.Statements)
	s.SmallP50, s.SmallP99 = quantile(small, 0.5), quantile(small, 0.99)
	s.SmallWithin30s = float64(fastSmall) / math.Max(1, float64(nSmall))
	s.MediumWithin10m = float64(fastMed) / math.Max(1, float64(nMed))
	s.MediumP50, s.LargeP50 = quantile(medium, 0.5), quantile(large, 0.5)
	s.CreditsPerKOK = s.Credits / math.Max(1, float64(s.RowsOK)) * 1000
	s.WithinQuote = float64(within) / math.Max(1, float64(quoted))
	s.Credits = math.Round(s.Credits*1000) / 1000
	return s
}

// pairedSuccessDiff bootstraps the difference in success rate between two designs on the same statements.
func pairedSuccessDiff(a, b []sim.Result, n int, seed uint64) [3]float64 {
	var d []float64
	for w := range a {
		for i := range a[w].Statements {
			x, y := 0.0, 0.0
			if a[w].Statements[i].Success {
				x = 1
			}
			if b[w].Statements[i].Success {
				y = 1
			}
			d = append(d, y-x)
		}
	}
	mean := 0.0
	for _, v := range d {
		mean += v
	}
	mean /= float64(len(d))
	r := workload.NewRNG(seed)
	var bs []float64
	for k := 0; k < n; k++ {
		s := 0.0
		for range d {
			s += d[r.Intn(len(d))]
		}
		bs = append(bs, s/float64(len(d)))
	}
	sort.Float64s(bs)
	return [3]float64{mean, bs[int(0.025*float64(n))], bs[int(0.975*float64(n))]}
}

type Summary struct {
	Split      string                   `json:"split"`
	Seeds      []uint64                 `json:"seeds"`
	Statements int                      `json:"statements"`
	Rows       int                      `json:"rows"`
	Designs    map[string]DesignSummary `json:"designs"`
	VsStatic   [3]float64               `json:"success_gain_vs_static_batch"`
	VsNaive    [3]float64               `json:"success_gain_vs_naive"`
	Gate       []gate.Summary           `json:"gate"`
	GateTotals map[string]int           `json:"gate_totals"`
	Derived    map[string]float64       `json:"derived"`
}

type Output struct {
	Split   string  `json:"split"`
	Summary Summary `json:"summary"`
	Hash    string  `json:"hash"`
}

// Study runs every design on every world of a split.
func Study(p Paths, split string) (*Output, error) {
	w0, err := workload.Load(p.f("configs", "world.json"))
	if err != nil {
		return nil, err
	}
	dc, err := dispatch.LoadConfig(p.f("configs", "designs.json"))
	if err != nil {
		return nil, err
	}
	var lc LabConfig
	if err := readJSON(p.f("configs", "lab.json"), &lc); err != nil {
		return nil, err
	}
	w := w0.ForSplit(split)
	seeds := lc.Seeds[split]
	names := dc.Names()
	type job struct {
		name string
		wi   int
	}
	res := map[string][]sim.Result{}
	for _, n := range names {
		res[n] = make([]sim.Result, len(seeds))
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for k := 0; k < runtime.NumCPU(); k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				d, err := dc.Design(j.name)
				if err != nil {
					mu.Lock()
					firstErr = err
					mu.Unlock()
					continue
				}
				r := sim.Run(&w, split, seeds[j.wi], d, dc.Policy)
				mu.Lock()
				res[j.name][j.wi] = r
				mu.Unlock()
			}
		}()
	}
	for _, n := range names {
		for wi := range seeds {
			jobs <- job{n, wi}
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	s := Summary{Split: split, Seeds: seeds, Designs: map[string]DesignSummary{}, GateTotals: map[string]int{}, Derived: map[string]float64{}}
	for _, n := range names {
		s.Designs[n] = summarise(res[n])
	}
	for _, r := range res["platform"] {
		s.Statements += len(r.Statements)
		for _, st := range r.Statements {
			s.Rows += st.Rows
		}
	}
	s.VsStatic = pairedSuccessDiff(res["static_batch"], res["platform"], lc.Bootstrap, 11)
	s.VsNaive = pairedSuccessDiff(res["naive"], res["platform"], lc.Bootstrap, 12)
	strata := gate.Strata(&w)
	for _, seed := range seeds {
		g := gate.Evaluate(strata, lc.Gate, workload.Hash(seed, 0x6a7e))
		s.Gate = append(s.Gate, g)
		s.GateTotals["candidates"] += g.Candidates
		s.GateTotals["bad"] += g.Bad
		s.GateTotals["bad_shipped_no_gate"] += g.BadShippedNone
		s.GateTotals["bad_shipped_pooled"] += g.BadShippedPooled
		s.GateTotals["bad_shipped_stratified"] += g.BadShippedStrat
		s.GateTotals["good_blocked_pooled"] += g.GoodBlockedPool
		s.GateTotals["good_blocked_stratified"] += g.GoodBlockedStrat
	}
	pl, sb, nv := s.Designs["platform"], s.Designs["static_batch"], s.Designs["naive"]
	s.Derived["small_within_30s_gain_vs_static"] = pl.SmallWithin30s - sb.SmallWithin30s
	s.Derived["naive_over_platform_sends"] = float64(nv.Sends) / math.Max(1, float64(pl.Sends))
	s.Derived["breaker_retry_ratio"] = float64(pl.Retries) / math.Max(1, float64(s.Designs["minus_breaker"].Retries))
	s.Derived["platform_rate_limited_share"] = float64(pl.RateLimited) / math.Max(1, float64(pl.Sends))
	s.Derived["credits_ratio_platform_over_static"] = pl.CreditsPerKOK / math.Max(1e-9, sb.CreditsPerKOK)
	s.Derived["peak_queue_ratio_unbounded_over_platform"] = float64(s.Designs["minus_backpressure"].PeakQueued) / math.Max(1, float64(pl.PeakQueued))
	s.Derived["sends_per_1k_rows_naive"] = float64(nv.Sends) / float64(s.Rows) * 1000
	s.Derived["sends_per_1k_rows_platform"] = float64(pl.Sends) / float64(s.Rows) * 1000
	s.Derived["gate_catch_rate_stratified"] = 1 - float64(s.GateTotals["bad_shipped_stratified"])/math.Max(1, float64(s.GateTotals["bad"]))
	s.Derived["gate_catch_rate_pooled"] = 1 - float64(s.GateTotals["bad_shipped_pooled"])/math.Max(1, float64(s.GateTotals["bad"]))
	s.Derived["cache_credit_saving"] = 1 - pl.Credits/math.Max(1e-9, s.Designs["minus_cache"].Credits)
	s.Derived["fair_share_success_gain"] = pl.SuccessRate - s.Designs["minus_fair_share"].SuccessRate
	out := &Output{Split: split, Summary: s}
	out.Hash = Hash(s)
	return out, nil
}

func Dev(p Paths) (*Output, error) {
	out, err := Study(p, "dev")
	if err != nil {
		return nil, err
	}
	return out, writeJSON(p.f("results", "dev.json"), out)
}

// ---------------------------------------------------------------------------------------------- claims

type Claim struct {
	ID       string   `json:"id"`
	Text     string   `json:"text"`
	Metric   string   `json:"metric"`
	Op       string   `json:"op"`
	Value    float64  `json:"value"`
	Observed *float64 `json:"observed,omitempty"`
	Held     bool     `json:"held"`
}

type Claims struct {
	Written string  `json:"written"`
	Note    string  `json:"note"`
	Claims  []Claim `json:"claims"`
}

// Lookup reads a dotted path (designs.platform.success_rate) from the summary.
func Lookup(s Summary, path string) (float64, error) {
	b, _ := json.Marshal(s)
	var m any
	_ = json.Unmarshal(b, &m)
	for _, part := range strings.Split(path, ".") {
		switch x := m.(type) {
		case map[string]any:
			v, ok := x[part]
			if !ok {
				return 0, fmt.Errorf("no %q in %s", part, path)
			}
			m = v
		case []any:
			var i int
			if _, err := fmt.Sscanf(part, "%d", &i); err != nil || i >= len(x) {
				return 0, fmt.Errorf("bad index %q in %s", part, path)
			}
			m = x[i]
		default:
			return 0, fmt.Errorf("cannot descend into %s", path)
		}
	}
	switch v := m.(type) {
	case float64:
		return v, nil
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%s is not a number", path)
}

func Check(s Summary, cs []Claim) []Claim {
	out := make([]Claim, len(cs))
	for i, c := range cs {
		out[i] = c
		v, err := Lookup(s, c.Metric)
		if err != nil {
			continue
		}
		vv := math.Round(v*1e6) / 1e6
		out[i].Observed = &vv
		switch c.Op {
		case "<=":
			out[i].Held = v <= c.Value
		case ">=":
			out[i].Held = v >= c.Value
		case "==":
			out[i].Held = v == c.Value
		case "<":
			out[i].Held = v < c.Value
		case ">":
			out[i].Held = v > c.Value
		}
	}
	return out
}

type Heldout struct {
	Output
	ClaimsSHA string  `json:"claims_sha"`
	Claims    []Claim `json:"claims"`
	Held      int     `json:"held"`
	Total     int     `json:"total"`
}

var ErrLocked = errors.New("held-out has already run once; its results are final")

func RunHeldout(p Paths) (*Heldout, error) {
	lock := p.f("results", "heldout.lock")
	if _, err := os.Stat(lock); err == nil {
		return nil, ErrLocked
	}
	var cs Claims
	if err := readJSON(p.f("configs", "claims.json"), &cs); err != nil {
		return nil, err
	}
	sha := Hash(cs)
	if err := os.WriteFile(lock, []byte(fmt.Sprintf("{\"claims_sha\":%q,\"date\":%q}\n", sha, time.Now().UTC().Format("2006-01-02"))), 0o644); err != nil {
		return nil, err
	}
	out, err := Study(p, "heldout")
	if err != nil {
		return nil, err
	}
	h := &Heldout{Output: *out, ClaimsSHA: sha}
	h.Claims = Check(out.Summary, cs.Claims)
	h.Total = len(h.Claims)
	for _, c := range h.Claims {
		if c.Held {
			h.Held++
		}
	}
	return h, writeJSON(p.f("results", "heldout.json"), h)
}
