// Package gate decides whether a new model version may serve AI functions, from a shadow run at batch scale.
//
// A candidate is run next to the current model on a labelled sample of rows from every stratum (function x input
// type). The question is not "is it better on average" but "is it worse anywhere": a version that improves text
// and quietly breaks document extraction must not ship, because the customers who extract from PDFs see only the
// break. Candidate quality is simulated; the gate sees only its own noisy sample.
package gate

import (
	"math"
	"sort"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

type Stratum struct {
	Function string  `json:"function"`
	Input    string  `json:"input"`
	Traffic  float64 `json:"traffic"`
	Base     float64 `json:"base_accuracy"`
}

type Candidate struct {
	ID    int       `json:"id"`
	Delta []float64 `json:"delta"` // true change in accuracy per stratum
	Bad   bool      `json:"bad"`   // ground truth: some stratum regresses by at least the tolerance
}

type Config struct {
	Candidates     int     `json:"candidates"`
	BadShare       float64 `json:"bad_share"`
	SamplePerStrat int     `json:"sample_per_stratum"`
	Tolerance      float64 `json:"tolerance"`
	Z              float64 `json:"z"`
	FlipRate       float64 `json:"flip_rate"`
}

func Strata(w *workload.World) []Stratum {
	var out []Stratum
	for _, f := range w.Functions {
		for _, in := range w.Inputs {
			base := 0.9
			if in.Name != "text" {
				base = 0.84
			}
			if f.Name == "AI_EXTRACT" || f.Name == "AI_COMPLETE" {
				base -= 0.05
			}
			out = append(out, Stratum{Function: f.Name, Input: in.Name, Traffic: f.Share * in.Share, Base: base})
		}
	}
	return out
}

// Candidates draws the model versions proposed in one world. Bad ones regress one or two strata, usually the
// small ones, while improving the rest, so the traffic-weighted average often still goes up.
func Candidates(strata []Stratum, cfg Config, seed uint64) []Candidate {
	r := workload.NewRNG(workload.Hash(seed, 91))
	var out []Candidate
	for i := 0; i < cfg.Candidates; i++ {
		c := Candidate{ID: i, Delta: make([]float64, len(strata))}
		for j := range strata {
			c.Delta[j] = 0.004 + 0.006*(r.Float()-0.5)
		}
		if r.Float() < cfg.BadShare {
			c.Bad = true
			hits := 1 + r.Intn(2)
			for k := 0; k < hits; k++ {
				// regressions land more often where traffic is thin: images and documents
				j := r.Intn(len(strata))
				if strata[j].Input == "text" && r.Float() < 0.6 {
					j = r.Intn(len(strata))
				}
				c.Delta[j] = -(0.03 + 0.06*r.Float())
				for j2 := range strata {
					if j2 != j && c.Delta[j2] > 0 {
						c.Delta[j2] += 0.004
					}
				}
			}
		}
		out = append(out, c)
	}
	return out
}

type Observed struct {
	Diff  float64 // candidate minus current accuracy on the paired sample
	Upper float64 // upper confidence bound of the diff
	Lower float64
	N     int
}

// Shadow runs the paired sample for one stratum. Both models see the same rows; outcomes are correlated because
// most rows are easy or hard for both.
func Shadow(s Stratum, delta float64, n int, flip float64, keys ...uint64) Observed {
	var d []float64
	for i := 0; i < n; i++ {
		k := append(append([]uint64(nil), keys...), uint64(i))
		u := workload.U(append(k, 1)...)
		cur := u < s.Base
		cand := u < s.Base+delta
		if workload.U(append(k, 2)...) < flip {
			cur = !cur
		}
		if workload.U(append(k, 3)...) < flip {
			cand = !cand
		}
		x := 0.0
		if cand {
			x++
		}
		if cur {
			x--
		}
		d = append(d, x)
	}
	mean, sd := meanSD(d)
	se := sd / math.Sqrt(float64(n))
	return Observed{Diff: mean, Lower: mean - 1.96*se, Upper: mean + 1.96*se, N: n}
}

func meanSD(x []float64) (float64, float64) {
	if len(x) == 0 {
		return 0, 0
	}
	m := 0.0
	for _, v := range x {
		m += v
	}
	m /= float64(len(x))
	v := 0.0
	for _, y := range x {
		v += (y - m) * (y - m)
	}
	return m, math.Sqrt(v / math.Max(1, float64(len(x)-1)))
}

type Decision struct {
	Candidate int     `json:"candidate"`
	Bad       bool    `json:"bad"`
	Pooled    bool    `json:"pooled_ships"`
	Stratfied bool    `json:"stratified_ships"`
	Worst     string  `json:"worst_stratum"`
	WorstDiff float64 `json:"worst_diff"`
}

type Summary struct {
	Candidates       int        `json:"candidates"`
	Bad              int        `json:"bad"`
	BadShippedNone   int        `json:"bad_shipped_no_gate"`
	BadShippedPooled int        `json:"bad_shipped_pooled"`
	BadShippedStrat  int        `json:"bad_shipped_stratified"`
	GoodBlockedPool  int        `json:"good_blocked_pooled"`
	GoodBlockedStrat int        `json:"good_blocked_stratified"`
	ShadowRows       int        `json:"shadow_rows_per_candidate"`
	Decisions        []Decision `json:"decisions"`
}

// Evaluate runs every candidate through the pooled gate (traffic-weighted average) and the stratified gate.
func Evaluate(strata []Stratum, cfg Config, seed uint64) Summary {
	cands := Candidates(strata, cfg, seed)
	sum := Summary{Candidates: len(cands), ShadowRows: cfg.SamplePerStrat * len(strata) * 2}
	for _, c := range cands {
		obs := make([]Observed, len(strata))
		for j, s := range strata {
			obs[j] = Shadow(s, c.Delta[j], cfg.SamplePerStrat, cfg.FlipRate, seed, uint64(c.ID), uint64(j))
		}
		// pooled: traffic-weighted mean of the stratum diffs, with its standard error
		var m, v, tw float64
		for j, s := range strata {
			se := (obs[j].Upper - obs[j].Diff) / 1.96
			m += s.Traffic * obs[j].Diff
			v += s.Traffic * s.Traffic * se * se
			tw += s.Traffic
		}
		m /= tw
		pooledShips := m+cfg.Z*math.Sqrt(v)/tw >= -cfg.Tolerance/2
		// stratified: block if any stratum shows a regression larger than the tolerance can explain
		stratShips := true
		worst, wd := "", math.Inf(1)
		for j, s := range strata {
			se := (obs[j].Upper - obs[j].Diff) / 1.96
			if obs[j].Diff+cfg.Z*se < -cfg.Tolerance/2 && obs[j].Diff < -cfg.Tolerance {
				stratShips = false
			}
			if obs[j].Diff < wd {
				worst, wd = s.Function+"/"+s.Input, obs[j].Diff
			}
		}
		d := Decision{Candidate: c.ID, Bad: c.Bad, Pooled: pooledShips, Stratfied: stratShips, Worst: worst, WorstDiff: math.Round(wd*1e4) / 1e4}
		sum.Decisions = append(sum.Decisions, d)
		if c.Bad {
			sum.Bad++
			sum.BadShippedNone++
			if pooledShips {
				sum.BadShippedPooled++
			}
			if stratShips {
				sum.BadShippedStrat++
			}
		} else {
			if !pooledShips {
				sum.GoodBlockedPool++
			}
			if !stratShips {
				sum.GoodBlockedStrat++
			}
		}
	}
	sort.Slice(sum.Decisions, func(i, j int) bool { return sum.Decisions[i].Candidate < sum.Decisions[j].Candidate })
	return sum
}
