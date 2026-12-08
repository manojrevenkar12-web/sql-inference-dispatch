package lab

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLookupAndCheck(t *testing.T) {
	s := Summary{
		Designs:    map[string]DesignSummary{"platform": {SuccessRate: 0.9, Sends: 10}},
		VsStatic:   [3]float64{0.1, 0.05, 0.15},
		Derived:    map[string]float64{"x": 2},
		GateTotals: map[string]int{"bad": 3},
	}
	for path, want := range map[string]float64{"designs.platform.success_rate": 0.9, "success_gain_vs_static_batch.1": 0.05, "derived.x": 2, "gate_totals.bad": 3} {
		got, err := Lookup(s, path)
		if err != nil || got != want {
			t.Fatalf("%s: got %v, %v; want %v", path, got, err, want)
		}
	}
	if _, err := Lookup(s, "designs.nope.success_rate"); err == nil {
		t.Fatal("missing path should be an error")
	}
	cs := Check(s, []Claim{
		{ID: "a", Metric: "designs.platform.success_rate", Op: ">=", Value: 0.85},
		{ID: "b", Metric: "derived.x", Op: "<=", Value: 1},
		{ID: "c", Metric: "derived.missing", Op: ">=", Value: 0},
	})
	if !cs[0].Held || cs[1].Held || cs[2].Held || cs[2].Observed != nil {
		t.Fatalf("check: %+v", cs)
	}
}

func TestHashIsStable(t *testing.T) {
	a := Summary{Derived: map[string]float64{"a": 1, "b": 2}}
	b := Summary{Derived: map[string]float64{"b": 2, "a": 1}}
	if Hash(a) != Hash(b) {
		t.Fatal("hash depends on map order")
	}
}

func TestHeldoutRefusesASecondRun(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "results"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "results", "heldout.lock"), []byte("{}"), 0o644)
	if _, err := RunHeldout(Paths{Root: dir}); !errors.Is(err, ErrLocked) {
		t.Fatalf("want ErrLocked, got %v", err)
	}
}

func TestClaimsFileMatchesTheSummary(t *testing.T) {
	var cs Claims
	if err := readJSON("../../configs/claims.json", &cs); err != nil {
		t.Fatal(err)
	}
	var out Output
	if err := readJSON("../../results/dev.json", &out); err != nil {
		t.Skip("no dev results yet")
	}
	for _, c := range cs.Claims {
		if _, err := Lookup(out.Summary, c.Metric); err != nil {
			t.Fatalf("claim %s points at nothing: %v", c.ID, err)
		}
	}
}

func TestReadmeIsTheSameEveryTime(t *testing.T) {
	p := Paths{Root: "../.."}
	if _, err := os.Stat(p.f("results", "dev.json")); err != nil {
		t.Skip("no results yet")
	}
	read := func() string {
		if err := WriteReadme(p); err != nil {
			t.Fatal(err)
		}
		a, _ := os.ReadFile(p.f("README.md"))
		b, _ := os.ReadFile(p.f("docs", "charts", "success.svg"))
		return string(a) + string(b)
	}
	first := read()
	for i := 0; i < 5; i++ {
		if read() != first {
			t.Fatal("README or charts differ between runs: something iterates a map without sorting")
		}
	}
}
