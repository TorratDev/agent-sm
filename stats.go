package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const thinEvidence = 10 // fewer sessions than this per state: unused is not yet proof

type stateModelKey struct {
	State string
	Model string
}

type latencyAgg struct {
	N         int   `json:"n"`
	Durations []int `json:"-"`
	TotalMs   int64 `json:"total_ms"`
	P50       int   `json:"p50_ms"`
	P90       int   `json:"p90_ms"`
}

type bounceCounts struct {
	CheckToExecute  int `json:"check_to_execute"`
	ReviewToExecute int `json:"review_to_execute"`
	RePlans         int `json:"re_plans"`
	InvalidRetries  int `json:"invalid_retries"`
	Timeouts        int `json:"timeouts"`
	OverBudget      int `json:"over_budget"`
}

type phaseMetric struct {
	Phase       string `json:"phase"`
	ParentPhase string `json:"parent_phase,omitempty"`
	Model       string `json:"model,omitempty"`
	DurationMs  int    `json:"duration_ms"`
	Kind        string `json:"kind,omitempty"`
	Result      string `json:"result,omitempty"`
	OK          bool   `json:"ok"`
	Err         string `json:"err,omitempty"`
}

type runEventSummary struct {
	Bounces       bounceCounts
	FirstPassOK   int
	FirstPassRuns int
	Latency       map[stateModelKey][]int
	Phases        []phaseMetric
}

// parseStatsLines parses JSONL stats entries, skipping blank, malformed, or stateless lines.
func parseStatsLines(jsonl []byte) []Stats {
	var out []Stats
	for _, line := range strings.Split(string(jsonl), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var st Stats
		if json.Unmarshal([]byte(line), &st) == nil && st.State != "" {
			out = append(out, st)
		}
	}
	return out
}

func modelOrDash(m string) string {
	if strings.TrimSpace(m) == "" {
		return "-"
	}
	return m
}

// percentile computes the nearest-rank percentile on an already-sorted slice of positive durations.
func percentile(sorted []int, p float64) int {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

func computeLatencyAgg(durations []int) latencyAgg {
	var pos []int
	var total int64
	for _, d := range durations {
		if d > 0 {
			pos = append(pos, d)
			total += int64(d)
		}
	}
	if len(pos) == 0 {
		return latencyAgg{}
	}
	sort.Ints(pos)
	return latencyAgg{
		N:         len(pos),
		Durations: pos,
		TotalMs:   total,
		P50:       percentile(pos, 0.50),
		P90:       percentile(pos, 0.90),
	}
}

func aggregateStatsByStateModel(list []Stats) map[stateModelKey]*latencyAgg {
	grouped := map[stateModelKey][]int{}
	for _, st := range list {
		if st.DurationMs <= 0 {
			continue
		}
		key := stateModelKey{State: st.State, Model: modelOrDash(st.Model)}
		grouped[key] = append(grouped[key], st.DurationMs)
	}
	out := make(map[stateModelKey]*latencyAgg, len(grouped))
	for k, durs := range grouped {
		agg := computeLatencyAgg(durs)
		out[k] = &agg
	}
	return out
}

func parseEventTelemetry(eventsJSONL ...[]byte) runEventSummary {
	summary := runEventSummary{
		Latency: map[stateModelKey][]int{},
	}

	type stepEv struct {
		state string
		out   string
	}
	type runTrack struct {
		steps          []stepEv
		hasCheck       bool
		firstCheckOut  string
		firstReviewOut string
		executeCount   int
	}

	finalizeRun := func(rt *runTrack) {
		if rt == nil || len(rt.steps) == 0 {
			return
		}
		for i := 0; i < len(rt.steps); i++ {
			cur := rt.steps[i]
			if cur.out == "timeout" {
				summary.Bounces.Timeouts++
			}
			if cur.out == "over-budget" {
				summary.Bounces.OverBudget++
			}
			if i == 0 {
				continue
			}
			prev := rt.steps[i-1]
			switch {
			case prev.state == "check" && prev.out == "fail" && cur.state == "execute":
				summary.Bounces.CheckToExecute++
			case prev.state == "review" && prev.out == "fail" && cur.state == "execute":
				summary.Bounces.ReviewToExecute++
			case prev.state == "execute" && prev.out == "blocked" && cur.state == "plan":
				summary.Bounces.RePlans++
			case prev.out == "invalid" && cur.state == prev.state:
				summary.Bounces.InvalidRetries++
			}
		}
		if rt.hasCheck {
			summary.FirstPassRuns++
			if rt.firstCheckOut == "pass" && rt.firstReviewOut == "pass" && rt.executeCount == 1 {
				summary.FirstPassOK++
			}
		}
	}

	for _, chunk := range eventsJSONL {
		tracks := map[string]*runTrack{}
		var order []string
		seq := 0
		anonKey := func() string {
			return fmt.Sprintf("_anon_%d", seq)
		}
		getTrack := func(runID string) *runTrack {
			if runID == "" {
				runID = anonKey()
			}
			rt := tracks[runID]
			if rt == nil {
				rt = &runTrack{}
				tracks[runID] = rt
				order = append(order, runID)
			}
			return rt
		}

		for _, line := range strings.Split(string(chunk), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var e struct {
				Event       string `json:"event"`
				State       string `json:"state"`
				Out         string `json:"out"`
				Exit        string `json:"exit"`
				RunID       string `json:"run_id"`
				Phase       string `json:"phase"`
				ParentPhase string `json:"parent_phase"`
				Kind        string `json:"kind"`
				Result      string `json:"result"`
				Model       string `json:"model"`
				DurationMs  int    `json:"duration_ms"`
				OK          bool   `json:"ok"`
				Err         string `json:"err"`
			}
			if json.Unmarshal([]byte(line), &e) != nil {
				continue
			}
			switch {
			case e.Event == "span_end":
				summary.Phases = append(summary.Phases, phaseMetric{
					Phase:       e.Phase,
					ParentPhase: e.ParentPhase,
					Model:       e.Model,
					DurationMs:  e.DurationMs,
					Kind:        e.Kind,
					Result:      e.Result,
					OK:          e.OK,
					Err:         e.Err,
				})
				if e.Kind == "state" && e.Phase != "" && e.DurationMs > 0 {
					k := stateModelKey{State: e.Phase, Model: modelOrDash(e.Model)}
					summary.Latency[k] = append(summary.Latency[k], e.DurationMs)
				}
			case e.Event == "resume":
				if e.RunID == "" {
					if rt, ok := tracks[anonKey()]; ok {
						finalizeRun(rt)
						delete(tracks, anonKey())
					}
					seq++
				}
			case e.State != "" && e.Out != "":
				rt := getTrack(e.RunID)
				rt.steps = append(rt.steps, stepEv{state: e.State, out: e.Out})
				if e.State == "execute" {
					rt.executeCount++
				}
				if e.State == "check" {
					if !rt.hasCheck {
						rt.hasCheck = true
						rt.firstCheckOut = e.Out
					}
				}
				if e.State == "review" && rt.firstReviewOut == "" {
					rt.firstReviewOut = e.Out
				}
			case e.Exit != "":
				if e.RunID == "" {
					if rt, ok := tracks[anonKey()]; ok {
						finalizeRun(rt)
						delete(tracks, anonKey())
					}
					seq++
				}
			}
		}

		for _, k := range order {
			if rt, ok := tracks[k]; ok {
				finalizeRun(rt)
			}
		}
	}

	return summary
}

func allEventLogs(root string) [][]byte {
	var logs [][]byte
	if root == "" {
		return logs
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "archive" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "events.jsonl" {
			if b, rerr := os.ReadFile(path); rerr == nil && len(b) > 0 {
				logs = append(logs, b)
			}
		}
		return nil
	})
	return logs
}

func cacheHitPct(read, input, create int64) float64 {
	denom := input + read + create
	if denom <= 0 {
		return 0
	}
	return float64(read) * 100.0 / float64(denom)
}

func outputTokPerSec(outTok, durMs int64) float64 {
	if durMs <= 0 || outTok <= 0 {
		return 0
	}
	return float64(outTok) / (float64(durMs) / 1000.0)
}

// report summarizes the stats JSONL (and optional event logs) per state and overall:
// cost, tokens, cache-hit ratio, output tok/s, latency percentiles, first-pass rate, bounces,
// and which listed tools and MCP servers were never called.
func report(jsonl []byte, eventsJSONL ...[]byte) string {
	allStats := parseStatsLines(jsonl)
	byState := map[string][]Stats{}
	for _, st := range allStats {
		key := st.State
		if st.Provider != "" {
			key = st.Provider + "/" + key
		}
		byState[key] = append(byState[key], st)
	}
	var states []string
	for s := range byState {
		states = append(states, s)
	}
	sort.Strings(states)

	hasEvents := len(eventsJSONL) > 0
	var evSummary runEventSummary
	if hasEvents {
		evSummary = parseEventTelemetry(eventsJSONL...)
	} else {
		for _, st := range allStats {
			switch st.Outcome {
			case "invalid":
				evSummary.Bounces.InvalidRetries++
			case "timeout":
				evSummary.Bounces.Timeouts++
			case "over-budget":
				evSummary.Bounces.OverBudget++
			}
			if st.State == "review" && st.Outcome == "fail" {
				evSummary.Bounces.ReviewToExecute++
			}
		}
	}

	var totalIn, totalRead, totalCreate int64
	var totalOutTok, totalOutDurMs int64
	seenSpanStates := map[string]bool{}

	var b strings.Builder
	for _, state := range states {
		list := byState[state]
		var cost float64
		var create, read, out, turns int
		var stIn, stRead, stCreate, stOutKnown, stDurKnown int64
		listed, called := map[string]int{}, map[string]int{}
		mcpLoaded := map[string]int{}
		denied := map[string]int{}
		bash := map[string]int{}
		var sample []string
		models := map[string]int{}
		killed, unknown := 0, 0
		for _, st := range list {
			models[st.Model]++
			if st.Killed {
				killed++
			}
			if st.UsageUnknown || st.Killed {
				unknown++
			} else {
				cost += st.CostUSD
				if st.DurationMs > 0 {
					stOutKnown += int64(st.OutputTokens)
					stDurKnown += int64(st.DurationMs)
				}
			}
			create += st.CacheCreation
			read += st.CacheRead
			out += st.OutputTokens
			turns += st.Turns

			stIn += int64(st.InputTokens)
			stRead += int64(st.CacheRead)
			stCreate += int64(st.CacheCreation)

			for _, t := range st.ToolsListed {
				listed[t]++
			}
			for t, n := range st.ToolCalls {
				called[t] += n
			}
			for k, c := range st.BashCmds {
				bash[k] += c
			}
			for tl, c := range st.DeniedTools {
				denied[tl] += c
			}
			if len(sample) < 3 {
				sample = append(sample, st.DeniedSample...)
			}
			for _, m := range st.MCP {
				mcpLoaded[m]++
			}
		}
		totalIn += stIn
		totalRead += stRead
		totalCreate += stCreate
		totalOutTok += stOutKnown
		totalOutDurMs += stDurKnown

		n := len(list)
		fmt.Fprintf(&b, "%s: %d sessions, $%.3f known total, %d unknown-usage sessions, avg cache-create %d, cache-read %d, output %d, turns %.1f\n",
			state, n, cost, unknown, create/n, read/n, out/n, float64(turns)/float64(n))
		var ml []string
		for m, k := range models {
			if m == "" {
				m = "unknown"
			}
			ml = append(ml, fmt.Sprintf("%s x%d", m, k))
		}
		sort.Strings(ml)
		fmt.Fprintf(&b, "  models: %s\n", strings.Join(ml, ", "))
		if killed > 0 {
			fmt.Fprintf(&b, "  note: %d killed sessions reported no cost; the total above leaves them out\n", killed)
		}
		if n < thinEvidence {
			fmt.Fprintf(&b, "  note: only %d sessions, unused is not proof yet (want %d+)\n", n, thinEvidence)
		}

		// Latency percentiles per model for this state.
		_, bareState, hasSlash := strings.Cut(state, "/")
		if !hasSlash {
			bareState = state
		}
		seenSpanStates[bareState] = true
		var latLines []string
		if hasEvents {
			for k, durs := range evSummary.Latency {
				if k.State == bareState || k.State == state {
					agg := computeLatencyAgg(durs)
					if agg.N > 0 {
						latLines = append(latLines, fmt.Sprintf("model=%s p50=%dms p90=%dms total=%dms (n=%d)", k.Model, agg.P50, agg.P90, agg.TotalMs, agg.N))
					}
				}
			}
		}
		if len(latLines) == 0 {
			for k, agg := range aggregateStatsByStateModel(list) {
				if agg.N > 0 {
					latLines = append(latLines, fmt.Sprintf("model=%s p50=%dms p90=%dms total=%dms (n=%d)", k.Model, agg.P50, agg.P90, agg.TotalMs, agg.N))
				}
			}
		}
		sort.Strings(latLines)
		if len(latLines) == 0 {
			fmt.Fprintf(&b, "  latency: n/a (n=0)\n")
		} else {
			for _, ll := range latLines {
				fmt.Fprintf(&b, "  latency: %s\n", ll)
			}
		}
		fmt.Fprintf(&b, "  cache hit: %.1f%% (cache_read=%d input=%d cache_create=%d)\n",
			cacheHitPct(stRead, stIn, stCreate), stRead, stIn, stCreate)
		fmt.Fprintf(&b, "  output: %.1f tok/s (tokens=%d duration_ms=%d)\n",
			outputTokPerSec(stOutKnown, stDurKnown), stOutKnown, stDurKnown)

		var unused, used []string
		for t := range listed {
			if t == "StructuredOutput" {
				continue
			}
			if called[t] == 0 {
				unused = append(unused, t)
			} else {
				used = append(used, fmt.Sprintf("%s x%d", t, called[t]))
			}
		}
		sort.Strings(unused)
		sort.Strings(used)
		fmt.Fprintf(&b, "  tools listed %d, used: %s\n", len(listed), strings.Join(used, ", "))
		var bl []string
		for k, c := range bash {
			bl = append(bl, fmt.Sprintf("%s x%d", k, c))
		}
		sort.Strings(bl)
		fmt.Fprintf(&b, "  bash commands: %s\n", strings.Join(bl, ", "))
		fmt.Fprintf(&b, "  ALLOW suggestion: %s\n", suggestAllow(state, called, bash))
		fmt.Fprintf(&b, "  TRIM tools (listed, never called) %d: %s\n", len(unused), strings.Join(unused, ", "))

		if len(denied) > 0 {
			var dn []string
			for tl, c := range denied {
				dn = append(dn, fmt.Sprintf("%s x%d", tl, c))
			}
			sort.Strings(dn)
			fmt.Fprintf(&b, "  DENIED (wanted, not allowed; add to allow list or fix the prompt): %s\n", strings.Join(dn, ", "))
			for _, sm := range sample {
				fmt.Fprintf(&b, "    e.g. %s\n", sm)
			}
		}

		var mcpUnused []string
		for m := range mcpLoaded {
			if !mcpCalled(m, called) {
				mcpUnused = append(mcpUnused, m)
			}
		}
		sort.Strings(mcpUnused)
		fmt.Fprintf(&b, "  MCP servers loaded %d, TRIM (no calls): %s\n", len(mcpLoaded), strings.Join(mcpUnused, ", "))
	}

	// Deterministic or extra event-only state latencies not present in stats.jsonl.
	if hasEvents {
		var extraLat []string
		for k, durs := range evSummary.Latency {
			if seenSpanStates[k.State] {
				continue
			}
			agg := computeLatencyAgg(durs)
			if agg.N > 0 {
				extraLat = append(extraLat, fmt.Sprintf("  latency %s (%s): p50=%dms p90=%dms total=%dms (n=%d)", k.State, k.Model, agg.P50, agg.P90, agg.TotalMs, agg.N))
			}
		}
		sort.Strings(extraLat)
		if len(extraLat) > 0 {
			fmt.Fprintf(&b, "deterministic/event-only states:\n")
			for _, line := range extraLat {
				fmt.Fprintln(&b, line)
			}
		}
	}

	fmt.Fprintf(&b, "OVERALL:\n")
	fmt.Fprintf(&b, "  cache hit: %.1f%% (cache_read=%d input=%d cache_create=%d)\n",
		cacheHitPct(totalRead, totalIn, totalCreate), totalRead, totalIn, totalCreate)
	fmt.Fprintf(&b, "  output: %.1f tok/s (tokens=%d duration_ms=%d)\n",
		outputTokPerSec(totalOutTok, totalOutDurMs), totalOutTok, totalOutDurMs)
	if evSummary.FirstPassRuns > 0 {
		pct := float64(evSummary.FirstPassOK) * 100.0 / float64(evSummary.FirstPassRuns)
		fmt.Fprintf(&b, "  first-pass pass rate: %d/%d (%.1f%%)\n", evSummary.FirstPassOK, evSummary.FirstPassRuns, pct)
	} else {
		fmt.Fprintf(&b, "  first-pass pass rate: n/a\n")
	}
	fmt.Fprintf(&b, "  bounces: check->execute=%d review->execute=%d re-plans=%d invalid-retries=%d timeouts=%d over-budget=%d\n",
		evSummary.Bounces.CheckToExecute, evSummary.Bounces.ReviewToExecute, evSummary.Bounces.RePlans,
		evSummary.Bounces.InvalidRetries, evSummary.Bounces.Timeouts, evSummary.Bounces.OverBudget)

	return b.String()
}

// mcpCalled: tool names look like mcp__<server>__<tool>, with the server name
// normalized (non-alphanumerics become "_"), e.g. "claude.ai Notion" -> claude_ai_Notion.
func mcpCalled(server string, called map[string]int) bool {
	norm := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, server)
	norm = strings.TrimPrefix(norm, "plugin_") // plugin servers are named plugin_<plugin>_<server>
	for t := range called {
		if strings.HasPrefix(t, "mcp__") && strings.Contains(t, norm) {
			return true
		}
	}
	return false
}

// allowJSON is the per-state allow lists suggested by the stats, as SM_ALLOW_FILE expects.
func allowJSON(jsonl []byte) string {
	called, bash := map[string]map[string]int{}, map[string]map[string]int{}
	for _, st := range parseStatsLines(jsonl) {
		if called[st.State] == nil {
			called[st.State], bash[st.State] = map[string]int{}, map[string]int{}
		}
		for t, n := range st.ToolCalls {
			called[st.State][t] += n
		}
		for k, n := range st.BashCmds {
			bash[st.State][k] += n
		}
	}
	out := map[string]string{}
	for s := range called {
		out[s] = suggestAllow(s, called[s], bash[s])
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return string(b)
}
