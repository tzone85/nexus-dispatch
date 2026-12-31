package engine

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"sync"
	"time"

	"github.com/tzone85/nexus-dispatch/internal/config"
	"github.com/tzone85/nexus-dispatch/internal/metrics"
)

// BudgetState classifies a requirement's LLM spend against its budget.
type BudgetState int

const (
	// BudgetOK — under the warning threshold (or no budget configured).
	BudgetOK BudgetState = iota
	// BudgetWarn — spend crossed billing.budget_warn_pct of the budget.
	BudgetWarn
	// BudgetExceeded — spend reached billing.budget_usd; stop spending.
	BudgetExceeded
)

// BudgetStatus is one budget check's outcome.
type BudgetStatus struct {
	State     BudgetState
	SpentUSD  float64
	BudgetUSD float64
	WarnUSD   float64
	// Undetermined is set when actual spend could not be computed because the
	// metrics ledger failed to read (a genuine I/O/parse error — not a missing
	// file, which reads as empty). The guard cannot prove the requirement is
	// under budget, so callers must fail safe (pause for review) rather than
	// treat it as $0 spent, which would silently uncap the budget.
	Undetermined bool
}

// BudgetGuard enforces billing.budget_usd: it prices the requirement's actual
// token usage (metrics.jsonl) with billing.llm_costs.rates and reports when
// spend crosses the warning threshold or the cap. The guard itself is pure
// bookkeeping — the Monitor decides what to do (emit events, pause).
//
// Only meaningful in per_token mode; in subscription mode spend is always $0
// and the guard never trips.
type BudgetGuard struct {
	billing     config.BillingConfig
	metricsPath string

	mu            sync.Mutex
	warned        map[string]bool    // reqID → warning already surfaced this run
	cacheValid    bool
	cachedSize    int64
	cachedModTime time.Time
	spendByReq    map[string]float64 // reqID → cumulative USD spend
	unscopedSpend float64            // entries with empty ReqID
}

// NewBudgetGuard builds a guard pricing metrics from metricsPath. Returns nil
// when no budget is configured, so callers can wire it unconditionally and a
// nil guard just disables enforcement.
func NewBudgetGuard(billing config.BillingConfig, metricsPath string) *BudgetGuard {
	if billing.BudgetUSD <= 0 {
		return nil
	}
	return &BudgetGuard{
		billing:     billing,
		metricsPath: metricsPath,
		warned:      map[string]bool{},
		spendByReq:  map[string]float64{},
	}
}

// warnPct returns the effective warning threshold percentage (default 80).
func (g *BudgetGuard) warnPct() float64 {
	if g.billing.BudgetWarnPct > 0 {
		return g.billing.BudgetWarnPct
	}
	return 80
}

// Check prices the requirement's recorded token usage and classifies it
// against the budget. Metrics with an empty ReqID (older records) are counted
// too — over-counting fails safe (pauses early), under-counting would not.
func (g *BudgetGuard) Check(reqID string) BudgetStatus {
	status := BudgetStatus{
		BudgetUSD: g.billing.BudgetUSD,
		WarnUSD:   g.billing.BudgetUSD * g.warnPct() / 100,
	}

	spent, ok := g.spentForReq(reqID)
	if !ok {
		status.Undetermined = true
		return status
	}
	status.SpentUSD = spent

	switch {
	case status.SpentUSD >= status.BudgetUSD:
		status.State = BudgetExceeded
	case status.SpentUSD >= status.WarnUSD:
		status.State = BudgetWarn
	}
	return status
}

// spentForReq returns the cached cumulative spend for reqID, incrementally
// tailing metrics.jsonl when it has grown since the last check. Returns (0, false)
// on any non-ENOENT I/O or scanner error so callers fail closed.
func (g *BudgetGuard) spentForReq(reqID string) (float64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	info, err := os.Stat(g.metricsPath)
	if err != nil {
		if os.IsNotExist(err) {
			g.cacheValid = false
			return 0, true
		}
		g.cacheValid = false
		return 0, false
	}
	if info.IsDir() {
		g.cacheValid = false
		return 0, false
	}

	if g.cacheValid && info.Size() == g.cachedSize && info.ModTime().Equal(g.cachedModTime) {
		return g.spendByReq[reqID] + g.unscopedSpend, true
	}

	// If the file only grew, read incrementally from the previous offset;
	// if it shrank or was rewritten, reload from byte 0.
	offset := int64(0)
	if g.cacheValid && info.Size() > g.cachedSize {
		offset = g.cachedSize
	} else {
		g.spendByReq = map[string]float64{}
		g.unscopedSpend = 0
	}

	f, err := os.Open(g.metricsPath)
	if err != nil {
		if os.IsNotExist(err) {
			g.cacheValid = false
			return 0, true
		}
		g.cacheValid = false
		return 0, false
	}
	defer func() { _ = f.Close() }()

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			g.cacheValid = false
			return 0, false
		}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		var entry metrics.MetricEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		cost := g.costFor(entry.Model, entry.TokensIn, entry.TokensOut)
		if entry.ReqID == "" {
			g.unscopedSpend += cost
		} else {
			g.spendByReq[entry.ReqID] += cost
		}
	}
	if err := scanner.Err(); err != nil && err != io.EOF {
		g.cacheValid = false
		return 0, false
	}

	g.cachedSize = info.Size()
	g.cachedModTime = info.ModTime()
	g.cacheValid = true
	return g.spendByReq[reqID] + g.unscopedSpend, true
}

// MarkWarned records that the warning for reqID has been surfaced and reports
// whether this call was the first (i.e. the caller should emit the event).
func (g *BudgetGuard) MarkWarned(reqID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.warned[reqID] {
		return false
	}
	g.warned[reqID] = true
	return true
}

// costFor prices one metrics entry: the model's configured rate when present,
// else the billing default (first configured rate — same fallback the report
// builder uses).
func (g *BudgetGuard) costFor(model string, tokensIn, tokensOut int) float64 {
	if g.billing.LLMCosts.Mode != "per_token" {
		return 0
	}
	if rate, ok := g.billing.LLMCosts.Rates[model]; ok {
		return float64(tokensIn)/1000.0*rate.InputPer1K + float64(tokensOut)/1000.0*rate.OutputPer1K
	}
	return CalculateLLMCost(g.billing, tokensIn, tokensOut)
}
