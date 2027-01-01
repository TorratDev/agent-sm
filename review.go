package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const reviewSchema = `{"type":"object","properties":{"verdict":{"enum":["PASS","REVISE","SPLIT","ESCALATE"]},"reasons":{"type":"array","items":{"type":"string"}},"remaining":{"type":"array","items":{"type":"string"}},"findings":{"type":"array","items":{"type":"object","properties":{"severity":{"enum":["blocker","nit"]},"path":{"type":"string"},"line":{"type":"integer"},"problem":{"type":"string"},"fix":{"type":"string"}},"required":["severity","path","line","problem","fix"],"additionalProperties":false}}},"required":["verdict","reasons"],"additionalProperties":false}`

const reconcileSchema = `{"type":"object","properties":{"verdict":{"enum":["REVISE","ESCALATE"]},"reasons":{"type":"array","items":{"type":"string"}},"findings":{"type":"array","items":{"type":"object","properties":{"severity":{"enum":["blocker","nit"]},"path":{"type":"string"},"line":{"type":"integer"},"problem":{"type":"string"},"fix":{"type":"string"}},"required":["severity","path","line","problem","fix"],"additionalProperties":false}}},"required":["verdict","reasons","findings"],"additionalProperties":false}`

// ReviewFinding is one structured issue identified by a reviewer.
type ReviewFinding struct {
	Severity string `json:"severity"` // "blocker" | "nit"
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Problem  string `json:"problem"`
	Fix      string `json:"fix"`
}

type reviewOutput struct {
	Verdict   string          `json:"verdict"`
	Reasons   []string        `json:"reasons"`
	Remaining []string        `json:"remaining,omitempty"`
	Findings  []ReviewFinding `json:"findings,omitempty"`
}

type reconcileOutput struct {
	Verdict  string          `json:"verdict"`
	Reasons  []string        `json:"reasons"`
	Findings []ReviewFinding `json:"findings"`
}

// ReviewOutcome records one reviewer's (or reconciler's) result for a review round.
type ReviewOutcome struct {
	Reviewer  string          `json:"reviewer"`
	Lens      string          `json:"lens,omitempty"`
	Model     string          `json:"model"`
	Verdict   string          `json:"verdict"` // PASS/REVISE/SPLIT/ESCALATE or out string
	CostUSD   float64         `json:"cost_usd"`
	Round     int             `json:"round"`
	Out       string          `json:"out,omitempty"`
	Err       string          `json:"err,omitempty"`
	Reasons   []string        `json:"reasons,omitempty"`
	Findings  []ReviewFinding `json:"findings,omitempty"`
	Nits      []ReviewFinding `json:"nits,omitempty"`
	Remaining []string        `json:"remaining,omitempty"`
	StatsID   string          `json:"stats_id,omitempty"`
}

func validateReviewFindings(findings []ReviewFinding) error {
	for i, f := range findings {
		if f.Severity != "blocker" && f.Severity != "nit" {
			return fmt.Errorf("finding[%d].severity must be blocker or nit, got %q", i, f.Severity)
		}
		if strings.TrimSpace(f.Path) == "" {
			return fmt.Errorf("finding[%d].path must not be empty", i)
		}
		if f.Line < 1 {
			return fmt.Errorf("finding[%d].line must be >= 1, got %d", i, f.Line)
		}
		if strings.TrimSpace(f.Problem) == "" {
			return fmt.Errorf("finding[%d].problem must not be empty", i)
		}
		if strings.TrimSpace(f.Fix) == "" {
			return fmt.Errorf("finding[%d].fix must not be empty", i)
		}
	}
	return nil
}

func splitFindings(findings []ReviewFinding) (blockers, nits []ReviewFinding) {
	for _, f := range findings {
		if f.Severity == "blocker" {
			blockers = append(blockers, f)
		} else {
			nits = append(nits, f)
		}
	}
	return blockers, nits
}

func validateReviewOutput(out reviewOutput) error {
	if err := validateReviewFindings(out.Findings); err != nil {
		return err
	}
	blockers, _ := splitFindings(out.Findings)
	switch out.Verdict {
	case "PASS":
		if len(blockers) > 0 {
			return fmt.Errorf("PASS verdict cannot contain blocker findings (%d found)", len(blockers))
		}
	case "REVISE":
		// Legacy compatibility: allow REVISE with no findings array when reasons is non-empty.
		if len(blockers) == 0 && (len(out.Findings) > 0 || len(out.Reasons) == 0) {
			return fmt.Errorf("REVISE verdict requires at least one blocker finding")
		}
	}
	return nil
}

func canonicalFindingKey(f ReviewFinding) string {
	return fmt.Sprintf("%s|%s|%d|%s|%s",
		f.Severity,
		strings.TrimSpace(f.Path),
		f.Line,
		strings.TrimSpace(f.Problem),
		strings.TrimSpace(f.Fix),
	)
}

func blockerIdentityKey(f ReviewFinding) string {
	return fmt.Sprintf("%s|%d|%s",
		strings.TrimSpace(f.Path),
		f.Line,
		strings.TrimSpace(f.Problem),
	)
}

func dedupeAndSortFindings(in []ReviewFinding) []ReviewFinding {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]ReviewFinding, 0, len(in))
	for _, f := range in {
		k := canonicalFindingKey(f)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		if out[i].Severity != out[j].Severity {
			return out[i].Severity < out[j].Severity
		}
		if out[i].Problem != out[j].Problem {
			return out[i].Problem < out[j].Problem
		}
		return out[i].Fix < out[j].Fix
	})
	return out
}

func dedupeStringsKeepOrder(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func formatFindingLine(reviewer, lens string, f ReviewFinding) string {
	tag := ""
	if lens != "" {
		tag = "[" + lens + "] "
	} else if reviewer != "" && reviewer != "reviewer" {
		tag = "[" + reviewer + "] "
	}
	return fmt.Sprintf("%s%s:%d %s — %s", tag, f.Path, f.Line, f.Problem, f.Fix)
}

func review(r *Run) Out {
	if len(r.Profile.Review.Reviewers) == 0 {
		return reviewLegacy(r)
	}
	return reviewPanel(r)
}

func reviewDispatchInputs(r *Run) (string, map[string]string) {
	c := r.Ctx
	extra := taskText(c) + "\nChecks: all passed. Judge any WARN lines in the check slot."
	if c.LastRevise != "" {
		extra += "\nRe-review: inspect the entire PR delta against base (not only recent changes) and confirm each requested change in the feedback slot was made."
	}
	if c.IsRevision {
		extra += "\nRevision review: inspect the entire PR delta against base and confirm the human directives in the human_notes slot were addressed."
	}
	untrusted := map[string]string{
		"summary":  c.Summary,
		"evidence": c.Evidence,
		"check":    c.CheckOut,
		"feedback": c.LastRevise,
		"diff":     c.Diff,
	}
	if notes := formatHumanNotes(r); notes != "" {
		untrusted["human_notes"] = notes
	}
	return extra, untrusted
}

func reviewLegacy(r *Run) Out {
	c := r.Ctx
	extra, untrusted := reviewDispatchInputs(r)
	var res reviewOutput
	if o := agentPrompt(r, Review, dispatchInput(r, Review, extra, untrusted), &res); o != Ok {
		_ = r.UpdateRecord(func(rec *RunRecord) { rec.ReviewedTree = "" })
		return o
	}
	if err := validateReviewOutput(res); err != nil {
		c.rejected = err.Error()
		r.Event(map[string]any{"event": "invalid-result", "err": c.rejected})
		_ = r.UpdateRecord(func(rec *RunRecord) { rec.ReviewedTree = "" })
		return Invalid
	}
	blockers, nits := splitFindings(res.Findings)
	nits = dedupeAndSortFindings(nits)
	c.ReviewNits = nits
	c.ReviewVerdict = res.Verdict
	c.ReviewOutcomes = []ReviewOutcome{{
		Reviewer:  "reviewer",
		Model:     stepModel(r.Profile, r.Step(Review)),
		Verdict:   res.Verdict,
		CostUSD:   c.Cost,
		Round:     c.Rounds,
		Out:       Ok.String(),
		Reasons:   res.Reasons,
		Findings:  blockers,
		Nits:      nits,
		Remaining: res.Remaining,
	}}
	out := applyReviewResultWithFindings(r, res.Verdict, res.Reasons, res.Remaining, blockers)
	return finalizeReviewTree(r, out)
}

func reviewPanel(r *Run) Out {
	c := r.Ctx
	rp := r.Profile.Review
	quorum := rp.Quorum
	if quorum <= 0 {
		quorum = len(rp.Reviewers)
	}
	maxParallel := rp.MaxParallel
	if maxParallel <= 0 {
		maxParallel = min(3, len(rp.Reviewers))
	}
	if maxParallel > 3 {
		maxParallel = 3
	}

	extra, untrusted := reviewDispatchInputs(r)
	step := r.Step(Review)
	items := make([]agentWorkItem, len(rp.Reviewers))
	workerNames := make([]string, len(rp.Reviewers))
	for i, rev := range rp.Reviewers {
		model := rev.Model
		if model == "" {
			model = stepModel(r.Profile, step)
		}
		in := dispatchInput(r, Review, extra, untrusted)
		in.Role = "reviewer"
		in.Lens = rev.Lens
		workerNames[i] = rev.Name
		items[i] = agentWorkItem{
			ID: rev.Name,
			Spec: agentSpec{
				State:    Review,
				Name:     rev.Name,
				Role:     "reviewer",
				Lens:     rev.Lens,
				Model:    model,
				Schema:   step.Schema,
				Edit:     false,
				LimitUSD: r.Profile.SessionLimit,
				Parallel: true,
			},
			Input: &in,
		}
	}

	writePanelStatus(r, workerNames)
	results := runParallel(r, items, maxParallel)
	if r.Budget != nil {
		snap := r.Budget.Snapshot()
		c.Cost, c.CostUnknown = snap.Spent, snap.Unknown
	}

	outcomes := make([]ReviewOutcome, len(items))
	for i, wr := range results {
		spec := items[i].Spec
		outcome := ReviewOutcome{
			Reviewer: spec.Name,
			Lens:     spec.Lens,
			Model:    spec.Model,
			CostUSD:  wr.Cost,
			Round:    c.Rounds,
			Out:      wr.Out.String(),
			StatsID:  wr.StatsID,
		}
		if wr.Err != nil {
			outcome.Err = wr.Err.Error()
		}
		if wr.Out == Ok {
			var parsed reviewOutput
			if err := json.Unmarshal(wr.Value, &parsed); err != nil {
				outcome.Out = Invalid.String()
				outcome.Err = err.Error()
			} else if err := validateReviewOutput(parsed); err != nil {
				outcome.Out = Invalid.String()
				outcome.Err = err.Error()
			} else {
				blockers, nits := splitFindings(parsed.Findings)
				outcome.Verdict = parsed.Verdict
				outcome.Reasons = parsed.Reasons
				outcome.Findings = dedupeAndSortFindings(blockers)
				outcome.Nits = dedupeAndSortFindings(nits)
				outcome.Remaining = dedupeStringsKeepOrder(parsed.Remaining)
			}
		}
		if outcome.Verdict == "" {
			outcome.Verdict = outcome.Out
		}
		outcomes[i] = outcome
		r.Event(map[string]any{
			"event":    "review-reviewer",
			"reviewer": outcome.Reviewer,
			"lens":     outcome.Lens,
			"model":    outcome.Model,
			"verdict":  outcome.Verdict,
			"cost_usd": outcome.CostUSD,
			"round":    outcome.Round,
			"out":      outcome.Out,
			"findings": len(outcome.Findings),
			"nits":     len(outcome.Nits),
			"stats_id": outcome.StatsID,
		})
	}

	agg := aggregateReview(outcomes, quorum, c.Partial)
	var reconcileOutcome *ReviewOutcome

	// runAgentTree already seeds r.Ctx.rejected for each panel worker on retry, so do not
	// append it to extra/in.Preamble here (that would duplicate the notice). Clear it once
	// the panel reaches a valid non-Invalid decision so stale rejection text never leaks
	// into reconcile or subsequent steps like Execute.
	if agg.needsReconcile {
		c.rejected = ""
		if rp.ReconcileModel == "" {
			agg.out = Escalate
			agg.verdict = "ESCALATE"
			agg.reasons = []string{"review-conflict-unreconciled: multiple reviewers issued conflicting REVISE directives and no reconcile_model is configured"}
			r.Event(map[string]any{"event": "review-conflict", "reconciled": false, "reason": "no reconcile_model"})
		} else {
			recOut, recResult, recFeedback, recReasons := runReviewReconcile(r, outcomes, agg.blockers)
			reconcileOutcome = &recResult
			if recOut == Fail {
				agg.out = Fail
				agg.verdict = "REVISE"
				agg.reasons = recReasons
				agg.feedback = recFeedback
			} else {
				agg.out = Escalate
				agg.verdict = "ESCALATE"
				agg.reasons = recReasons
				agg.feedback = ""
			}
		}
	}

	c.ReviewOutcomes = outcomes
	c.ReviewNits = agg.nits
	c.ReviewVerdict = agg.verdict
	c.Verdict = strings.Join(agg.reasons, "; ")

	if len(agg.nits) > 0 {
		r.Event(map[string]any{
			"event": "review-nits",
			"round": c.Rounds,
			"nits":  agg.nits,
		})
	}

	switch agg.out {
	case Pass:
		c.rejected = ""
		c.Partial = len(agg.remaining) > 0
		if c.Partial {
			c.Feedback = "- " + strings.Join(agg.remaining, "\n- ")
		}
	case Fail:
		c.rejected = ""
		c.Feedback = agg.feedback
		c.LastRevise = agg.feedback
	case Split:
		c.rejected = ""
		c.Feedback = "review (SPLIT):\n- " + strings.Join(agg.reasons, "\n- ")
	case Invalid:
		c.rejected = agg.errMsg
	case OverBudget, Timeout:
		r.Event(map[string]any{"event": "review-fail-closed", "out": agg.out.String(), "reason": agg.errMsg})
	case Escalate:
		c.rejected = ""
		if agg.errMsg != "" {
			r.Event(map[string]any{"event": "review-fail-closed", "out": agg.out.String(), "reason": agg.errMsg})
		}
	}

	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.Reviewers = outcomes
		rec.ReviewVerdict = agg.verdict
		rec.ReviewQuorum = quorum
		rec.ReviewNits = agg.nits
		rec.Reconcile = reconcileOutcome
	})

	r.Event(map[string]any{
		"event":          "review-panel",
		"round":          c.Rounds,
		"quorum":         quorum,
		"verdict":        agg.verdict,
		"out":            agg.out.String(),
		"blockers":       len(agg.blockers),
		"nits":           len(agg.nits),
		"candidate_tree": recordCandidateTree(r),
	})

	return finalizeReviewTree(r, agg.out)
}

func recordCandidateTree(r *Run) string {
	if r == nil {
		return ""
	}
	r.recordMu.RLock()
	defer r.recordMu.RUnlock()
	if r.Record == nil {
		return ""
	}
	return r.Record.CandidateTree
}

func writePanelStatus(r *Run, workers []string) {
	if r == nil {
		return
	}
	scratch := r.scratchDir
	issue := r.ID.Issue
	if r.Ctx != nil {
		if r.Ctx.Scratch != "" {
			scratch = r.Ctx.Scratch
		}
		if r.Ctx.Issue > 0 {
			issue = r.Ctx.Issue
		}
	}
	if scratch == "" {
		return
	}
	_ = writeJSONAtomic(filepath.Join(scratch, "status.json"), map[string]any{
		"issue":   issue,
		"state":   "review",
		"workers": workers,
		"updated": time.Now().Format(time.RFC3339),
	}, true)
}

type reviewAggregation struct {
	out            Out
	verdict        string
	reasons        []string
	remaining      []string
	blockers       []ReviewFinding
	nits           []ReviewFinding
	feedback       string
	errMsg         string
	needsReconcile bool
}

func aggregateReview(outcomes []ReviewOutcome, quorum int, executorPartial bool) reviewAggregation {
	var agg reviewAggregation

	// Precedence 1: OverBudget and Cancelled always fail closed immediately.
	for _, o := range outcomes {
		if o.Out == OverBudget.String() {
			agg.out = OverBudget
			agg.verdict = OverBudget.String()
			agg.errMsg = fmt.Sprintf("reviewer %s over budget", o.Reviewer)
			return agg
		}
	}
	for _, o := range outcomes {
		if o.Out == Cancelled.String() {
			agg.out = Cancelled
			agg.verdict = Cancelled.String()
			agg.errMsg = fmt.Sprintf("reviewer %s cancelled", o.Reviewer)
			return agg
		}
	}

	// Partition into valid (ok) and non-ok (timeout/invalid/other) outcomes.
	var valid []ReviewOutcome
	var firstTimeout, firstInvalid *ReviewOutcome
	for i := range outcomes {
		o := outcomes[i]
		if o.Out == Ok.String() {
			valid = append(valid, o)
			continue
		}
		if o.Out == Timeout.String() {
			if firstTimeout == nil {
				firstTimeout = &outcomes[i]
			}
		} else if firstInvalid == nil {
			firstInvalid = &outcomes[i]
		}
	}

	// Precedence 2: Quorum check (fail closed with Timeout -> Invalid -> Escalate).
	if len(valid) < quorum {
		if firstTimeout != nil {
			agg.out = Timeout
			agg.verdict = Timeout.String()
			agg.errMsg = fmt.Sprintf("reviewer %s timed out", firstTimeout.Reviewer)
			return agg
		}
		if firstInvalid != nil {
			agg.out = Invalid
			agg.verdict = Invalid.String()
			agg.errMsg = firstInvalid.Err
			if agg.errMsg == "" {
				agg.errMsg = fmt.Sprintf("reviewer %s failed (%s)", firstInvalid.Reviewer, firstInvalid.Out)
			}
			return agg
		}
		agg.out = Escalate
		agg.verdict = "ESCALATE"
		agg.errMsg = fmt.Sprintf("review below quorum: %d/%d valid", len(valid), quorum)
		agg.reasons = []string{agg.errMsg}
		return agg
	}

	var allNits []ReviewFinding
	for _, o := range valid {
		allNits = append(allNits, o.Nits...)
	}
	agg.nits = dedupeAndSortFindings(allNits)

	// Precedence 3: Any ESCALATE -> Escalate.
	var escalateReasons []string
	for _, o := range valid {
		if o.Verdict == "ESCALATE" {
			escalateReasons = append(escalateReasons, o.Reasons...)
		}
	}
	if len(escalateReasons) > 0 || hasVerdict(valid, "ESCALATE") {
		agg.out = Escalate
		agg.verdict = "ESCALATE"
		agg.reasons = dedupeStringsKeepOrder(escalateReasons)
		return agg
	}

	// Precedence 4: SPLIT handling (all SPLIT -> Split; mixed SPLIT -> Escalate).
	splitCount := 0
	var splitReasons []string
	for _, o := range valid {
		if o.Verdict == "SPLIT" {
			splitCount++
			splitReasons = append(splitReasons, o.Reasons...)
		}
	}
	if splitCount > 0 {
		if splitCount == len(valid) {
			agg.out = Split
			agg.verdict = "SPLIT"
			agg.reasons = dedupeStringsKeepOrder(splitReasons)
			return agg
		}
		agg.out = Escalate
		agg.verdict = "ESCALATE"
		agg.errMsg = "mixed SPLIT and non-SPLIT review verdicts"
		agg.reasons = append([]string{agg.errMsg}, dedupeStringsKeepOrder(splitReasons)...)
		return agg
	}

	// Precedence 5: Any REVISE -> Fail (or reconcile on conflicting fixes for the same blocker).
	var reviseOutcomes []ReviewOutcome
	for _, o := range valid {
		if o.Verdict == "REVISE" {
			reviseOutcomes = append(reviseOutcomes, o)
		}
	}
	if len(reviseOutcomes) > 0 {
		var allBlockers []ReviewFinding
		var blockerLines []string
		var legacyReasons []string
		for _, o := range reviseOutcomes {
			for _, f := range o.Findings {
				allBlockers = append(allBlockers, f)
				blockerLines = append(blockerLines, formatFindingLine(o.Reviewer, o.Lens, f))
			}
			if len(o.Findings) == 0 && len(o.Reasons) > 0 {
				legacyReasons = append(legacyReasons, o.Reasons...)
			}
		}

		agg.blockers = dedupeAndSortFindings(allBlockers)
		if hasConflictingBlockers(reviseOutcomes) {
			agg.needsReconcile = true
			return agg
		}

		agg.out = Fail
		agg.verdict = "REVISE"
		var lines []string
		if len(agg.blockers) > 0 {
			lines = dedupeStringsKeepOrder(blockerLines)
		} else {
			lines = dedupeStringsKeepOrder(legacyReasons)
		}
		agg.reasons = lines
		agg.feedback = "review (REVISE):\n- " + strings.Join(lines, "\n- ")
		return agg
	}

	// Precedence 6: All PASS.
	var passReasons, remaining []string
	for _, o := range valid {
		passReasons = append(passReasons, o.Reasons...)
		remaining = append(remaining, o.Remaining...)
	}
	remaining = dedupeStringsKeepOrder(remaining)
	if executorPartial && len(remaining) == 0 {
		agg.out = Invalid
		agg.verdict = Invalid.String()
		agg.errMsg = "executor reported partial work: PASS must list the remaining work in remaining"
		return agg
	}
	agg.out = Pass
	agg.verdict = "PASS"
	agg.reasons = dedupeStringsKeepOrder(passReasons)
	agg.remaining = remaining
	return agg
}

func hasVerdict(outcomes []ReviewOutcome, v string) bool {
	for _, o := range outcomes {
		if o.Verdict == v {
			return true
		}
	}
	return false
}

func hasConflictingBlockers(reviseOutcomes []ReviewOutcome) bool {
	seenFix := make(map[string]string)
	for _, o := range reviseOutcomes {
		for _, f := range o.Findings {
			if f.Severity != "blocker" {
				continue
			}
			key := blockerIdentityKey(f)
			fix := strings.Join(strings.Fields(strings.TrimSpace(f.Fix)), " ")
			if prev, exists := seenFix[key]; exists && prev != fix {
				return true
			}
			seenFix[key] = fix
		}
	}
	return false
}

func runReviewReconcile(r *Run, outcomes []ReviewOutcome, inputBlockers []ReviewFinding) (Out, ReviewOutcome, string, []string) {
	c := r.Ctx
	var b strings.Builder
	for _, o := range outcomes {
		if o.Verdict != "REVISE" {
			continue
		}
		fmt.Fprintf(&b, "Reviewer %s (lens=%s, model=%s):\n", o.Reviewer, o.Lens, o.Model)
		for _, f := range o.Findings {
			fmt.Fprintf(&b, "- [%s] %s:%d problem=%q fix=%q\n", f.Severity, f.Path, f.Line, f.Problem, f.Fix)
		}
		b.WriteString("\n")
	}

	spec := agentSpec{
		State:    Review,
		Name:     "review.reconcile",
		Role:     "reviewer-reconcile",
		Model:    r.Profile.Review.ReconcileModel,
		Schema:   reconcileSchema,
		Edit:     false,
		LimitUSD: r.Profile.SessionLimit,
	}
	res := runAgentInput(r, spec, PromptInput{
		State:     Review,
		Role:      "reviewer-reconcile",
		Preamble:  "Reconcile conflicting REVISE blocker findings from the review panel.",
		Untrusted: map[string]string{"findings": strings.TrimSpace(b.String())},
	})
	if r.Budget != nil {
		snap := r.Budget.Snapshot()
		c.Cost, c.CostUnknown = snap.Spent, snap.Unknown
	}
	recOutcome := ReviewOutcome{
		Reviewer: spec.Name,
		Model:    spec.Model,
		CostUSD:  res.Cost,
		Round:    c.Rounds,
		Out:      res.Out.String(),
		StatsID:  res.StatsID,
	}
	if res.Err != nil {
		recOutcome.Err = res.Err.Error()
	}
	if res.Out != Ok {
		recOutcome.Verdict = res.Out.String()
		r.Event(map[string]any{"event": "review-reconcile", "out": res.Out.String(), "err": recOutcome.Err, "stats_id": res.StatsID})
		return Escalate, recOutcome, "", []string{"reconcile failed (" + res.Out.String() + ")"}
	}
	var parsed reconcileOutput
	if err := json.Unmarshal(res.Value, &parsed); err != nil {
		recOutcome.Verdict = Invalid.String()
		recOutcome.Err = err.Error()
		r.Event(map[string]any{"event": "review-reconcile", "out": "invalid", "err": err.Error(), "stats_id": res.StatsID})
		return Escalate, recOutcome, "", []string{"reconcile output invalid JSON"}
	}
	if err := validateReviewFindings(parsed.Findings); err != nil {
		recOutcome.Verdict = Invalid.String()
		recOutcome.Err = err.Error()
		r.Event(map[string]any{"event": "review-reconcile", "out": "invalid", "err": err.Error(), "stats_id": res.StatsID})
		return Escalate, recOutcome, "", []string{"reconcile findings invalid: " + err.Error()}
	}
	recOutcome.Verdict = parsed.Verdict
	recOutcome.Reasons = parsed.Reasons
	recOutcome.Findings = dedupeAndSortFindings(parsed.Findings)
	r.Event(map[string]any{
		"event":    "review-reconcile",
		"verdict":  parsed.Verdict,
		"cost_usd": res.Cost,
		"findings": len(parsed.Findings),
		"stats_id": res.StatsID,
	})
	if parsed.Verdict == "ESCALATE" {
		return Escalate, recOutcome, "", dedupeStringsKeepOrder(parsed.Reasons)
	}
	if err := validateReconciledFindings(inputBlockers, parsed.Findings); err != nil {
		recOutcome.Err = err.Error()
		r.Event(map[string]any{"event": "review-conflict", "reconciled": false, "err": err.Error()})
		return Escalate, recOutcome, "", []string{"reconcile rejected: " + err.Error()}
	}
	merged := dedupeAndSortFindings(parsed.Findings)
	lines := make([]string, 0, len(merged))
	for _, f := range merged {
		lines = append(lines, formatFindingLine("reconcile", "", f))
	}
	feedback := "review (REVISE):\n- " + strings.Join(lines, "\n- ")
	return Fail, recOutcome, feedback, dedupeStringsKeepOrder(parsed.Reasons)
}

func validateReconciledFindings(inputs, outputs []ReviewFinding) error {
	inKeys := make(map[string]bool, len(inputs))
	for _, f := range inputs {
		inKeys[blockerIdentityKey(f)] = true
	}
	outKeys := make(map[string]bool, len(outputs))
	for _, f := range outputs {
		if f.Severity != "blocker" {
			return fmt.Errorf("reconcile output must contain only blocker findings")
		}
		k := blockerIdentityKey(f)
		if !inKeys[k] {
			return fmt.Errorf("reconcile introduced new finding %s:%d %q", f.Path, f.Line, f.Problem)
		}
		outKeys[k] = true
	}
	for k := range inKeys {
		if !outKeys[k] {
			return fmt.Errorf("reconcile dropped input blocker %q", k)
		}
	}
	return nil
}

// applyReviewResult applies a reviewer verdict to Ctx and returns the step's outcome.
func applyReviewResult(r *Run, verdict string, reasons, remaining []string) Out {
	return applyReviewResultWithFindings(r, verdict, reasons, remaining, nil)
}

func applyReviewResultWithFindings(r *Run, verdict string, reasons, remaining []string, blockers []ReviewFinding) Out {
	c := r.Ctx
	c.Verdict = strings.Join(reasons, "; ")
	switch verdict {
	case "PASS":
		// An executor "partial" must never be silently cleared: a PASS with no remaining list
		// fails validation, preserving Partial so the retry must list what is still open.
		if c.Partial && len(remaining) == 0 {
			c.rejected = "executor reported partial work: PASS must list the remaining work in remaining"
			r.Event(map[string]any{"event": "invalid-result", "err": c.rejected})
			return Invalid
		}
		// Otherwise the reviewer's list wins: open items after a "done" get a follow-up.
		c.Partial = len(remaining) > 0
		if c.Partial {
			c.Feedback = "- " + strings.Join(remaining, "\n- ")
		}
		return Pass
	case "SPLIT":
		c.Feedback = "review (SPLIT):\n- " + strings.Join(reasons, "\n- ")
		return Split
	case "ESCALATE":
		return Escalate
	}
	if len(blockers) > 0 {
		lines := make([]string, 0, len(blockers))
		for _, b := range blockers {
			lines = append(lines, formatFindingLine("", "", b))
		}
		c.Feedback = "review (REVISE):\n- " + strings.Join(lines, "\n- ")
		c.LastRevise = c.Feedback
	} else {
		c.Feedback = "review (REVISE):\n- " + strings.Join(reasons, "\n- ")
		c.LastRevise = "- " + strings.Join(reasons, "\n- ")
	}
	return Fail
}

func finalizeReviewTree(r *Run, out Out) Out {
	c := r.Ctx
	if out == Pass {
		var candidate string
		r.recordMu.RLock()
		if r.Record != nil {
			candidate = r.Record.CandidateTree
		}
		r.recordMu.RUnlock()
		if c.Branch != "" {
			if err := checkRunBranch(r); err != nil {
				c.Feedback = "branch changed during review: " + err.Error()
				_ = r.UpdateRecord(func(rec *RunRecord) { rec.CandidateTree = ""; rec.ReviewedTree = "" })
				r.Event(map[string]any{"event": "review-tree-mismatch", "err": err.Error()})
				return Fail
			}
		}
		treeNow, err := r.Sh(c.Repo, "git", "write-tree")
		treeNow = strings.TrimSpace(treeNow)
		if candidate == "" || err != nil || treeNow != candidate {
			c.Feedback = "candidate tree changed or missing during review; re-check required"
			_ = r.UpdateRecord(func(rec *RunRecord) {
				rec.CandidateTree = ""
				rec.ReviewedTree = ""
				rec.DiffArtifact = ""
				rec.DiffHash = ""
			})
			r.Event(map[string]any{"event": "review-tree-mismatch", "candidate_tree": candidate, "actual_tree": treeNow})
			return Fail
		}
		_ = r.UpdateRecord(func(rec *RunRecord) {
			rec.ReviewedTree = candidate
		})
		r.Event(map[string]any{"event": "review-pass", "candidate_tree": candidate, "reviewed_tree": candidate})
	} else {
		_ = r.UpdateRecord(func(rec *RunRecord) { rec.ReviewedTree = "" })
	}
	return out
}
