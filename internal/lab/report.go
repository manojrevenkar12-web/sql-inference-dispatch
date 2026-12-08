package lab

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"text/template"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/workload"
)

// The README is generated: prose lives in docs/README.template.md, every number comes from results/.

var protects = map[string]string{
	"minus_fair_share":           "small statements behind large ones (per-statement processor sharing)",
	"minus_adaptive_concurrency": "the endpoints from overload when they slow down (AIMD on latency and 429s)",
	"minus_breaker":              "the endpoints and the retry bill during an outage",
	"plus_hedging":               "tail latency, at a cost (rejected on dev: see ADR 0004)",
	"minus_retry_budget":         "the endpoints from a retry storm (caps retried rows at 15% of sent rows)",
	"minus_backpressure":         "the dispatcher's memory (caps queued rows per statement)",
	"minus_cache":                "credits on repeated values",
	"minus_row_errors":           "the statement from one bad row (row-level NULL, 1% tolerance)",
	"minus_token_batching":       "batch latency on long inputs (token cap as well as row cap)",
}

type reportData struct {
	Split, SplitNote                                   string
	Statements, Rows                                   string
	Tiles, Designs, Ablations, ByInput, Gate, Claims   string
	ClaimsHeld, DevVsHeldout, Faults, Hash, DevHash    string
	SuccessPlatform, SuccessStatic, SuccessNaive, Gain string
	Findings                                           string
}

func pct(x float64) string { return fmt.Sprintf("%.1f%%", 100*x) }
func pts(x float64) string { return fmt.Sprintf("%+.1f pts", 100*x) }
func num(x int) string {
	s := fmt.Sprintf("%d", x)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}
func secs(x float64) string {
	if x < 0 {
		return "–" // no statement of that size succeeded
	}
	if x >= 120 {
		return fmt.Sprintf("%.1f min", x/60)
	}
	return fmt.Sprintf("%.1f s", x)
}

func rate(p Pair) string {
	if p[1] == 0 {
		return "–"
	}
	return pct(float64(p[0]) / float64(p[1]))
}

func writeReport(p Paths) error {
	var dev Output
	if err := readJSON(p.f("results", "dev.json"), &dev); err != nil {
		return err
	}
	var held Heldout
	hasHeld := readJSON(p.f("results", "heldout.json"), &held) == nil
	cur := dev.Summary
	d := reportData{Split: "dev", DevHash: dev.Hash, Hash: dev.Hash}
	var claims []Claim
	if hasHeld {
		cur = held.Summary
		d.Split = "held-out"
		d.Hash = held.Hash
		d.SplitNote = fmt.Sprintf("Numbers below are from the held-out worlds (seeds %v), run once after the claims were committed. Dev numbers are in `results/dev.json`.", cur.Seeds)
		claims = held.Claims
	} else {
		d.SplitNote = "The held-out worlds have not been run yet. Numbers below are from the dev worlds the designs were tuned on."
		var cs Claims
		if err := readJSON(p.f("configs", "claims.json"), &cs); err != nil {
			return err
		}
		claims = Check(cur, cs.Claims)
	}
	w, err := workload.Load(p.f("configs", "world.json"))
	if err != nil {
		return err
	}
	split := "dev"
	if hasHeld {
		split = "heldout"
	}
	ww := w.ForSplit(split)

	pl, sb, nv := cur.Designs["platform"], cur.Designs["static_batch"], cur.Designs["naive"]
	d.Statements, d.Rows = num(cur.Statements), num(cur.Rows)
	d.SuccessPlatform, d.SuccessStatic, d.SuccessNaive = pct(pl.SuccessRate), pct(sb.SuccessRate), pct(nv.SuccessRate)
	d.Gain = fmt.Sprintf("%s (95%% interval %s to %s)", pts(cur.VsStatic[0]), pts(cur.VsStatic[1]), pts(cur.VsStatic[2]))

	var t strings.Builder
	t.WriteString("| | Per-row calls | Static batching | **This platform** |\n|---|---:|---:|---:|\n")
	row := func(label string, f func(DesignSummary) string) {
		fmt.Fprintf(&t, "| %s | %s | %s | **%s** |\n", label, f(nv), f(sb), f(pl))
	}
	row("Statements that succeed", func(x DesignSummary) string { return pct(x.SuccessRate) })
	row("Small statements answered within 30 s", func(x DesignSummary) string { return pct(x.SmallWithin30s) })
	row("Medium statements answered within 10 min", func(x DesignSummary) string { return pct(x.MediumWithin10m) })
	row("Statements within their cost quote", func(x DesignSummary) string { return pct(x.WithinQuote) })
	row("Requests sent per 1,000 rows", func(x DesignSummary) string {
		return fmt.Sprintf("%.1f", float64(x.Sends)/float64(cur.Rows)*1000)
	})
	row("Requests rate-limited (429)", func(x DesignSummary) string { return num(x.RateLimited) })
	row("Peak rows held in the dispatcher", func(x DesignSummary) string { return num(x.PeakQueued) })
	row("Credits per 1,000 answered rows", func(x DesignSummary) string { return fmt.Sprintf("%.3f", x.CreditsPerKOK) })
	d.Tiles = t.String()

	var ds strings.Builder
	ds.WriteString("| Design | Success | Small p50 | Small p99 | Medium p50 | Large p50 | Retries | Breaker opens | Cache hits |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, n := range []string{"naive", "static_batch", "platform"} {
		x := cur.Designs[n]
		fmt.Fprintf(&ds, "| `%s` | %s | %s | %s | %s | %s | %s | %d | %s |\n", n, pct(x.SuccessRate), secs(x.SmallP50), secs(x.SmallP99), secs(x.MediumP50), secs(x.LargeP50), num(x.Retries), x.BreakerOpens, num(x.CacheHits))
	}
	d.Designs = ds.String()

	var ab strings.Builder
	ab.WriteString("| Change to the platform | Success | vs platform | Small within 30 s | Peak queued rows | Retries | 429s | What the piece protects |\n|---|---:|---:|---:|---:|---:|---:|---|\n")
	var names []string
	for n := range cur.Designs {
		if strings.HasPrefix(n, "minus_") || strings.HasPrefix(n, "plus_") {
			names = append(names, n)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := cur.Designs[names[i]].SuccessRate, cur.Designs[names[j]].SuccessRate
		if a != b {
			return a < b
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		x := cur.Designs[n]
		fmt.Fprintf(&ab, "| `%s` | %s | %s | %s | %s | %s | %s | %s |\n", n, pct(x.SuccessRate), pts(x.SuccessRate-pl.SuccessRate), pct(x.SmallWithin30s), num(x.PeakQueued), num(x.Retries), num(x.RateLimited), protects[n])
	}
	d.Ablations = ab.String()

	var bi strings.Builder
	bi.WriteString("| Statement | Per-row calls | Static batching | This platform |\n|---|---:|---:|---:|\n")
	for _, k := range []string{"small", "medium", "large"} {
		fmt.Fprintf(&bi, "| %s | %s | %s | %s |\n", k, rate(nv.BySize[k]), rate(sb.BySize[k]), rate(pl.BySize[k]))
	}
	for _, k := range []string{"text", "image", "document"} {
		fmt.Fprintf(&bi, "| %s column | %s | %s | %s |\n", k, rate(nv.ByInput[k]), rate(sb.ByInput[k]), rate(pl.ByInput[k]))
	}
	d.ByInput = bi.String()

	g := cur.GateTotals
	d.Gate = fmt.Sprintf("| Gate | Broken versions shipped | Good versions blocked |\n|---|---:|---:|\n| None | %d of %d | 0 |\n| One threshold on the pooled average | %d of %d | %d of %d |\n| **Per stratum (function × input), one-sided bound** | **%d of %d** | **%d of %d** |\n",
		g["bad_shipped_no_gate"], g["bad"], g["bad_shipped_pooled"], g["bad"], g["good_blocked_pooled"], g["candidates"]-g["bad"], g["bad_shipped_stratified"], g["bad"], g["good_blocked_stratified"], g["candidates"]-g["bad"])

	var cl strings.Builder
	cl.WriteString("| Claim (written before the held-out run) | Threshold | Observed | Held |\n|---|---:|---:|:---:|\n")
	heldN := 0
	for _, c := range claims {
		obs := "–"
		if c.Observed != nil {
			obs = fmt.Sprintf("%.4g", *c.Observed)
		}
		mark := "no"
		if c.Held {
			mark = "yes"
			heldN++
		}
		fmt.Fprintf(&cl, "| %s | %s %g | %s | %s |\n", c.Text, c.Op, c.Value, obs, mark)
	}
	d.Claims = cl.String()
	if hasHeld {
		d.ClaimsHeld = fmt.Sprintf("**%d of %d pre-registered claims held on the held-out worlds.**", heldN, len(claims))
	} else {
		d.ClaimsHeld = fmt.Sprintf("Checked against dev only (%d of %d hold); the held-out run decides.", heldN, len(claims))
	}

	if hasHeld {
		d.Findings = findings(cur, dev.Summary, claims)
	}

	if hasHeld {
		dp := dev.Summary.Designs["platform"]
		var dh strings.Builder
		dh.WriteString("| Platform | Dev (tuned on) | Held-out (run once) |\n|---|---:|---:|\n")
		fmt.Fprintf(&dh, "| Statements | %s | %s |\n", num(dev.Summary.Statements), num(cur.Statements))
		fmt.Fprintf(&dh, "| Success | %s | %s |\n", pct(dp.SuccessRate), pct(pl.SuccessRate))
		fmt.Fprintf(&dh, "| Gain over static batching | %s | %s |\n", pts(dev.Summary.VsStatic[0]), pts(cur.VsStatic[0]))
		fmt.Fprintf(&dh, "| Small within 30 s | %s | %s |\n", pct(dp.SmallWithin30s), pct(pl.SmallWithin30s))
		fmt.Fprintf(&dh, "| Within quote | %s | %s |\n", pct(dp.WithinQuote), pct(pl.WithinQuote))
		fmt.Fprintf(&dh, "| Credits per 1,000 answered rows | %.3f | %.3f |\n", dp.CreditsPerKOK, pl.CreditsPerKOK)
		d.DevVsHeldout = dh.String()
	}

	var fl strings.Builder
	for _, f := range ww.Faults[split] {
		fmt.Fprintf(&fl, "- `%s` from minute %.0f for %.0f min: latency ×%g, errors %s, capacity ×%g\n", f.Model, f.StartMin, f.Minutes, f.LatencyX, pct(f.Error), f.CapacityX)
	}
	d.Faults = fl.String()

	if err := os.MkdirAll(p.f("docs", "charts"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p.f("docs", "charts", "success.svg"), successChart(cur), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(p.f("docs", "charts", "throughput.svg"), throughputChart(cur, ww.Faults[split]), 0o644); err != nil {
		return err
	}

	tb, err := os.ReadFile(p.f("docs", "README.template.md"))
	if err != nil {
		return err
	}
	tpl, err := template.New("readme").Parse(string(tb))
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err := tpl.Execute(&out, d); err != nil {
		return err
	}
	return os.WriteFile(p.f("README.md"), out.Bytes(), 0o644)
}

// notes explain a failed claim from numbers already in the README. They are read after the run, not
// pre-registered, and say so.
var notes = map[string]func(s, dev Summary) string{
	"cost": func(s, _ Summary) string {
		pl, sb := s.Designs["platform"], s.Designs["static_batch"]
		return fmt.Sprintf("Credits per answered row depend on which rows get answered. Static batching answered %s of image statements and %s of document statements; the platform answered %s and %s. Image and document rows cost several times a text row, so the platform's average row is dearer even where each row costs the same. The claim compared averages over different mixes; a fair comparison holds the mix fixed, which this metric does not. It is reported as failed.",
			rate(sb.ByInput["image"]), rate(sb.ByInput["document"]), rate(pl.ByInput["image"]), rate(pl.ByInput["document"]))
	},
	"cache": func(s, dev Summary) string {
		return fmt.Sprintf("The cache saved %s of credits here against %s on dev. The held-out worlds have the same share of repeated values, but more of the bill sits in large statements and image and document columns, most likely because repeats are a smaller part of that spend; the 5%% bar did not leave room for that.",
			pct(s.Derived["cache_credit_saving"]), pct(dev.Derived["cache_credit_saving"]))
	},
}

func findings(s, dev Summary, claims []Claim) string {
	var b strings.Builder
	pl := s.Designs["platform"]
	for _, c := range claims {
		if c.Held || c.Observed == nil {
			continue
		}
		fmt.Fprintf(&b, "- **Failed: %s** (threshold %s %g, observed %.4g).", c.Text, c.Op, c.Value, *c.Observed)
		if f, ok := notes[c.ID]; ok {
			b.WriteString(" " + f(s, dev))
		}
		b.WriteString("\n")
	}
	for _, n := range []string{"minus_token_batching", "minus_retry_budget", "minus_cache", "minus_backpressure", "minus_breaker", "plus_hedging"} {
		x, ok := s.Designs[n]
		if !ok || x.SuccessRate-pl.SuccessRate < 0.01 {
			continue
		}
		fmt.Fprintf(&b, "- **`%s` beat the platform by %s of statement success** (%s against %s), which it did not do on dev.", n, pts(x.SuccessRate-pl.SuccessRate), pct(x.SuccessRate), pct(pl.SuccessRate))
		if n == "minus_token_batching" {
			fmt.Fprintf(&b, " The 48,000-token cap per batch was set on dev, where document columns are 8%% of statements. With more document columns, the cap splits 3,600-token documents into batches of about 13 rows; the likely cost is that the vision model, with 24 slots, spends them on many small batches and pays its fixed per-request latency more often. The platform keeps the cap: changing it after seeing held-out numbers would be tuning on the test. ADR 0006 records the follow-up.")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// ---------------------------------------------------------------------------------------------- charts

const (
	ink      = "#191919"
	inkSoft  = "#666666"
	grid     = "#e6e6e6"
	series1  = "#257de0" // platform
	series2  = "#f47230" // static batching
	series3  = "#00a888" // per-row calls
	muted    = "#b8b8b8"
	fontAttr = `font-family="Inter, -apple-system, Segoe UI, Helvetica, Arial, sans-serif"`
)

func successChart(s Summary) []byte {
	names := make([]string, 0, len(s.Designs))
	for n := range s.Designs {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := s.Designs[names[i]].SuccessRate, s.Designs[names[j]].SuccessRate
		if a != b {
			return a > b
		}
		return names[i] < names[j] // ties: same order on every run
	})
	rowH, top, left, width := 26.0, 54.0, 210.0, 420.0
	h := top + rowH*float64(len(names)) + 36
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 720 %.0f" width="720" height="%.0f" %s>`, h, h, fontAttr)
	fmt.Fprintf(&b, `<rect width="720" height="%.0f" fill="#ffffff"/>`, h)
	fmt.Fprintf(&b, `<text x="16" y="24" font-size="15" font-weight="600" fill="%s">Statements that succeed, by design (%s worlds)</text>`, ink, splitName(s.Split))
	fmt.Fprintf(&b, `<text x="16" y="42" font-size="12" fill="%s">Same statements, same faults, same luck for every design. Blue is the platform; grey bars remove or add one piece.</text>`, inkSoft)
	for _, v := range []float64{0, 0.25, 0.5, 0.75, 1} {
		x := left + v*width
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.0f" x2="%.1f" y2="%.0f" stroke="%s" stroke-width="1"/>`, x, top-6, x, h-30, grid)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" font-size="11" fill="%s" text-anchor="middle">%.0f%%</text>`, x, h-14, inkSoft, v*100)
	}
	for i, n := range names {
		y := top + float64(i)*rowH
		v := s.Designs[n].SuccessRate
		c := muted
		switch n {
		case "platform":
			c = series1
		case "static_batch":
			c = series2
		case "naive":
			c = series3
		}
		bw := math.Max(2, v*width)
		fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" font-size="12" fill="%s" text-anchor="end">%s</text>`, left-10, y+13, ink, n)
		fmt.Fprintf(&b, `<path d="M%.1f %.1f h%.1f a4 4 0 0 1 4 4 v%.1f a4 4 0 0 1 -4 4 h-%.1f z" fill="%s"/>`, left, y+2, bw-4, rowH-12-8, bw-4, c)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" font-size="12" fill="%s">%.1f%%</text>`, left+bw+6, y+13, ink, v*100)
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

func throughputChart(s Summary, faults []workload.Fault) []byte {
	series := []struct{ name, label, color string }{
		{"platform", "This platform", series1},
		{"static_batch", "Static batching", series2},
		{"naive", "Per-row calls", series3},
	}
	smooth := map[string][]float64{}
	maxY, maxX := 1.0, 0
	for _, se := range series {
		raw := s.Designs[se.name].OKPerMinuteWorld
		sm := make([]float64, len(raw))
		for i := range raw {
			sum, n := 0.0, 0
			for j := max(0, i-2); j <= min(len(raw)-1, i+2); j++ {
				sum += float64(raw[j])
				n++
			}
			sm[i] = sum / float64(n)
			maxY = math.Max(maxY, sm[i])
		}
		smooth[se.name] = sm
		maxX = max(maxX, len(raw))
	}
	maxY = niceCeil(maxY)
	if maxX > 200 {
		maxX = 200
	}
	left, top, width, height := 64.0, 70.0, 620.0, 240.0
	X := func(m float64) float64 { return left + m/float64(maxX)*width }
	Y := func(v float64) float64 { return top + height - v/maxY*height }
	var b strings.Builder
	H := top + height + 50
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 720 %.0f" width="720" height="%.0f" %s>`, H, H, fontAttr)
	fmt.Fprintf(&b, `<rect width="720" height="%.0f" fill="#ffffff"/>`, H)
	fmt.Fprintf(&b, `<text x="16" y="24" font-size="15" font-weight="600" fill="%s">Rows answered per minute through the fault windows (first %s world)</text>`, ink, splitName(s.Split))
	fmt.Fprintf(&b, `<text x="16" y="42" font-size="12" fill="%s">Shaded: a model is degraded or down. Five-minute rolling mean.</text>`, inkSoft)
	lastX, row := -1e9, 0
	for _, f := range faults {
		x0, x1 := X(f.StartMin), X(math.Min(float64(maxX), f.StartMin+f.Minutes))
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.0f" width="%.1f" height="%.0f" fill="#f2a600" fill-opacity="0.13"/>`, x0, top, x1-x0, height)
		if x0-lastX < 60 {
			row++
		} else {
			row = 0
		}
		lastX = x0
		fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" font-size="10" fill="%s">%s</text>`, x0+3, top+12+float64(row)*12, inkSoft, f.Model)
	}
	for k := 0; k <= 4; k++ {
		v := maxY * float64(k) / 4
		fmt.Fprintf(&b, `<line x1="%.0f" y1="%.1f" x2="%.0f" y2="%.1f" stroke="%s"/>`, left, Y(v), left+width, Y(v), grid)
		fmt.Fprintf(&b, `<text x="%.0f" y="%.1f" font-size="11" fill="%s" text-anchor="end">%s</text>`, left-6, Y(v)+4, inkSoft, compact(v))
	}
	for m := 0; m <= maxX; m += 30 {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" font-size="11" fill="%s" text-anchor="middle">%d min</text>`, X(float64(m)), top+height+18, inkSoft, m)
	}
	for i := len(series) - 1; i >= 0; i-- {
		se := series[i]
		v := smooth[se.name]
		var pts []string
		for m := 0; m < len(v) && m <= maxX; m++ {
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", X(float64(m)+0.5), Y(v[m])))
		}
		fmt.Fprintf(&b, `<polyline points="%s" fill="none" stroke="%s" stroke-width="2" stroke-linejoin="round"/>`, strings.Join(pts, " "), se.color)
	}
	lx := left
	for _, se := range series {
		fmt.Fprintf(&b, `<rect x="%.0f" y="%.0f" width="14" height="3" rx="1.5" fill="%s"/>`, lx, top+height+33, se.color)
		fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" font-size="12" fill="%s">%s</text>`, lx+20, top+height+38, ink, se.label)
		lx += 150
	}
	b.WriteString(`</svg>`)
	return []byte(b.String())
}

// niceCeil rounds up to 1, 2 or 5 times a power of ten, so the axis ticks are round numbers.
func niceCeil(v float64) float64 {
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 4, 5, 8, 10} {
		if m*p >= v {
			return m * p
		}
	}
	return 10 * p
}

func splitName(s string) string {
	if s == "heldout" {
		return "held-out"
	}
	return s
}

func compact(v float64) string {
	switch {
	case v >= 1e6:
		return fmt.Sprintf("%.1fM", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.0fk", v/1e3)
	}
	return fmt.Sprintf("%.0f", v)
}
