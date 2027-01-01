package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var commandPrefix = regexp.MustCompile(`^[a-zA-Z0-9_./~-]+(?: [a-zA-Z0-9_./~-]+)*$`)

// providerRetryWaits are the pauses before each rerun of a session whose provider could not be
// reached. A rerun starts a fresh session, as the state machine's own Invalid rerun does, but does
// not count as a visit, so one network blip cannot end the run.
var providerRetryWaits = []time.Duration{30 * time.Second, 2 * time.Minute}

func agent(r *Run, state State, prompt string, out any) Out {
	return agentPrompt(r, state, PromptInput{State: state, Preamble: prompt}, out)
}

func agentPrompt(r *Run, state State, in PromptInput, out any) Out {
	in.State = state
	tree, err := compileRunPrompt(r, in)
	if err != nil {
		r.Event(map[string]any{"event": "agent-error", "state": r.Step(state).Name, "err": err.Error()})
		return Invalid
	}
	return agentTree(r, tree, out)
}

func agentTree(r *Run, tree PromptTree, out any) Out {
	step := r.Step(tree.State)
	spec := agentSpec{
		State:    tree.State,
		Name:     step.Name,
		Role:     step.Role,
		Model:    stepModel(r.Profile, step),
		Schema:   tree.Schema,
		Edit:     step.Edit,
		LimitUSD: r.Profile.SessionLimit,
	}
	if spec.Schema == "" {
		spec.Schema = step.Schema
	}
	if r.Ctx != nil && r.Ctx.rejected != "" {
		tree.User = withRejection(tree.User, r.Ctx.rejected) // the retry after an invalid answer is told what was wrong
	}
	res := runAgentTree(r, spec, tree)
	if r != nil && r.Budget != nil && r.Ctx != nil {
		snap := r.Budget.Snapshot()
		r.Ctx.Cost, r.Ctx.CostUnknown = snap.Spent, snap.Unknown
	}
	if res.Out == Ok {
		if r.Ctx != nil {
			r.Ctx.rejected = ""
		}
		if out != nil && len(res.Value) > 0 {
			if err := json.Unmarshal(res.Value, out); err != nil {
				if r.Ctx != nil {
					r.Ctx.rejected = err.Error()
				}
				return Invalid
			}
		}
		return Ok
	}
	if res.Out == Invalid && res.Err != nil && r.Ctx != nil {
		r.Ctx.rejected = res.Err.Error()
	}
	return res.Out
}

func runAgent(r *Run, spec agentSpec, prompt string) agentResult {
	return runAgentInput(r, spec, PromptInput{
		State:    spec.State,
		Role:     spec.Role,
		Lens:     spec.Lens,
		Preamble: prompt,
	})
}

func runAgentInput(r *Run, spec agentSpec, in PromptInput) agentResult {
	validated, err := validateAgentSpec(r, spec)
	if err != nil {
		if r != nil {
			r.Event(map[string]any{"event": "agent-error", "state": r.Step(spec.State).Name, "worker": spec.Name, "err": err.Error()})
		}
		return agentResult{ID: spec.Name, Out: Invalid, Err: err}
	}
	spec = validated
	step := steps[spec.State]
	if r != nil {
		step = r.Step(spec.State)
	}
	step.Role = spec.Role
	step.Schema = spec.Schema
	step.Edit = spec.Edit
	in.State = spec.State
	in.Step = step
	in.Role = spec.Role
	in.Lens = spec.Lens
	tree, err := compileRunPrompt(r, in)
	if err != nil {
		if r != nil {
			r.Event(map[string]any{"event": "agent-error", "state": step.Name, "worker": spec.Name, "err": err.Error()})
		}
		return agentResult{ID: spec.Name, Out: Invalid, Err: err}
	}
	return runAgentTree(r, spec, tree)
}

func runAgentTree(r *Run, spec agentSpec, tree PromptTree) agentResult {
	validated, err := validateAgentSpec(r, spec)
	if err != nil {
		return agentResult{ID: spec.Name, Out: Invalid, Err: err}
	}
	spec = validated
	baseUser := tree.User
	rejected := ""
	rootCtx := context.Background()
	if r != nil && r.Root != nil {
		rootCtx = r.Root
	}
	for try := 0; ; try++ {
		attemptTree := tree
		attemptTree.User = withRejection(baseUser, rejected)
		res, unreachable := agentSession(r, spec, attemptTree)
		if res.Out == Invalid && res.Err != nil {
			rejected = res.Err.Error()
		}
		if !unreachable || try == len(providerRetryWaits) {
			return res
		}
		if r != nil {
			r.Event(map[string]any{
				"event":  "agent-retry",
				"state":  r.Step(spec.State).Name,
				"worker": spec.Name,
				"wait":   providerRetryWaits[try].String(),
			})
		}
		select {
		case <-time.After(providerRetryWaits[try]):
		case <-rootCtx.Done():
			return res
		}
	}
}

// withRejection appends the reason the previous answer was rejected, if there was one.
func withRejection(prompt, rejected string) string {
	if rejected == "" {
		return prompt
	}
	return prompt + "\n\nYour previous answer was rejected: " + rejected + ". Return the corrected JSON object."
}

func agentSession(r *Run, spec agentSpec, tree PromptTree) (result agentResult, unreachable bool) {
	var stateSpan *span
	if r != nil && r.Telemetry != nil && r.Telemetry.currentParent() == nil {
		step := r.Step(spec.State)
		stateSpan = r.startStateSpan(step.Name, spanMeta{Model: spec.Model})
		defer func() {
			stateSpan.end(map[string]any{"result": result.Out.String(), "ok": result.Out == Ok, "worker": spec.Name})
		}()
	}
	var transcript *agentTranscript
	if r != nil && r.Profile.Transcripts {
		var err error
		// Transcripts are diagnostics, on by default: a capture failure is logged and never
		// changes the step's outcome, so a paid-for result is not thrown away.
		transcript, err = newTranscriptFor(r, spec)
		if err != nil {
			r.Event(map[string]any{"event": "transcript-error", "worker": spec.Name, "err": err.Error()})
			transcript = nil
		} else {
			defer func() {
				if err := transcript.finish(result.Out); err != nil {
					r.Event(map[string]any{"event": "transcript-error", "path": transcript.dir, "worker": spec.Name, "err": err.Error()})
				}
			}()
		}
	}
	return piAgentSpec(r, spec, tree, transcript)
}

func process(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	name, args = agentCommand(name, args)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process.Pid, syscall.SIGKILL) }
	// A descendant holding a pipe must not keep an otherwise exited session alive.
	cmd.WaitDelay = time.Second
	return cmd
}

type boundedOutput struct {
	bytes.Buffer
	limit int
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if b.Len()+n > b.limit {
		remaining := max(0, b.limit-b.Len())
		b.Buffer.Write(p[:remaining])
		return n, fmt.Errorf("output exceeds %d bytes", b.limit)
	}
	return b.Buffer.Write(p)
}

func cleanAgentEnv(p Profile) []string {
	var env []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		switch k {
		case "SM_RESOLVED_CONFIG", "JIRA_API_TOKEN", "JIRA_USER_EMAIL", "BASH_ENV", "ENV":
			continue
		}
		if p.Management.Mode == "service" {
			switch k {
			case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
				continue
			}
		}
		env = append(env, entry)
	}
	return env
}

func checkCommand(r *Run, dir, command string, env ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.Root, time.Duration(r.Profile.TimeoutMinutes*float64(time.Minute)))
	defer cancel()
	cmd := process(ctx, dir, shellPath(), "-c", command)
	// The run's own SM_* settings (SM_BUDGET, SM_PUBLISH, ...) are not the project's: a check that reads
	// them (agent-sm's own suite does) judges the base differently under a run. Callers pass what checks get.
	for _, e := range cleanAgentEnv(r.Profile) {
		if !strings.HasPrefix(e, "SM_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	output := &boundedOutput{limit: 4 << 20}
	cmd.Stdout, cmd.Stderr = output, output
	sp := r.startSubphase("checkCommand", spanMeta{})
	err := cmd.Run()
	spExtra := map[string]any{"command": command, "ok": err == nil}
	if err != nil {
		spExtra["err"] = err.Error()
	}
	sp.end(spExtra)
	ev := map[string]any{"event": "check-command", "command": command, "ok": err == nil}
	if err != nil {
		ev["err"] = err.Error()
	}
	r.Event(ev)
	return output.String(), err
}

func verifyTestReports(dir string, patterns []string) error {
	for _, pattern := range patterns {
		files, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil || len(files) == 0 {
			return fmt.Errorf("required test report %q missing", pattern)
		}
		for _, path := range files {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			var report struct {
				XMLName  xml.Name `xml:"TestRun"`
				Counters struct {
					Total    int `xml:"total,attr"`
					Executed int `xml:"executed,attr"`
					Passed   int `xml:"passed,attr"`
				} `xml:"ResultSummary>Counters"`
			}
			if err := xml.Unmarshal(b, &report); err != nil {
				return fmt.Errorf("invalid TRX %s: %w", path, err)
			}
			n := report.Counters
			if n.Executed == 0 || n.Executed != n.Total || n.Passed != n.Executed {
				return fmt.Errorf("required test report %s: total=%d executed=%d passed=%d", path, n.Total, n.Executed, n.Passed)
			}
		}
	}
	return nil
}
