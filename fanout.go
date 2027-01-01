package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// agentSpec is an immutable per-worker request constructed before execution or fan-out.
type agentSpec struct {
	State    State
	Name     string  // unique worker id/slug, e.g. reviewer name or "review.reconcile"
	Role     string  // prompt role filename (defaults to steps[State].Role)
	Lens     string  // "", "correctness", "contracts", "simplicity", "security"
	Model    string  // resolved provider/model; must match modelRe
	Schema   string  // JSON result schema to validate against
	Edit     bool    // false for every parallel/review worker
	Tools    string  // optional explicit --tools override (e.g. Distill)
	LimitUSD float64 // requested per-session cap; 0 => Profile.SessionLimit
	Parallel bool    // true when running under runParallel (writes status/<worker>.json)
	UnitID   string  // optional unit id for parallel Investigate sessions
	Slots    *slots  // optional concurrency semaphore shared across callers
}

// agentResult is the isolated outcome of one worker execution.
type agentResult struct {
	ID      string          // spec.Name (or unique worker id)
	Out     Out             // Ok / Invalid / Timeout / OverBudget / Blocked / Cancelled
	Value   json.RawMessage // validated JSON object; nil unless Out == Ok
	Cost    float64         // reported cost in USD
	Unknown bool            // native usage was incomplete/missing
	Err     error           // validation/process/provider error (nil on Ok)
	StatsID string          // id of the Stats line written for this attempt
}

// agentWorkItem is one read-only parallel unit.
type agentWorkItem struct {
	ID     string
	Spec   agentSpec
	Prompt string
	Input  *PromptInput // optional; when nil, Prompt is used as Preamble
}

// agentWorkResult echoes input order; len(results) == len(items).
type agentWorkResult struct {
	ID string
	agentResult
}

func validateAgentSpec(r *Run, spec agentSpec) (agentSpec, error) {
	step := steps[spec.State]
	if r != nil {
		step = r.Step(spec.State)
	}
	if spec.Name == "" {
		spec.Name = step.Name
	}
	if strings.TrimSpace(spec.Name) == "" {
		return spec, fmt.Errorf("agentSpec.Name is required")
	}
	if strings.ContainsAny(spec.Name, `/\`) || strings.Contains(spec.Name, "..") {
		return spec, fmt.Errorf("agentSpec.Name %q contains invalid path characters", spec.Name)
	}
	if spec.Role == "" {
		spec.Role = step.Role
	}
	if spec.Role == "" {
		return spec, fmt.Errorf("agentSpec.Role is required for state %s", spec.State)
	}
	if spec.Lens != "" && !validReviewLens(spec.Lens) {
		return spec, fmt.Errorf("invalid agentSpec.Lens %q", spec.Lens)
	}
	if spec.Model == "" && r != nil {
		spec.Model = stepModel(r.Profile, step)
	}
	if spec.Model == "" || !modelRe.MatchString(spec.Model) {
		return spec, fmt.Errorf("invalid agentSpec.Model %q", spec.Model)
	}
	if spec.Schema == "" {
		spec.Schema = step.Schema
	}
	if strings.TrimSpace(spec.Schema) == "" {
		return spec, fmt.Errorf("agentSpec.Schema is required")
	}
	return spec, nil
}

// runParallel executes read-only agentWorkItems concurrently up to limit and returns results in input order.
func runParallel(r *Run, items []agentWorkItem, limit int) []agentWorkResult {
	results := make([]agentWorkResult, len(items))
	if len(items) == 0 {
		return results
	}
	if limit <= 0 {
		limit = 1
	}
	rootCtx := context.Background()
	if r != nil && r.Root != nil {
		rootCtx = r.Root
	}

	seen := make(map[string]bool, len(items))
	launchable := make([]bool, len(items))
	for i, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			results[i] = agentWorkResult{
				ID: item.ID,
				agentResult: agentResult{
					ID:  item.ID,
					Out: Invalid,
					Err: fmt.Errorf("empty work item id at index %d", i),
				},
			}
			continue
		}
		if seen[id] {
			results[i] = agentWorkResult{
				ID: item.ID,
				agentResult: agentResult{
					ID:  item.ID,
					Out: Invalid,
					Err: fmt.Errorf("duplicate work id %q", id),
				},
			}
			continue
		}
		seen[id] = true
		if item.Spec.Edit {
			results[i] = agentWorkResult{
				ID: item.ID,
				agentResult: agentResult{
					ID:  item.ID,
					Out: Invalid,
					Err: fmt.Errorf("runParallel requires read-only agentSpec (Edit=false) for %q", id),
				},
			}
			continue
		}
		launchable[i] = true
	}

	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, item := range items {
		if !launchable[i] {
			continue
		}
		wg.Add(1)
		go func(idx int, it agentWorkItem) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					results[idx] = agentWorkResult{
						ID: it.ID,
						agentResult: agentResult{
							ID:  it.ID,
							Out: Invalid,
							Err: fmt.Errorf("worker %q panicked: %v", it.ID, rec),
						},
					}
				}
			}()
			select {
			case <-rootCtx.Done():
				results[idx] = agentWorkResult{
					ID: it.ID,
					agentResult: agentResult{
						ID:  it.ID,
						Out: Cancelled,
						Err: rootCtx.Err(),
					},
				}
				return
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()

			if rootCtx.Err() != nil {
				results[idx] = agentWorkResult{
					ID: it.ID,
					agentResult: agentResult{
						ID:  it.ID,
						Out: Cancelled,
						Err: rootCtx.Err(),
					},
				}
				return
			}

			spec := it.Spec
			if spec.Name == "" {
				spec.Name = it.ID
			}
			spec.Parallel = true
			if spec.Slots != nil {
				spec.Slots.acquire()
				defer spec.Slots.release()
			}

			var res agentResult
			if it.Input != nil {
				in := *it.Input
				in.State = spec.State
				if in.Role == "" {
					in.Role = spec.Role
				}
				if in.Lens == "" {
					in.Lens = spec.Lens
				}
				res = runAgentInput(r, spec, in)
			} else {
				res = runAgent(r, spec, it.Prompt)
			}
			results[idx] = agentWorkResult{ID: it.ID, agentResult: res}
		}(i, item)
	}
	wg.Wait()
	return results
}
