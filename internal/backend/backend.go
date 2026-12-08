// Package backend simulates the model endpoints behind AI functions: their latency, capacity, provider rate
// limits, transient failures, corrupt inputs and the fault windows of configs/world.json.
//
// Every outcome is a pure function of the world seed, the batch's identity and attempt, the time it was sent, and
// how loaded the endpoint was at that moment, so two designs that send the same batch at the same time under the
// same load see the same outcome.
package backend

import (
	"math"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

type Kind int

const (
	OK          Kind = iota
	RateLimited      // 429: over the provider's token rate
	Unavailable      // 503: the endpoint failed the whole batch
	TimedOut         // the caller gave up waiting
)

func (k Kind) String() string {
	return [...]string{"ok", "rate_limited", "unavailable", "timed_out"}[k]
}

type Outcome struct {
	Kind      Kind
	LatencyS  float64 // time from send to completion as the caller sees it
	BadRows   []bool  // per-row permanent rejection (corrupt input); only meaningful when Kind == OK
	Billed    bool    // whether the endpoint did the work (and so it costs compute)
	TokensIn  int
	TokensOut int
}

type state struct {
	m        workload.Model
	inflight int
	bucket   float64 // tokens available in the rate-limit bucket
	last     float64 // time the bucket was last refilled
}

type Sim struct {
	seed   uint64
	faults []workload.Fault
	st     map[string]*state
}

func New(w *workload.World, split string, seed uint64) *Sim {
	s := &Sim{seed: seed, faults: w.Faults[split], st: map[string]*state{}}
	for _, m := range w.Models {
		s.st[m.Name] = &state{m: m, bucket: m.TokensPerSLimit}
	}
	return s
}

// AddFault injects a fault window (used by the service to rehearse incidents).
func (s *Sim) AddFault(f workload.Fault) { s.faults = append(s.faults, f) }

// Fault returns the fault active on a model at time t (zero value if none).
func (s *Sim) Fault(model string, t float64) workload.Fault {
	f := workload.Fault{LatencyX: 1, CapacityX: 1}
	for _, x := range s.faults {
		if x.Model == model && t >= x.StartMin*60 && t < (x.StartMin+x.Minutes)*60 {
			f = x
		}
	}
	return f
}

func (s *Sim) Slots(model string, t float64) int {
	st := s.st[model]
	return int(math.Max(1, float64(st.m.Replicas*st.m.Slots)*s.Fault(model, t).CapacityX))
}

func (s *Sim) Inflight(model string) int { return s.st[model].inflight }

// Send submits a batch. id and attempt identify it; timeoutS is how long the caller will wait.
func (s *Sim) Send(now float64, model string, id uint64, attempt int, rows []workload.Row, timeoutS float64) Outcome {
	st := s.st[model]
	f := s.Fault(model, now)
	tin, tout, maxOut := 0, 0, 0
	for _, r := range rows {
		tin += r.TokensIn
		tout += r.TokensOut
		if r.TokensOut > maxOut {
			maxOut = r.TokensOut
		}
	}
	// provider rate limit: a token bucket refilled at the (fault-adjusted) rate, one second of burst
	rate := st.m.TokensPerSLimit * f.CapacityX
	st.bucket = math.Min(rate, st.bucket+(now-st.last)*rate)
	st.last = now
	if float64(tin) > st.bucket {
		return Outcome{Kind: RateLimited, LatencyS: 0.02, TokensIn: tin, TokensOut: tout}
	}
	st.bucket -= float64(tin)
	key := []uint64{s.seed, id, uint64(attempt)}
	// a whole-batch failure: background rate plus the fault's error rate
	if workload.U(append(key, 1)...) < st.m.TransientError+f.Error*(1-st.m.TransientError) {
		return Outcome{Kind: Unavailable, LatencyS: 0.05 + 0.2*workload.U(append(key, 2)...), TokensIn: tin, TokensOut: tout}
	}
	slots := float64(s.Slots(model, now))
	queue := 1.0
	if float64(st.inflight) >= slots {
		queue = 1 + (float64(st.inflight)-slots+1)/slots
	}
	ms := (st.m.BaseMs + st.m.PrefillMsPerKtok*float64(tin)/1000 + st.m.DecodeMsPerTok*float64(maxOut)) * f.LatencyX * queue
	ms *= math.Exp(0.25*workload.Normal(append(key, 3)...) - 0.03)
	if workload.U(append(key, 4)...) < 0.02 { // stragglers: a slow replica, a long garbage-collection pause
		ms *= 5
	}
	lat := ms / 1000
	if lat > timeoutS {
		st.inflight++
		return Outcome{Kind: TimedOut, LatencyS: timeoutS, Billed: true, TokensIn: tin, TokensOut: tout}
	}
	bad := make([]bool, len(rows))
	for i, r := range rows {
		bad[i] = r.Bad
	}
	st.inflight++
	return Outcome{Kind: OK, LatencyS: lat, BadRows: bad, Billed: true, TokensIn: tin, TokensOut: tout}
}

// Release frees the endpoint slot a billed batch held.
func (s *Sim) Release(model string) {
	if st := s.st[model]; st.inflight > 0 {
		st.inflight--
	}
}

// Credits is the compute cost of a batch the endpoint worked on.
func Credits(m workload.Model, tin, tout int) float64 {
	return float64(tin)/1e6*m.CreditsPerMtokIn + float64(tout)/1e6*m.CreditsPerMtokOut
}
