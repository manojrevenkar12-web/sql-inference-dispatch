package gate

import (
	"testing"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

func TestStratifiedGateCatchesARegressionTheAverageHides(t *testing.T) {
	w, err := workload.Load("../../configs/world.json")
	if err != nil {
		t.Fatal(err)
	}
	strata := Strata(w)
	cfg := Config{Candidates: 40, BadShare: 0.3, SamplePerStrat: 600, Tolerance: 0.02, Z: 2.64, FlipRate: 0.04}
	s := Evaluate(strata, cfg, 42)
	if s.Bad == 0 {
		t.Fatal("expected some bad candidates")
	}
	if s.BadShippedStrat*2 >= s.BadShippedPooled {
		t.Fatalf("stratified gate should ship far fewer bad versions than the pooled one: %d vs %d", s.BadShippedStrat, s.BadShippedPooled)
	}
	if s.GoodBlockedStrat > s.Candidates/10 {
		t.Fatalf("stratified gate blocks too many good versions: %d", s.GoodBlockedStrat)
	}
}

func TestShadowIsPairedAndUnbiased(t *testing.T) {
	st := Stratum{Base: 0.85}
	o := Shadow(st, -0.05, 4000, 0.04, 1, 2)
	if o.Diff > -0.03 || o.Diff < -0.07 || o.Upper >= 0 {
		t.Fatalf("a 5-point regression should be measured near -0.05 with a negative upper bound: %+v", o)
	}
}
