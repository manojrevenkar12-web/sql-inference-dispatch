// Package workload generates the statements that call AI functions from SQL, and the rows inside them.
//
// Rows are never stored: every attribute of row i of statement s (input type, token counts, whether it duplicates
// another row, whether its input is corrupt) is a pure function of (seed, statement, i). A million-row statement
// costs nothing until the dispatcher pulls its rows, which is how a warehouse scan behaves too.
package workload

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
)

type Size struct {
	Name      string  `json:"name"`
	Share     float64 `json:"share"`
	MinRows   int     `json:"min_rows"`
	MaxRows   int     `json:"max_rows"`
	DeadlineS float64 `json:"deadline_s"`
}

type Function struct {
	Name      string  `json:"name"`
	Share     float64 `json:"share"`
	OutTokens int     `json:"out_tokens"`
}

type Input struct {
	Name        string  `json:"name"`
	Share       float64 `json:"share"`
	TokensMean  float64 `json:"tokens_mean"`
	TokensSigma float64 `json:"tokens_sigma"`
	Model       string  `json:"model"`
}

type Model struct {
	Name              string  `json:"name"`
	Replicas          int     `json:"replicas"`
	Slots             int     `json:"slots"`
	BaseMs            float64 `json:"base_ms"`
	PrefillMsPerKtok  float64 `json:"prefill_ms_per_ktok"`
	DecodeMsPerTok    float64 `json:"decode_ms_per_tok"`
	TokensPerSLimit   float64 `json:"tokens_per_s_limit"`
	CreditsPerMtokIn  float64 `json:"credits_per_mtok_in"`
	CreditsPerMtokOut float64 `json:"credits_per_mtok_out"`
	TransientError    float64 `json:"transient_error"`
}

type Fault struct {
	Model     string  `json:"model"`
	StartMin  float64 `json:"start_min"`
	Minutes   float64 `json:"minutes"`
	LatencyX  float64 `json:"latency_x"`
	Error     float64 `json:"error"`
	CapacityX float64 `json:"capacity_x"`
}

type Shock struct {
	StatementsPerMinuteX float64 `json:"statements_per_minute_x"`
	LargeShare           float64 `json:"large_share"`
	ImageShare           float64 `json:"image_share"`
	DocumentShare        float64 `json:"document_share"`
	BadInputX            float64 `json:"bad_input_x"`
}

type World struct {
	Minutes             float64            `json:"minutes"`
	Accounts            int                `json:"accounts"`
	StatementsPerMinute float64            `json:"statements_per_minute"`
	Sizes               []Size             `json:"sizes"`
	Functions           []Function         `json:"functions"`
	Inputs              []Input            `json:"inputs"`
	DuplicateShare      float64            `json:"duplicate_share"`
	DuplicatePool       int                `json:"duplicate_pool"`
	BadInputShare       float64            `json:"bad_input_share"`
	ScanRowsPerS        float64            `json:"scan_rows_per_s"`
	Models              []Model            `json:"models"`
	Faults              map[string][]Fault `json:"faults"`
	Shocks              map[string]Shock   `json:"shocks"`
}

func Load(path string) (*World, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var w World
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &w, nil
}

// ForSplit returns the world as seen by a split: the held-out split applies its shocks.
func (w World) ForSplit(split string) World {
	out := w
	out.Sizes = append([]Size(nil), w.Sizes...)
	out.Inputs = append([]Input(nil), w.Inputs...)
	sh, ok := w.Shocks[split]
	if !ok {
		return out
	}
	out.StatementsPerMinute *= sh.StatementsPerMinuteX
	out.BadInputShare *= sh.BadInputX
	for i := range out.Sizes {
		if out.Sizes[i].Name == "large" {
			out.Sizes[i].Share = sh.LargeShare
		}
	}
	for i := range out.Inputs {
		switch out.Inputs[i].Name {
		case "image":
			out.Inputs[i].Share = sh.ImageShare
		case "document":
			out.Inputs[i].Share = sh.DocumentShare
		}
	}
	rest := 1.0
	for _, in := range out.Inputs {
		if in.Name != "text" {
			rest -= in.Share
		}
	}
	for i := range out.Inputs {
		if out.Inputs[i].Name == "text" {
			out.Inputs[i].Share = rest
		}
	}
	return out
}

func (w World) ModelByName(name string) Model {
	for _, m := range w.Models {
		if m.Name == name {
			return m
		}
	}
	panic("unknown model " + name)
}

// ----------------------------------------------------------------------------- deterministic randomness

// Hash mixes values into a 64-bit number (splitmix64 over the inputs).
func Hash(vals ...uint64) uint64 {
	h := uint64(0x9e3779b97f4a7c15)
	for _, v := range vals {
		h ^= v + 0x9e3779b97f4a7c15 + (h << 6) + (h >> 2)
		h = mix(h)
	}
	return h
}

func mix(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// U is a uniform number in [0, 1) from the hashed inputs.
func U(vals ...uint64) float64 { return float64(Hash(vals...)>>11) / float64(1<<53) }

// Normal is a standard normal draw (Box-Muller) from the hashed inputs.
func Normal(vals ...uint64) float64 {
	u1 := math.Max(U(append(vals, 1)...), 1e-12)
	u2 := U(append(vals, 2)...)
	return math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2)
}

// RNG is a small sequential generator for things that are drawn once per world.
type RNG struct{ s uint64 }

func NewRNG(seed uint64) *RNG           { return &RNG{s: Hash(seed, 0xabc)} }
func (r *RNG) Next() uint64             { r.s += 0x9e3779b97f4a7c15; return mix(r.s) }
func (r *RNG) Float() float64           { return float64(r.Next()>>11) / float64(1<<53) }
func (r *RNG) Intn(n int) int           { return int(r.Next() % uint64(n)) }
func (r *RNG) Exp(rate float64) float64 { return -math.Log(math.Max(1-r.Float(), 1e-12)) / rate }

// ----------------------------------------------------------------------------- statements and rows

type Statement struct {
	ID        int     `json:"id"`
	Account   int     `json:"account"`
	ArriveS   float64 `json:"arrive_s"`
	Rows      int     `json:"rows"`
	Size      string  `json:"size"`
	DeadlineS float64 `json:"deadline_s"`
	Function  string  `json:"function"`
	OutTokens int     `json:"out_tokens"`
	Prompt    uint64  `json:"prompt"`
	// mix of inputs for this statement's column: share of each input type (a column holds one kind, mostly)
	Input string `json:"input"`
	Model string `json:"model"`
	// Explicit rows, when a client sends real values instead of a simulated column
	Explicit []Row `json:"-"`
	seed     uint64
	w        *World
}

// NewExplicit builds a statement over rows a client sent.
func NewExplicit(w *World, id int, account int, function, input, model string, prompt string, deadlineS float64, rows []Row) *Statement {
	out := 1
	for _, f := range w.Functions {
		if f.Name == function {
			out = f.OutTokens
		}
	}
	return &Statement{ID: id, Account: account, Rows: len(rows), Size: "api", DeadlineS: deadlineS, Function: function, OutTokens: out,
		Prompt: StrHash(prompt), Input: input, Model: model, Explicit: rows, w: w}
}

type Row struct {
	Index     int
	TokensIn  int
	TokensOut int
	Content   uint64 // hash of the row's content; duplicates share it
	Bad       bool   // corrupt input: the model rejects it whatever we do
}

func pick[T any](items []T, share func(T) float64, u float64) T {
	acc := 0.0
	for _, it := range items {
		acc += share(it)
		if u < acc {
			return it
		}
	}
	return items[len(items)-1]
}

// Statements draws the statements of one world, ordered by arrival.
func Statements(w *World, seed uint64) []*Statement {
	r := NewRNG(Hash(seed, 1))
	var out []*Statement
	t := 0.0
	id := 0
	for {
		t += r.Exp(w.StatementsPerMinute / 60.0) // seconds
		if t > w.Minutes*60 {
			break
		}
		sz := pick(w.Sizes, func(s Size) float64 { return s.Share / sumShares(w.Sizes) }, r.Float())
		// log-uniform size within the class
		lo, hi := math.Log(float64(sz.MinRows)), math.Log(float64(sz.MaxRows))
		rows := int(math.Exp(lo + r.Float()*(hi-lo)))
		fn := pick(w.Functions, func(f Function) float64 { return f.Share }, r.Float())
		in := pick(w.Inputs, func(i Input) float64 { return i.Share }, r.Float())
		s := &Statement{
			ID: id, Account: r.Intn(w.Accounts), ArriveS: t, Rows: rows, Size: sz.Name, DeadlineS: sz.DeadlineS,
			Function: fn.Name, OutTokens: fn.OutTokens, Prompt: r.Next() % 64, Input: in.Name, Model: in.Model, seed: seed, w: w,
		}
		out = append(out, s)
		id++
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ArriveS < out[j].ArriveS })
	return out
}

func sumShares(s []Size) float64 {
	t := 0.0
	for _, x := range s {
		t += x.Share
	}
	return t
}

func (s *Statement) input() Input {
	for _, in := range s.w.Inputs {
		if in.Name == s.Input {
			return in
		}
	}
	return s.w.Inputs[0]
}

// Row returns row i of the statement. Pure: the same call always returns the same row.
func (s *Statement) Row(i int) Row {
	if s.Explicit != nil {
		return s.Explicit[i]
	}
	in := s.input()
	k := []uint64{s.seed, uint64(s.ID), uint64(i)}
	content := Hash(append(k, 7)...)
	if U(append(k, 3)...) < s.w.DuplicateShare {
		// a repeated value in the column, e.g. the same product description on many orders
		content = Hash(s.seed, uint64(s.Account), uint64(Hash(append(k, 4)...)%uint64(s.w.DuplicatePool)))
	}
	z := Normal(content, 5)
	tok := in.TokensMean * math.Exp(in.TokensSigma*z-in.TokensSigma*in.TokensSigma/2)
	out := s.OutTokens
	if s.Function == "AI_COMPLETE" || s.Function == "AI_EXTRACT" {
		out = int(float64(out) * math.Exp(0.4*Normal(content, 6)-0.08))
	}
	return Row{Index: i, TokensIn: int(math.Max(8, tok)), TokensOut: int(math.Max(1, float64(out))), Content: content, Bad: U(content, 8) < s.w.BadInputShare}
}

// CacheKey identifies a row's answer: same account, function, prompt, model and content give the same answer.
func (s *Statement) CacheKey(r Row) uint64 {
	return Hash(uint64(s.Account), StrHash(s.Function), s.Prompt, StrHash(s.Model), r.Content)
}

// StrHash is FNV-1a over a string.
func StrHash(x string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(x); i++ {
		h ^= uint64(x[i])
		h *= 1099511628211
	}
	return h
}
