// agent-sm: a state machine drives the work; agents only run inside single steps.
// The code decides what happens next from each step's returned Out, never the agent.
//
// usage: agent-sm <repo-dir> <issue-number> [--from <state>]
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed prompts/*.md prompts/generic/*.md
var promptFS embed.FS

// Unit is one investigation session's share of the work.
type Unit struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Points    []string `json:"points"`
	DependsOn []string `json:"depends_on,omitempty"` // unit ids this unit waits for
	Parallel  bool     `json:"parallel,omitempty"`   // opt-in flag for concurrent execution
}

type State int

const (
	Prepare State = iota
	Plan
	Investigate
	Execute
	Check
	Review
	Publish
	numStates
	// Summarize is an agent step outside the graph: followUp runs it to shorten a follow-up body.
	Summarize = numStates
	// Diagnose is an agent step outside the graph: the page runs it on a failed run's logs to say why.
	Diagnose = numStates + 1
	// Resolve is an agent step outside the graph: publish runs it when the rebase conflicts.
	Resolve = numStates + 2
	// Distill is an agent step outside the graph: proposes Field Guide rule updates from curated session evidence.
	Distill  = numStates + 3
	numSteps = numStates + 4
)

func (s State) String() string { return steps[s].Name }

type Out int

const (
	Ok Out = iota
	Blocked
	Pass
	Fail
	Direct     // planner: no investigation needed, go straight to execute
	More       // investigate: this unit is done, another unit remains
	Split      // too large for one PR: follow-up needed
	Escalate   // a human must decide
	Invalid    // agent output missing or off-schema
	Timeout    // agent session killed at SM_TIMEOUT
	OverBudget // agent session stopped by its budget (SM_BUDGET, or what is left of SM_RUN_BUDGET)
	Cancelled  // run stopped by SIGINT or SIGTERM
	ReReview   // publish rebase/conflict resolution modified the reviewed tree
	numOuts
)

var outNames = [numOuts]string{"ok", "blocked", "pass", "fail", "direct", "more", "split", "escalate", "invalid", "timeout", "over-budget", "cancelled", "re-review"}

func (o Out) String() string { return outNames[o] }

// Every way the pipeline can end. Declared in one place on purpose.
type Exit string

const (
	Ready     Exit = "ready"     // branch is local, checks pass, reviewer said PASS
	GaveUp    Exit = "gave-up"   // blocked, too many fix rounds, a timed-out session, or the budget is spent
	Errored   Exit = "errored"   // setup failed or agent output stayed invalid
	SplitExit Exit = "split"     // too large: the issue gets a comment asking for sub-issues
	Escalated Exit = "escalated" // a human must decide
	Stopped   Exit = "stopped"   // SIGINT or SIGTERM
)

// StepEffects classifies the side effects a Step may perform.
type StepEffects uint8

const (
	EffectReadOnly       StepEffects = 1 << iota // Read-only inspection or local checks
	EffectAgent                                  // Invokes an LLM agent session
	EffectWorkspace                              // Mutates files or git state in the worktree
	EffectTrackerPublish                         // Mutates remote git/PR/issue tracker state
)

// Has reports whether all flags in mask are set on e.
func (e StepEffects) Has(mask StepEffects) bool {
	return e&mask != 0
}

// String formats StepEffects as a pipe-separated label (e.g. "Agent|Workspace").
func (e StepEffects) String() string {
	if e == 0 {
		return "none"
	}
	var parts []string
	if e&EffectReadOnly != 0 {
		parts = append(parts, "ReadOnly")
	}
	if e&EffectAgent != 0 {
		parts = append(parts, "Agent")
	}
	if e&EffectWorkspace != 0 {
		parts = append(parts, "Workspace")
	}
	if e&EffectTrackerPublish != 0 {
		parts = append(parts, "TrackerPublish")
	}
	return strings.Join(parts, "|")
}

// Step declares one state in one place: what runs, what it may return and, for an agent step,
// its role prompt, output schema, tool allow list and model.
type Step struct {
	Name    string
	Run     func(*Run) Out
	Outs    []Out // results outside this set panic; next() is tested against it
	Effects StepEffects
	// Agent steps only (Role != ""):
	Role   string // prompts/<Role>.md
	Schema string // JSON schema of the result; must match the struct the step decodes into
	Model  string // default model; SM_MODEL_<STATE> (e.g. SM_MODEL_PLAN=haiku) or the page's choice overrides
	Edit   bool   // the step may edit files
	Tools  string // optional explicit pi --tools override; empty uses default
}

// Read-only shell commands every agent step may run, so a batched call is not denied for an `ls`.
const shRead = "Bash(grep:*),Bash(head:*),Bash(tail:*),Bash(ls:*),Bash(cat:*),Bash(wc:*),Bash(sed:*),Bash(awk:*),Bash(cut:*),Bash(sort:*),Bash(echo:*),Bash(cd:*),Bash(test:*)"

// defaultProbePython is the py-desmume interpreter the legacy prompts name for runtime probes.
// SM_PROBE_PYTHON replaces it (prompts and allow list alike), e.g. for a venv elsewhere or
// Windows' Scripts\python.exe layout.
const defaultProbePython = "~/venvs/desmume/bin/python"

func probePython(p Profile) string {
	if !p.Legacy {
		return defaultProbePython
	}
	if v := os.Getenv("SM_PROBE_PYTHON"); v != "" {
		return v
	}
	return defaultProbePython
}

// shProbe is what a legacy probe run needs: the probe interpreter and a few shell helpers.
func shProbe(p Profile) string {
	return "Bash(" + probePython(p) + ":*),Bash(python3:*),Bash(python:*),Bash(export:*),Bash(mkdir:*),Bash(sha1sum:*),Bash(shasum:*)"
}

// stepModel is the model a step runs on: SM_MODEL_<STATE> if set, else the step's default.
func stepModel(p Profile, st Step) string {
	return p.model(st)
}

var steps [numSteps]Step

func init() { // not a composite literal at package level: the step functions refer back to steps
	steps = [numSteps]Step{
		Prepare: {Name: "prepare", Run: prepare, Outs: []Out{Ok, Blocked, Fail}, Effects: EffectReadOnly | EffectWorkspace},
		Plan: {Name: "plan", Run: plan, Outs: []Out{Ok, Direct, Blocked, Split, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent,
			Role:    "planner", Model: piDecisionModel,
			Schema: `{"type":"object","properties":{"status":{"enum":["plan","blocked"]},"objective":{"type":"string"},"points":{"type":"array","items":{"type":"string"}},"points_derived":{"type":"boolean"},"files":{"type":"array","items":{"type":"string"},"minItems":1},"verification":{"type":"string"},"needs_investigation":{"type":"boolean"},"fits_one_pr":{"type":"boolean"},"units":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"title":{"type":"string"},"points":{"type":"array","items":{"type":"string"}},"depends_on":{"type":"array","items":{"type":"string"}},"parallel":{"type":"boolean"}},"required":["id","title","points"],"additionalProperties":false},"maxItems":12}},"required":["status","objective","points","points_derived","files","verification","needs_investigation","fits_one_pr","units"],"additionalProperties":false}`},
		Investigate: {Name: "investigate", Run: investigate, Outs: []Out{Ok, More, Blocked, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent,
			Role:    "investigator", Model: "anthropic/claude-sonnet-5-5", // deepseek-v4.1-flash gave invalid JSON (run #612)
			Schema: `{"type":"object","properties":{"status":{"enum":["evidence","blocked"]},"evidence":{"type":"string"},"handoff":{"type":"string"}},"required":["status","evidence"],"additionalProperties":false}`},
		Execute: {Name: "execute", Run: execute, Outs: []Out{Ok, Blocked, Fail, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent | EffectWorkspace,
			Role:    "executor", Model: piWorkModel,
			Schema: `{"type":"object","properties":{"status":{"enum":["done","partial","blocked"]},"summary":{"type":"string"}},"required":["status","summary"],"additionalProperties":false}`,
			Edit:   true},
		Check: {Name: "check", Run: check, Outs: []Out{Pass, Fail}, Effects: EffectReadOnly},
		Review: {Name: "review", Run: review, Outs: []Out{Pass, Fail, Split, Escalate, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent,
			Role:    "reviewer", Model: piDecisionModel,
			Schema: reviewSchema},
		Publish: {Name: "publish", Run: publish, Outs: []Out{Ok, Blocked, Fail, Cancelled, ReReview}, Effects: EffectWorkspace | EffectTrackerPublish},
		Summarize: {Name: "summarize", Outs: []Out{Ok, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent,
			Role:    "summarizer", Model: piWorkModel,
			Schema: `{"type":"object","properties":{"body":{"type":"string"}},"required":["body"],"additionalProperties":false}`},
		Diagnose: {Name: "diagnose", Outs: []Out{Ok, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent,
			Role:    "auditor", Model: piDecisionModel,
			Schema: `{"type":"object","properties":{"cause":{"type":"string"},"fix":{"type":"string"},"kind":{"enum":["bug","follow-up"]},"title":{"type":"string"},"body":{"type":"string"}},"required":["cause","fix","kind","title","body"],"additionalProperties":false}`},
		Resolve: {Name: "resolve", Outs: []Out{Ok, Blocked, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent | EffectWorkspace,
			Role:    "resolver", Model: piWorkModel, // merging two edits of one file is a small text job
			Schema: `{"type":"object","properties":{"status":{"enum":["resolved","blocked"]},"summary":{"type":"string"}},"required":["status","summary"],"additionalProperties":false}`,
			Edit:   true},
		Distill: {Name: "distill", Outs: []Out{Ok, Invalid, Timeout, OverBudget, Cancelled},
			Effects: EffectAgent,
			Role:    "distiller", Model: piDecisionModel,
			Tools:  "read,grep,find,ls",
			Schema: `{"type":"object","properties":{"status":{"enum":["proposals","none","blocked"]},"proposals":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"target":{"type":"string"},"action":{"enum":["add","update","remove"]},"rationale":{"type":"string"},"evidence":{"type":"array","items":{"type":"string"},"minItems":1},"proposed_text":{"type":"string"}},"required":["id","target","action","rationale","evidence","proposed_text"],"additionalProperties":false}}},"required":["status","proposals"],"additionalProperties":false}`},
	}
	var schema map[string]any
	var proposal map[string]any
	json.Unmarshal([]byte(steps[Plan].Schema), &schema)
	json.Unmarshal([]byte(workPlanSchema), &proposal)
	schema["properties"].(map[string]any)["issue_plan"] = proposal
	b, _ := json.Marshal(schema)
	steps[Plan].Schema = string(b)
}

const (
	maxExecute = 3  // execute runs before giving up
	maxInvalid = 2  // runs of one state before invalid output becomes errored
	maxPlan    = 2  // plan runs: the first, and one re-plan after a blocked execute
	maxUnits   = 12 // hard cap on investigation units per plan (prompts/planner.md)
)

type Next struct {
	State State
	Exit  Exit // non-empty means the run is over
}

func goTo(s State) Next { return Next{State: s} }
func done(e Exit) Next  { return Next{Exit: e} }

// next is the whole transition table. visits counts how many times each state has run.
func next(s State, o Out, visits [numStates]int) Next {
	fix := func() Next {
		if visits[Execute] >= maxExecute {
			return done(GaveUp)
		}
		return goTo(Execute)
	}
	if o == Invalid {
		if visits[s] < maxInvalid {
			return goTo(s)
		}
		return done(Errored)
	}
	if o == Cancelled {
		return done(Stopped)
	}
	if o == Timeout || o == OverBudget { // never rerun: the same session would spend the same again
		return done(GaveUp)
	}
	switch s {
	case Prepare:
		switch o {
		case Ok:
			return goTo(Plan)
		case Blocked: // handled elsewhere: closed, or another attempt's PR is open
			return done(GaveUp)
		case Fail:
			return done(Errored)
		}
	case Plan:
		switch o {
		case Ok:
			return goTo(Investigate)
		case Direct:
			return goTo(Execute)
		case Blocked:
			return done(GaveUp)
		case Split:
			return done(SplitExit)
		}
	case Investigate:
		switch o {
		case Ok:
			return goTo(Execute)
		case More:
			return goTo(Investigate)
		case Blocked:
			return done(GaveUp)
		}
	case Execute:
		switch o {
		case Ok:
			return goTo(Check)
		case Blocked: // plan is the step that sets the file list, the usual blocker
			if visits[Plan] < maxPlan {
				return goTo(Plan)
			}
			return done(GaveUp)
		case Fail:
			return done(Errored)
		}
	case Check:
		switch o {
		case Pass:
			return goTo(Review)
		case Fail:
			return fix()
		}
	case Review:
		switch o {
		case Pass:
			return goTo(Publish)
		case Fail:
			return fix()
		case Split:
			return done(SplitExit)
		case Escalate:
			return done(Escalated)
		}
	case Publish:
		switch o {
		case Ok:
			return done(Ready)
		case Blocked: // handled elsewhere while this run worked
			return done(GaveUp)
		case Fail:
			return done(Errored)
		case ReReview:
			return goTo(Check)
		}
	}
	panic(fmt.Sprintf("no transition for state=%v out=%v", s, o))
}

// Ctx is the typed data steps pass to each other.
type Ctx struct {
	Repo             string
	Issue            int
	IssueRef         *IssueRef `json:"issue_ref,omitempty"`
	Title            string
	Body             string
	Evidence         string // investigate -> execute
	Feedback         string // check/review failure -> next execute
	LastRevise       string // review REVISE -> next review, which confirms each item was done
	CheckOut         string // check -> review: what the passing checks printed (WARN lines)
	CheckFail        string `json:"-"` // the failing check's whole output; Feedback keeps only its tail
	Diff             string // check -> review
	Summary          string // execute -> review
	Scratch          string // outside the repo
	Ghidra           string // ghidra project copy, or "none"
	Level            string // SM_PUBLISH: "", "pr" or "merge"
	Verdict          string // reviewer reasons
	rejected         string // why the last answer failed validation; the retry is told (not saved to ctx.json)
	Rounds           int    // execute runs so far
	Objective        string // plan -> everyone
	Points           []string
	PointsDerived    bool     // the planner derived the points; publish posts them on the issue
	Files            []string // plan -> check (scope gate), execute, review
	Verification     string
	Merged           bool   // publish merged the PR
	PR               string // the PR number publish opened, for the follow-up note
	CommitSHA        string `json:"commit_sha,omitempty"` // final commit SHA from publish
	Partial          bool   // the last execute said "partial"; the PASS review then sets it from its remaining list, and the run files a follow-up when true
	Units            []Unit // plan -> investigate: one session per unit, each sized for about 30 minutes
	UnitIdx          int
	CompletedUnits   map[string]bool `json:"completed_units,omitempty"`
	Handoff          string          // notes earlier units leave for later ones
	BlockedUnits     int
	Cost             float64 // known pi usage in USD
	CostUnknown      int     // sessions without complete native usage
	RunBudget        float64 // native SM_RUN_LIMIT; 0 disables the run limit
	Export           string  // prepare -> dispatch: whether the Ghidra export is usable, with its STAMP
	Base             string
	Branch           string
	IssueURL         string
	JiraKey          string
	Proposal         *WorkPlan
	ManagementError  string
	Comments         string
	IsRevision       bool            `json:"is_revision,omitempty"`
	AllowScopeChange bool            `json:"allow_scope_change,omitempty"`
	BaseRefName      string          `json:"base_ref_name,omitempty"`
	PriorCost        float64         `json:"prior_cost,omitempty"`
	PriorCostUnknown int             `json:"prior_cost_unknown,omitempty"`
	ReviewOutcomes   []ReviewOutcome `json:"review_outcomes,omitempty"`
	ReviewNits       []ReviewFinding `json:"review_nits,omitempty"`
	ReviewVerdict    string          `json:"review_verdict,omitempty"`
}

// EffectiveIssueRef returns the canonical IssueRef for c, falling back to GitHub integer Issue.
func (c *Ctx) EffectiveIssueRef() IssueRef {
	if c == nil {
		return IssueRef{}
	}
	if c.IssueRef != nil && !c.IssueRef.IsZero() {
		return c.IssueRef.Normalized()
	}
	if c.Issue > 0 {
		return GitHubIssueRef(c.Issue)
	}
	return IssueRef{}
}

// gitOutput runs git with stdout separated from stderr, so warnings never pollute -z path lists.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// Stats is one agent session's measurements, appended as a JSON line to SM_STATS
// (default stats.jsonl under the run history) and echoed in the step log.
type Stats struct {
	T             string         `json:"t"` // when the session ended, so history can be queried by time
	ID            string         `json:"id,omitempty"`
	RunID         string         `json:"run_id,omitempty"`
	Attempt       int            `json:"attempt"`
	Worker        string         `json:"worker,omitempty"`
	Reviewer      string         `json:"reviewer,omitempty"`
	Lens          string         `json:"lens,omitempty"`
	Round         int            `json:"round,omitempty"`
	Verdict       string         `json:"verdict,omitempty"`
	PromptHash    string         `json:"prompt_hash,omitempty"`
	Visit         int            `json:"visit,omitempty"`
	Repo          string         `json:"repo"` // which repository the run was in; one stats file holds them all
	Provider      string         `json:"provider,omitempty"`
	UsageUnknown  bool           `json:"usage_unknown,omitempty"`
	Credits       *float64       `json:"credits,omitempty"`
	Issue         int            `json:"issue"`
	State         string         `json:"state"`
	SessionID     string         `json:"session_id"`
	Model         string         `json:"model"`
	ToolsListed   []string       `json:"tools_listed"`
	MCP           []string       `json:"mcp_servers"`
	ToolCalls     map[string]int `json:"tool_calls"`
	Denials       int            `json:"permission_denials"`
	DeniedTools   map[string]int `json:"denied_tools"`  // tool name -> times denied
	DeniedSample  []string       `json:"denied_sample"` // first few attempts, truncated
	Turns         int            `json:"turns"`
	DurationMs    int            `json:"duration_ms"`
	CostUSD       float64        `json:"cost_usd,omitempty"`
	InputTokens   int            `json:"input_tokens"`
	OutputTokens  int            `json:"output_tokens"`
	CacheCreation int            `json:"cache_creation_tokens"`
	CacheRead     int            `json:"cache_read_tokens"`
	BashCmds      map[string]int `json:"bash_commands"` // command word(s) -> times run
	Killed        bool           `json:"killed"`        // timed out or stopped: the cost above is unknown (reported as 0)
	Outcome       string         `json:"outcome"`       // ok, invalid, timeout or over-budget
	Unit          string         `json:"unit"`
	OK            bool           `json:"ok"`
	Result        string         `json:"result"` // the structured output, first 1500 bytes
}

// statsFile is SM_STATS, or one stats file under the run history so every working directory shares it.
func statsFile() string {
	if p := os.Getenv("SM_STATS"); p != "" {
		return p
	}
	return filepath.Join(scratchRoot(), "stats.jsonl")
}

// builtin turns an allow list like "Read,Bash(git log:*)" into the tool names "Read,Bash".
func builtin(allow string) string {
	seen := map[string]bool{}
	var names []string
	for _, a := range strings.Split(allow, ",") {
		n, _, _ := strings.Cut(strings.TrimSpace(a), "(")
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	return strings.Join(names, ",")
}

func issueText(c *Ctx) string {
	return fmt.Sprintf("Issue #%d: %s\n\n%s", c.Issue, c.Title, c.Body)
}

func prepare(r *Run) Out {
	c := r.Ctx
	if out, err := r.Sh(c.Repo, "git", "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
		r.Event(map[string]any{"event": "prepare", "err": "working tree not clean"})
		return Fail
	}
	out, err := r.Sh(c.Repo, "gh", "issue", "view", strconv.Itoa(c.Issue), "--json", "title,body,url")
	var iss struct{ Title, Body, URL string }
	if err != nil || json.Unmarshal([]byte(out), &iss) != nil {
		r.Event(map[string]any{"event": "prepare", "err": "gh issue view failed", "out": tail(out, 500)})
		return Fail
	}
	c.Title, c.Body = iss.Title, iss.Body
	c.IssueURL = iss.URL
	meta, err := issueMetadata(c.Body)
	if err != nil {
		r.Event(map[string]any{"event": "prepare", "err": err.Error()})
		return Fail
	}
	if c.Base != "" && meta.Base != "" && c.Base != meta.Base {
		r.Event(map[string]any{"event": "prepare", "err": "issue base changed after worktree creation"})
		return Fail
	}
	c.Base = r.Profile.Base
	if meta.Base != "" {
		c.Base = meta.Base
	}
	c.JiraKey = meta.JiraKey
	if c.Branch != "" {
		if err := checkRunBranch(r); err != nil {
			r.Event(map[string]any{"event": "prepare", "err": err.Error()})
			return Fail
		}
	}
	if r.Profile.Jira.Mode == "actions" && c.JiraKey != "" {
		result := reconcileJira(r.Root, r.Profile, c)
		r.Event(map[string]any{"event": "jira", "result": result})
		if result.Status == "conflict" || result.Status == "blocked" {
			return Fail
		}
	}
	if r.Profile.Management.Mode == "service" {
		if err := manageRun(r, false, 0, "", false); err != nil {
			return Fail
		}
		if err := managedDependencies(r.Root, r.Profile, c.Repo, c.Issue); err != nil {
			r.Event(map[string]any{"event": "prepare", "err": err.Error()})
			return Fail
		}
		if err := managementContext(r); err != nil {
			r.Event(map[string]any{"event": "prepare", "err": err.Error()})
			return Fail
		}
	} else if err := githubDependencies(r.Root, r.Profile, c.Repo, c.Issue); err != nil {
		r.Event(map[string]any{"event": "prepare", "err": err.Error()})
		return Fail
	}
	for _, d := range dependencies(c.Body) {
		if st, err := r.Sh(c.Repo, "gh", "issue", "view", strconv.Itoa(d), "--json", "state", "--jq", ".state"); err != nil || strings.TrimSpace(st) != "CLOSED" {
			r.Event(map[string]any{"event": "prepare", "err": "dependency still open", "issue": d})
			return Fail
		}
	}
	if why := handledElsewhere(r); why != "" {
		r.Event(map[string]any{"event": "prepare", "stop": why})
		return Blocked
	}
	if c.Branch == "" {
		branch, _, err := nextIssueBranch(r.Root, r.Profile, c.Repo, c.Issue, "")
		if err != nil {
			r.Event(map[string]any{"event": "prepare", "err": err.Error()})
			return Fail
		}
		if strings.HasPrefix(c.Base, "origin/") {
			if out, err := r.Sh(c.Repo, "git", "fetch", "--", "origin", strings.TrimPrefix(c.Base, "origin/")); err != nil {
				r.Event(map[string]any{"event": "prepare", "err": "fetch base failed", "out": tail(out, 500)})
				return Fail
			}
		}
		if out, err := r.Sh(c.Repo, "git", "checkout", "-b", branch, c.Base); err != nil {
			r.Event(map[string]any{"event": "prepare", "err": "branch", "out": tail(out, 500)})
			return Fail
		}
		c.Branch = branch
		if attempt, ok := issueBranchAttempt(branch); ok {
			r.SyncAttempt(attempt)
		}
		r.AttemptID = branch
	}
	baseSHA, _ := r.Sh(c.Repo, "git", "rev-parse", "HEAD")
	baseSHA = strings.TrimSpace(baseSHA)
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.Base = c.Base
		rec.BaseSHA = baseSHA
		rec.Branch = c.Branch
	})
	r.Event(map[string]any{"event": "branch", "branch": c.Branch, "base": c.Base})
	// A base that already fails the checks would make every fix round fail on errors the issue
	// may not touch, so stop here. Nothing is filed: Diagnose on the run proposes the bug, and filing
	// it is the user's call (the check has failed falsely before). That bug's own run skips this test.
	if len(r.Profile.Checks) > 0 && !strings.Contains(c.Body, fixesBaseMarker) {
		passed := basePassedFile(r)
		if _, err := os.Stat(passed); passed != "" && err == nil {
			r.Event(map[string]any{"event": "prepare", "base_check": "skipped, this tree already passed"})
		} else if !checkList(r, baseChecks(r.Profile), baseReports(r.Profile)) {
			failed, whole := c.Feedback, c.CheckFail
			c.Feedback, c.CheckOut, c.CheckFail = "", "", ""
			if whole == "" { // no command ran (no checks, report missing): Feedback is all there is
				whole = failed
			}
			why := "base " + c.Base + baseFails
			if strings.HasPrefix(failed, checkNotRun) { // the base was never judged
				why = "base check could not run"
			}
			// The event keeps only the tail; the full output names the failing test, so keep it in the scratch dir.
			ev := map[string]any{"event": "prepare", "err": why, "out": tail(failed, 2000)}
			full := filepath.Join(c.Scratch, "base-check.log")
			if err := writeFileAtomic(full, []byte(whole), privateFileMode); err != nil {
				ev["full_out_err"] = err.Error() // a path that was not written would mislead the diagnosis
			} else {
				ev["full_out"] = full
			}
			r.Event(ev)
			return Fail
		} else if passed != "" {
			if err := writeFileAtomic(passed, nil, privateFileMode); err != nil {
				r.Event(map[string]any{"event": "artifact-error", "artifact": "base-passed", "err": err.Error()})
			}
		}
		c.CheckOut = ""
	}
	if r.Profile.Legacy {
		c.Export = exportState()
	}
	return Ok
}

// basePassedFile names the marker of a base that passed the checks: one per tree content and check list,
// so a new run on the same base skips the check. "" when the tree cannot be read.
// shortcut: ignores toolchain, links and SM_LINKS changes; add them to the key if a passed base ever goes stale.
func basePassedFile(r *Run) string {
	tree, err := r.Sh(r.Ctx.Repo, "git", "rev-parse", "HEAD^{tree}")
	if err != nil {
		return ""
	}
	key := sha256.Sum256([]byte(strings.TrimSpace(tree) + "\n" + strings.Join(baseChecks(r.Profile), "\n")))
	return filepath.Join(scratchRoot(), "base-passed", hex.EncodeToString(key[:16]))
}

// exportState checks the Ghidra export's STAMP once, so no agent spends a turn on it.
// SM_EXPORT overrides the directory (default ~/rescue-re/export).
func exportState() string {
	dir := os.Getenv("SM_EXPORT")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, "rescue-re", "export")
	}
	b, err := os.ReadFile(filepath.Join(dir, "STAMP"))
	if err != nil {
		return dir + " has no STAMP: it is unfinished or missing, do not use it"
	}
	return dir + " is ready, STAMP: " + oneLine(string(b), 200)
}

// dispatchInput builds the PromptInput for a pipeline agent step, keeping trusted
// dispatch text separate from delimited, capped untrusted slots.
func dispatchInput(r *Run, state State, extra string, untrusted map[string]string) PromptInput {
	return dispatchInputFor(r, state, "", extra, untrusted)
}

func dispatchInputFor(r *Run, state State, unitID, extra string, untrusted map[string]string) PromptInput {
	c := r.Ctx
	step := r.Step(state)
	project := ""
	if r.Profile.Legacy {
		project = fmt.Sprintf(" Ghidra copy: %s. Export: %s.", c.Ghidra, c.Export)
	}
	scratch := r.visibleScratchPathFor(state, unitID)
	preamble := fmt.Sprintf("Dispatch: you are the %s.%s Issue #%d. Scratch directory: %s.%s\n\nStart now.",
		step.Role, project, c.Issue, scratch, extra)
	slots := map[string]string{
		"issue":    issueText(c),
		"comments": c.Comments,
	}
	if agents := readAgentsMD(c.Repo); agents != "" {
		slots["agents"] = agents
	}
	for k, v := range untrusted {
		if v != "" {
			slots[k] = v
		}
	}
	return PromptInput{
		State:     state,
		Step:      step,
		Profile:   r.Profile,
		Preamble:  preamble,
		Untrusted: slots,
	}
}

type planResult struct {
	Status             string
	Objective          string
	Points             []string
	PointsDerived      bool `json:"points_derived"`
	Files              []string
	Verification       string
	NeedsInvestigation bool `json:"needs_investigation"`
	FitsOnePR          bool `json:"fits_one_pr"`
	Units              []Unit
	IssuePlan          *WorkPlan `json:"issue_plan"`
}

// validatePlanResult rejects a planner answer that could silently weaken the pipeline:
// no file scope, duplicate/empty unit ids, too many units, or an invalid issue proposal.
func validatePlanResult(r *planResult) error {
	if len(r.Files) == 0 {
		return fmt.Errorf("files must list at least one file")
	}
	if len(r.Units) > maxUnits {
		return fmt.Errorf("plan has %d units, over the %d-unit limit", len(r.Units), maxUnits)
	}
	seen := map[string]bool{}
	for _, u := range r.Units {
		id := strings.TrimSpace(u.ID)
		if id == "" {
			return fmt.Errorf("unit id must not be empty")
		}
		if seen[id] {
			return fmt.Errorf("duplicate unit id %q", id)
		}
		seen[id] = true
	}
	if err := validateUnitGraph(r.Units); err != nil {
		return err
	}
	if r.IssuePlan != nil && len(r.IssuePlan.Items) > 0 {
		if err := r.IssuePlan.validate(); err != nil {
			return fmt.Errorf("issue_plan: %w", err)
		}
	}
	return nil
}

func plan(r *Run) Out {
	c := r.Ctx
	var res planResult
	extra := ""
	untrusted := map[string]string{}
	if c.IsRevision {
		extra = " Revision plan: the work is already in the working tree on branch " + c.Branch +
			". Update objective, points, and files as needed to address the human directives in the human_notes slot. "
		if c.AllowScopeChange {
			extra += "Keep existing PR files in files and add any new files needed."
		} else {
			extra += "Scope changes are locked (--allow-scope-change was not set): keep files within the existing PR files; return blocked if another file is required."
		}
		if notes := formatHumanNotes(r); notes != "" {
			untrusted["human_notes"] = notes
		}
		if len(c.Files) > 0 {
			extra += " Current files: " + strings.Join(c.Files, ", ") + "."
		}
	} else if r.Rounds > 0 {
		extra = " Re-plan: the executor stopped as blocked, and its work is in the working tree. Fix the task so it can finish " +
			"(for example add the files it needs); return blocked if it cannot. See the summary slot for its report."
		untrusted["summary"] = c.Summary
	}
	if o := agentPrompt(r, Plan, dispatchInput(r, Plan, extra, untrusted), &res); o != Ok {
		return o
	}
	if res.IssuePlan != nil && len(res.IssuePlan.Items) == 0 { // an empty proposal means none: the planner's optional output must not fail the run
		res.IssuePlan = nil
	}
	if err := validatePlanResult(&res); err != nil {
		c.rejected = err.Error()
		event := "invalid-plan"
		if strings.HasPrefix(err.Error(), "issue_plan:") {
			event = "invalid-issue-plan"
		}
		r.Event(map[string]any{"event": event, "err": err.Error()})
		return Invalid
	}
	if r.Rounds > 0 && !c.IsRevision { // a re-plan starts fresh: findings, handoffs and old revise notes are stale
		c.UnitIdx, c.BlockedUnits = 0, 0
		c.CompletedUnits = nil
		c.Feedback = "your last session stopped as blocked and the task was re-planned. Its report:\n" + c.Summary
		c.Evidence, c.Handoff, c.LastRevise = "", "", ""
	}
	files := res.Files
	if c.IsRevision && len(c.Files) > 0 {
		if !c.AllowScopeChange {
			var widened []string
			for _, f := range res.Files {
				if !inScope(f, c.Files) {
					widened = append(widened, f)
				}
			}
			if len(widened) > 0 {
				r.Event(map[string]any{"event": "scope-change-refused", "files": widened, "allowed": c.Files})
				c.rejected = "cannot widen files without --allow-scope-change: " + strings.Join(widened, ", ")
				c.Feedback = c.rejected
				return Blocked
			}
			files = c.Files
		} else {
			combined := make([]string, 0, len(c.Files)+len(res.Files))
			combined = append(combined, c.Files...)
			combined = append(combined, res.Files...)
			files = dedupeStringsKeepOrder(combined)
		}
	}
	c.Objective, c.Points, c.PointsDerived, c.Files, c.Verification, c.Units = res.Objective, res.Points, res.PointsDerived, files, res.Verification, res.Units
	c.Proposal = res.IssuePlan
	_ = r.UpdateRecord(func(rec *RunRecord) { rec.ReviewedTree = "" })
	switch {
	case res.Status == "blocked":
		return Blocked
	case !res.FitsOnePR:
		c.Feedback = "Planner's breakdown:\n- " + strings.Join(res.Points, "\n- ") // the split comment's remaining work
		for _, u := range res.Units {
			c.Feedback += "\n- unit " + u.ID + ": " + u.Title
		}
		return Split
	case !res.NeedsInvestigation:
		return Direct
	}
	return Ok
}

func indexOfUnit(units []Unit, id string) int {
	for i, u := range units {
		if u.ID == id {
			return i
		}
	}
	return -1
}

// validateUnitGraph verifies that unit depends_on references are valid, non-duplicate, non-self, and acyclic.
func validateUnitGraph(units []Unit) error {
	for _, u := range units {
		seenDep := make(map[string]bool, len(u.DependsOn))
		for _, dep := range u.DependsOn {
			if dep == u.ID {
				return fmt.Errorf("unit %q cannot depend on itself", u.ID)
			}
			if seenDep[dep] {
				return fmt.Errorf("unit %q has duplicate dependency %q", u.ID, dep)
			}
			seenDep[dep] = true
			if indexOfUnit(units, dep) < 0 {
				return fmt.Errorf("unit %q depends on unknown unit %q", u.ID, dep)
			}
		}
	}
	waves := unitWaves(units)
	assigned := 0
	for _, w := range waves {
		assigned += len(w)
	}
	if assigned != len(units) {
		return fmt.Errorf("unit dependencies contain a cycle")
	}
	return nil
}

// unitWaves partitions unit indices into dependency waves, preserving ascending plan order within each wave.
// When any unit sets Parallel: true, Parallel: false units run alone in singleton waves while ready
// Parallel: true units batch together. When no unit sets Parallel: true, legacy dependency-wave grouping
// is preserved for backwards compatibility with existing plans and tests.
func unitWaves(units []Unit) [][]int {
	n := len(units)
	if n == 0 {
		return nil
	}
	hasParallelOptIn := false
	for _, u := range units {
		if u.Parallel {
			hasParallelOptIn = true
			break
		}
	}
	assigned := make([]bool, n)
	var waves [][]int
	remaining := n
	for remaining > 0 {
		var wave []int
		for i, u := range units {
			if assigned[i] {
				continue
			}
			ready := true
			for _, dep := range u.DependsOn {
				di := indexOfUnit(units, dep)
				if di < 0 || !assigned[di] {
					ready = false
					break
				}
			}
			if ready {
				wave = append(wave, i)
			}
		}
		if len(wave) == 0 {
			break // cycle or unresolved dependency
		}
		if hasParallelOptIn && len(wave) > 1 {
			if !units[wave[0]].Parallel {
				wave = wave[:1]
			} else {
				var par []int
				for _, idx := range wave {
					if units[idx].Parallel {
						par = append(par, idx)
					}
				}
				wave = par
			}
		}
		for _, idx := range wave {
			assigned[idx] = true
		}
		waves = append(waves, wave)
		remaining -= len(wave)
	}
	return waves
}

func unitSlotLimit(p Profile) int {
	if p.Concurrency > 0 {
		return p.Concurrency
	}
	return 1
}

type unitResult struct {
	Unit     Unit
	Status   string
	Evidence string
	Handoff  string
}

func isUnitDone(c *Ctx, idx int) bool {
	if c.CompletedUnits != nil {
		return c.CompletedUnits[c.Units[idx].ID]
	}
	return idx < c.UnitIdx
}

func mergeUnitResults(c *Ctx, results []unitResult) {
	handoffUpdated := false
	for _, res := range results {
		if res.Status == "blocked" {
			c.BlockedUnits++
			c.Evidence += fmt.Sprintf("\n\n## Unit %s BLOCKED\n%s", res.Unit.ID, res.Evidence)
		} else {
			c.Evidence += fmt.Sprintf("\n\n## Unit %s\n%s", res.Unit.ID, res.Evidence)
		}
		if res.Handoff != "" {
			c.Handoff += "\n- " + res.Unit.ID + ": " + res.Handoff
			handoffUpdated = true
		}
	}
	if handoffUpdated && c.Scratch != "" {
		_ = writeFileAtomic(filepath.Join(c.Scratch, "handoff.md"), []byte(c.Handoff), privateFileMode)
	}
}

func investigate(r *Run) Out {
	c := r.Ctx
	if len(c.Units) == 0 {
		var res struct {
			Status   string
			Evidence string
			Handoff  string
		}
		u := Unit{ID: "all", Title: c.Objective, Points: c.Points}
		extra := fmt.Sprintf(" Unit 1 of 1: %s (%s). Your points: %s. Objective: %s. This unit must fit about 30 minutes: stop when its points are answered; "+
			"if you cannot finish in that time, return what you have and say what is open.", u.ID, u.Title, strings.Join(u.Points, "; "), c.Objective)
		untrusted := map[string]string{}
		if c.Handoff != "" {
			untrusted["handoff"] = c.Handoff
		}
		if o := agentPrompt(r, Investigate, dispatchInput(r, Investigate, extra, untrusted), &res); o != Ok {
			return o
		}
		mergeUnitResults(c, []unitResult{{Unit: u, Status: res.Status, Evidence: res.Evidence, Handoff: res.Handoff}})
		if c.BlockedUnits >= 1 {
			return Blocked
		}
		return Ok
	}

	if c.UnitIdx < 0 || c.UnitIdx >= len(c.Units) {
		r.Event(map[string]any{"event": "invalid-unit-index", "index": c.UnitIdx, "units": len(c.Units)})
		return Blocked
	}

	waves := unitWaves(c.Units)
	var runIndices []int
	for _, wave := range waves {
		for _, idx := range wave {
			if !isUnitDone(c, idx) {
				runIndices = append(runIndices, idx)
			}
		}
		if len(runIndices) > 0 {
			break
		}
	}
	if len(runIndices) == 0 {
		r.Event(map[string]any{"event": "invalid-unit-index", "index": c.UnitIdx, "units": len(c.Units)})
		return Blocked
	}

	handoffSnapshot := c.Handoff
	step := r.Step(Investigate)
	limit := unitSlotLimit(r.Profile)
	slots := newSlots(limit)

	items := make([]agentWorkItem, len(runIndices))
	for wi, idx := range runIndices {
		u := c.Units[idx]
		extra := fmt.Sprintf(" Unit %d of %d: %s (%s). Your points: %s. Objective: %s. This unit must fit about 30 minutes: stop when its points are answered; "+
			"if you cannot finish in that time, return what you have and say what is open.", idx+1, len(c.Units), u.ID, u.Title, strings.Join(u.Points, "; "), c.Objective)
		untrusted := map[string]string{}
		if handoffSnapshot != "" {
			untrusted["handoff"] = handoffSnapshot
		}
		in := dispatchInputFor(r, Investigate, u.ID, extra, untrusted)
		items[wi] = agentWorkItem{
			ID: "unit-" + strconv.Itoa(idx),
			Spec: agentSpec{
				State:    Investigate,
				Name:     "unit-" + strconv.Itoa(idx),
				UnitID:   u.ID,
				Role:     step.Role,
				Model:    stepModel(r.Profile, step),
				Schema:   step.Schema,
				LimitUSD: r.Profile.SessionLimit,
				Slots:    slots,
			},
			Input: &in,
		}
	}

	rawResults := runParallel(r, items, limit)
	decoded := make([]unitResult, len(runIndices))
	for wi, raw := range rawResults {
		if raw.Out != Ok {
			return raw.Out // atomic wave: no merge or UnitIdx advance on failure
		}
		var res struct {
			Status   string
			Evidence string
			Handoff  string
		}
		if err := json.Unmarshal(raw.Value, &res); err != nil {
			if c != nil {
				c.rejected = err.Error()
			}
			return Invalid
		}
		decoded[wi] = unitResult{
			Unit:     c.Units[runIndices[wi]],
			Status:   res.Status,
			Evidence: res.Evidence,
			Handoff:  res.Handoff,
		}
	}

	mergeUnitResults(c, decoded)
	if c.CompletedUnits == nil {
		c.CompletedUnits = make(map[string]bool, len(c.Units))
		for i := 0; i < c.UnitIdx; i++ {
			c.CompletedUnits[c.Units[i].ID] = true
		}
	}
	for _, idx := range runIndices {
		c.CompletedUnits[c.Units[idx].ID] = true
	}
	c.UnitIdx = len(c.Units)
	for i, u := range c.Units {
		if !c.CompletedUnits[u.ID] {
			c.UnitIdx = i
			break
		}
	}

	switch {
	case c.UnitIdx < len(c.Units):
		return More
	case c.BlockedUnits >= max(1, len(c.Units)): // every unit blocked: nothing to go on
		return Blocked
	}
	return Ok
}

func taskText(c *Ctx) string {
	v := c.Verification
	if v == "" || v == "default" {
		v = "the program's checks (default or SM_CHECKS)"
	}
	return " Objective: " + c.Objective + ". Files you may touch: " + strings.Join(c.Files, ", ") +
		". Verification: " + v + ". Points: " + strings.Join(c.Points, "; ") + "."
}

func execute(r *Run) Out {
	c := r.Ctx
	if err := manageRun(r, true, 0, "Implementation started.", true); err != nil {
		return Fail // the service, not the task, is stuck: a re-plan would not help
	}
	_ = r.UpdateRecord(func(rec *RunRecord) { rec.ReviewedTree = "" })
	var res struct {
		Status  string
		Summary string
	}
	extra := taskText(c)
	untrusted := map[string]string{
		"evidence": c.Evidence,
		"feedback": c.Feedback,
	}
	if notes := formatHumanNotes(r); notes != "" {
		untrusted["human_notes"] = notes
	}
	if c.IsRevision {
		extra += "\n\nRevise: the work is already in the working tree. Address all human directives in the human_notes slot."
		if c.Feedback != "" {
			extra += " Also make every change listed in the feedback slot."
		}
	} else if c.Feedback != "" {
		extra += "\n\nRevise: the work is already in the working tree. Make every change listed in the feedback slot."
	}
	if o := agentPrompt(r, Execute, dispatchInput(r, Execute, extra, untrusted), &res); o != Ok {
		return o
	}
	c.Summary, c.Partial = res.Summary, res.Status == "partial"
	if res.Status == "blocked" {
		return Blocked
	}
	return Ok // done or partial: both go to check and review; the PR says "Close #N" either way
}

func runChecks(r *Run) bool {
	return checkList(r, r.Profile.Checks, r.Profile.TestReports)
}

// baseChecks are the checks prepare runs on the untouched base: base_checks when set, else all checks.
func baseChecks(p Profile) []string {
	if len(p.BaseChecks) > 0 {
		return p.BaseChecks
	}
	return p.Checks
}

// A subset may not write the required test reports, so only the full list demands them.
func baseReports(p Profile) []string {
	if len(p.BaseChecks) > 0 {
		return nil
	}
	return p.TestReports
}

const checkNotRun = "check could not run: "

func checkList(r *Run, checks, reports []string) bool {
	c := r.Ctx
	if len(checks) == 0 {
		c.Feedback = "no checks configured"
		return false
	}
	resultDir, err := os.MkdirTemp(c.Scratch, "checks-")
	if err != nil {
		c.Feedback = "cannot create check output directory: " + err.Error()
		return false
	}
	c.CheckOut, c.CheckFail = "", ""
	runCmd := checkCommand
	if r.Profile.ContainerChecks {
		runCmd = containerCheckCommand
	}
	for _, cmd := range checks {
		out, err := runCmd(r, c.Repo, cmd, "SM_CHECK_RESULTS="+resultDir, "SM_SCRATCH="+c.Scratch)
		if err != nil {
			c.CheckFail = "check failed: " + cmd + "\n" + out
			c.Feedback = "check failed: " + cmd + "\n" + tail(out, 4000)
			// No exit status means the command never ran to the end (start error, run cancelled): not a verdict on the code.
			if _, exited := err.(*exec.ExitError); !exited || r.Root.Err() != nil {
				c.Feedback = checkNotRun + cmd + ": " + err.Error() + "\n" + tail(out, 4000)
			}
			return false
		}
		c.CheckOut += "$ " + cmd + "\n" + ends(out, 500, 1000) + "\n"
	}
	if err := verifyTestReports(resultDir, reports); err != nil {
		c.Feedback = err.Error()
		return false
	}
	if len(r.Profile.QAScenarios) > 0 {
		qaResults, qaOK := runQAScenarios(r.Root, r.Profile, c.Repo, c.Scratch, nil)
		if evidence := FormatQAEvidenceForReview(qaResults); evidence != "" {
			c.CheckOut += evidence
			if !qaOK {
				c.CheckFail = evidence
				c.Feedback = "qa scenario failed\n" + tail(evidence, 4000)
				return false
			}
		}
	}
	return true
}

// ends keeps the start and the end of s: check-diff puts its WARN headers first, test runners their totals last.
func ends(s string, head, end int) string {
	if len(s) <= head+end {
		return s
	}
	return s[:head] + "\n[...]\n" + s[len(s)-end:]
}

// inScope: a staged path is allowed when it equals a listed file or lies under a listed directory.
func inScope(path string, files []string) bool {
	for _, f := range files {
		if path == f || strings.HasPrefix(path, strings.TrimSuffix(f, "/")+"/") {
			return true
		}
	}
	return false
}

// maxDiff is the largest staged diff put into the review dispatch, in bytes.
const maxDiff = 60000

// reviewDiff is the diff as the reviewer gets it: whole, or a note that says it was left out.
// A cut diff is never passed on.
func reviewDiff(diff, stat string) string {
	if len(diff) <= maxDiff {
		return diff
	}
	return fmt.Sprintf("NOT INCLUDED: the staged diff is %d bytes, over the %d-byte limit. Changed files:\n%s\n"+
		"Read every file's diff yourself with `git diff --cached -- <path>` before you judge.", len(diff), maxDiff, stat)
}

// parsePorcelainZ extracts every affected path from `git status --porcelain=v1 -z` output,
// including both destination and source paths for rename (R) and copy (C) entries.
func parsePorcelainZ(out string) map[string]bool {
	paths := map[string]bool{}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for i := 0; i < len(fields); i++ {
		entry := fields[i]
		if len(entry) < 4 {
			continue
		}
		x, y := entry[0], entry[1]
		path := entry[3:]
		if path != "" {
			paths[path] = true
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
			if i < len(fields) && fields[i] != "" {
				paths[fields[i]] = true
			}
		}
	}
	return paths
}

// worktreePaths lists every tracked, staged or untracked path that differs from HEAD.
func worktreePaths(c *Ctx) (map[string]bool, error) {
	out, err := gitOutput(c.Repo, "status", "--porcelain=v1", "-z", "-unormal")
	if err != nil {
		return map[string]bool{}, fmt.Errorf("git status --porcelain=v1 -z -unormal: %s", tail(out, 200))
	}
	return parsePorcelainZ(out), nil
}

// restorePaths reverts tracked paths to the index and removes untracked paths.
func restorePaths(r *Run, paths []string) error {
	c := r.Ctx
	for _, p := range paths {
		if _, err := r.Sh(c.Repo, "git", "ls-files", "--error-unmatch", "--", p); err == nil {
			if out, err := r.Sh(c.Repo, "git", "checkout", "--", p); err != nil {
				return fmt.Errorf("%s: %s", p, tail(out, 200))
			}
			continue
		}
		if err := os.Remove(filepath.Join(c.Repo, filepath.FromSlash(p))); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("%s: %v", p, err)
		}
	}
	return nil
}

func check(r *Run) Out {
	c := r.Ctx
	clearPins := func() {
		_ = r.UpdateRecord(func(rec *RunRecord) {
			rec.CandidateTree = ""
			rec.ReviewedTree = ""
			rec.DiffArtifact = ""
			rec.DiffHash = ""
		})
	}
	// Fail closed: an empty file list must never disable the scope gate.
	if len(c.Files) == 0 {
		c.Feedback = "the plan lists no files: refusing to check an unscoped diff"
		clearPins()
		return Fail
	}
	if c.Branch != "" {
		if err := checkRunBranch(r); err != nil {
			c.Feedback = err.Error()
			clearPins()
			return Fail
		}
	}
	// Formatting needs no judgment: fix it here instead of failing the format check and
	// spending an execute round. SM_FMT overrides; with SM_CHECKS set and no SM_FMT, nothing runs.
	fmtCmd := r.Profile.Format
	if fmtCmd != "" {
		before, _ := worktreePaths(c)
		if out, err := checkCommand(r, c.Repo, fmtCmd, "SM_SCRATCH="+c.Scratch); err != nil {
			c.Feedback = "formatter failed: " + fmtCmd + "\n" + tail(out, 4000)
			clearPins()
			return Fail
		}
		// The formatter can touch files outside the task's list. That is not the executor's
		// doing and must not loop execute: revert those edits and report them distinctly.
		after, _ := worktreePaths(c)
		var outside []string
		for p := range after {
			if !before[p] && !inScope(p, c.Files) {
				outside = append(outside, p)
			}
		}
		if len(outside) > 0 {
			sort.Strings(outside)
			if err := restorePaths(r, outside); err != nil {
				c.Feedback = "formatter changed files outside the task's list (" + strings.Join(outside, ", ") + ") and could not revert them: " + err.Error()
				clearPins()
				return Fail
			}
			msg := "formatter changed files outside the task's list and they were reverted: " + strings.Join(outside, ", ")
			r.Event(map[string]any{"event": "formatter-out-of-scope", "files": outside})
			c.Feedback = msg
		}
	}
	if out, err := r.Sh(c.Repo, "git", "add", "-A"); err != nil {
		c.Feedback = "git add failed: " + out
		clearPins()
		return Fail
	}
	candidate, err := r.Sh(c.Repo, "git", "write-tree")
	candidate = strings.TrimSpace(candidate)
	if err != nil || candidate == "" {
		c.Feedback = "cannot record staged candidate: " + tail(candidate, 500)
		clearPins()
		return Fail
	}
	var mergeBase string
	if c.IsRevision {
		var mbErr error
		mergeBase, mbErr = revisionMergeBase(r)
		if mbErr != nil {
			c.Feedback = "cannot resolve PR base for revision scope gate: " + mbErr.Error()
			clearPins()
			return Fail
		}
	}
	// The scope gate: a diff outside the planned files never reaches review. --no-renames
	// reports a rename as a delete plus an add, so both the old and new path are checked.
	var names string
	if c.IsRevision {
		names, err = gitOutput(c.Repo, "diff", "--name-status", "--no-renames", "-z", mergeBase, candidate)
	} else {
		names, err = gitOutput(c.Repo, "diff", "--cached", "--name-status", "--no-renames", "-z")
	}
	if err != nil {
		c.Feedback = "cannot read staged paths: " + tail(names, 500)
		clearPins()
		return Fail
	}
	var bad []string
	fields := strings.Split(strings.TrimSuffix(names, "\x00"), "\x00")
	for i := 0; i < len(fields); {
		status := fields[i]
		i++
		if status == "" {
			continue
		}
		count := 1
		if status[0] == 'R' || status[0] == 'C' { // kept for safety; --no-renames prevents these
			count = 2
		}
		for j := 0; j < count && i < len(fields); j++ {
			p := fields[i]
			i++
			if p != "" && !inScope(p, c.Files) {
				bad = append(bad, p)
			}
		}
	}
	if len(bad) > 0 {
		hint := "Revert them."
		if c.IsRevision && !c.AllowScopeChange {
			hint = "Revert them or re-run with --allow-scope-change (or a revision plan) to widen Files."
		}
		c.Feedback = "files outside the task's list (" + strings.Join(c.Files, ", ") + "): " + strings.Join(bad, ", ") + ". " + hint
		clearPins()
		return Fail
	}
	headBefore, err := r.Sh(c.Repo, "git", "rev-parse", "HEAD")
	if err != nil {
		c.Feedback = "cannot read HEAD before checks: " + tail(headBefore, 500)
		clearPins()
		return Fail
	}
	headBefore = strings.TrimSpace(headBefore)
	branchBefore, _ := r.Sh(c.Repo, "git", "symbolic-ref", "--quiet", "--short", "HEAD")
	branchBefore = strings.TrimSpace(branchBefore)
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.CandidateTree = candidate
		rec.ReviewedTree = ""
	})
	if !runChecks(r) {
		clearPins()
		return Fail
	}
	headAfter, err := r.Sh(c.Repo, "git", "rev-parse", "HEAD")
	headAfter = strings.TrimSpace(headAfter)
	branchAfter, _ := r.Sh(c.Repo, "git", "symbolic-ref", "--quiet", "--short", "HEAD")
	branchAfter = strings.TrimSpace(branchAfter)
	if err != nil || headAfter != headBefore || branchAfter != branchBefore || (c.Branch != "" && branchAfter != c.Branch) {
		c.Feedback = "checks changed HEAD or branch; review the changes before retrying"
		clearPins()
		return Fail
	}
	after, err := r.Sh(c.Repo, "git", "write-tree")
	after = strings.TrimSpace(after)
	if err != nil || after != candidate {
		c.Feedback = "checks changed the staged candidate; review the changes before retrying"
		clearPins()
		return Fail
	}
	statusOut, statusErr := gitOutput(c.Repo, "status", "--porcelain=v1", "-z", "-unormal")
	if statusErr != nil {
		c.Feedback = "cannot inspect worktree after checks: " + tail(statusOut, 500)
		clearPins()
		return Fail
	}
	dirty, untracked := false, false
	statusFields := strings.Split(strings.TrimSuffix(statusOut, "\x00"), "\x00")
	for i := 0; i < len(statusFields); i++ {
		entry := statusFields[i]
		if len(entry) < 4 {
			continue
		}
		x, y := entry[0], entry[1]
		if x == '?' && y == '?' {
			untracked = true
		} else if y != ' ' {
			dirty = true
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
		}
	}
	if dirty {
		c.Feedback = "checks changed the worktree; review and stage the intended changes before retrying"
		clearPins()
		return Fail
	}
	if untracked {
		c.Feedback = "checks left untracked files; review them or put check outputs outside the worktree"
		clearPins()
		return Fail
	}
	var diff, stat string
	if c.IsRevision && mergeBase != "" {
		diff, _ = r.Sh(c.Repo, "git", "diff", mergeBase, candidate)
		stat, _ = r.Sh(c.Repo, "git", "diff", "--stat", mergeBase, candidate)
	} else {
		diff, _ = r.Sh(c.Repo, "git", "diff", "--cached")
		stat, _ = r.Sh(c.Repo, "git", "diff", "--cached", "--stat")
	}
	diffHash := sha256Hex([]byte(diff))
	diffArtifact := ""
	if len(diff) <= maxDiff {
		c.Diff = diff
	} else {
		relPath, h, err := writeDiffArtifact(r.scratchDir, candidate, diff)
		if err != nil {
			c.Feedback = "cannot write diff artifact: " + err.Error()
			clearPins()
			return Fail
		}
		diffArtifact = relPath
		diffHash = h
		visibleBase := r.visibleScratchPath(Review)
		if r.effectiveSandbox().Off || visibleBase == "" {
			visibleBase = r.scratchDir
		}
		artifactPath := strings.TrimRight(visibleBase, "/\\") + "/" + relPath
		c.Diff = fmt.Sprintf("DIFF ARTIFACT: the staged diff is %d bytes (over the %d-byte inline limit).\n"+
			"Read the full diff at %s before you judge.\nChanged files:\n%s",
			len(diff), maxDiff, artifactPath, stat)
		r.Event(map[string]any{"event": "diff-not-inlined", "bytes": len(diff), "diff_artifact": diffArtifact, "diff_hash": diffHash})
	}
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.CandidateTree = candidate
		rec.ReviewedTree = ""
		rec.DiffArtifact = diffArtifact
		rec.DiffHash = diffHash
	})
	r.Event(map[string]any{"event": "check", "candidate_tree": candidate, "diff_hash": diffHash, "diff_bytes": len(diff), "diff_artifact": diffArtifact})
	return Pass
}

func contains(l []Out, o Out) bool {
	for _, x := range l {
		if x == o {
			return true
		}
	}
	return false
}

// stateNames lists every station name in state order.
func stateNames() []string {
	names := make([]string, numStates)
	for s := State(0); s < numStates; s++ {
		names[s] = s.String()
	}
	return names
}

// saveCtx writes the run's data after every step, so a later run can pick it up with --from
// (and an operator can correct it by hand first).
func saveCtx(r *Run) {
	if r == nil || r.Ctx == nil {
		return
	}
	if err := saveCtxAtomic(r.scratchDir, r.Ctx); err != nil {
		r.Event(map[string]any{"event": "artifact-error", "artifact": "ctx.json", "err": err.Error()})
	}
}

func isGitRepo(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func parseStateName(name string) (State, bool) {
	for s := State(0); s < numStates; s++ {
		if steps[s].Name == name {
			return s, true
		}
	}
	return 0, false
}

// resume loads the Ctx and RunRecord an earlier run of this issue saved, verifies identity,
// branch, tree/diff/prompt hashes, and restores Visits/Rounds before returning the start state.
func resume(r *Run, from string) (State, error) {
	c := r.Ctx
	rec, err := LoadRunRecord(r.scratchDir)
	if err != nil {
		return 0, fmt.Errorf("nothing to resume: %v", err)
	}
	if rec.Issue != r.ID.Issue || rec.Attempt != r.ID.Attempt || (r.ID.Repo != "" && rec.Repo != r.ID.Repo) ||
		(!rec.EffectiveIssueRef().IsZero() && !r.ID.EffectiveIssueRef().IsZero() && !rec.EffectiveIssueRef().Equal(r.ID.EffectiveIssueRef())) {
		return 0, fmt.Errorf("run.json is for (%s, #%d, attempt %d), not (%s, #%d, attempt %d)",
			rec.Repo, rec.Issue, rec.Attempt, r.ID.Repo, r.ID.Issue, r.ID.Attempt)
	}
	b, err := os.ReadFile(filepath.Join(r.scratchDir, "ctx.json"))
	if err != nil {
		return 0, fmt.Errorf("nothing to resume: %v", err)
	}
	saved := *c
	if err := json.Unmarshal(b, &saved); err != nil {
		return 0, fmt.Errorf("ctx.json: %v", err)
	}
	if saved.Issue != c.Issue {
		return 0, fmt.Errorf("ctx.json is for issue %d, not %d", saved.Issue, c.Issue)
	}
	if !saved.EffectiveIssueRef().IsZero() && !r.ID.EffectiveIssueRef().IsZero() && !saved.EffectiveIssueRef().Equal(r.ID.EffectiveIssueRef()) {
		return 0, fmt.Errorf("ctx.json is for issue %s, not %s", saved.EffectiveIssueRef().String(), r.ID.EffectiveIssueRef().String())
	}
	if saved.Repo != "" && c.Repo != "" && canonicalMainRepo(saved.Repo) != canonicalMainRepo(c.Repo) {
		return 0, fmt.Errorf("ctx.json is for repo %s, not %s", saved.Repo, c.Repo)
	}
	branch := c.Branch
	if branch == "" {
		branch = saved.Branch
	}
	if branch == "" {
		branch = rec.Branch
	}
	saved.Repo, saved.Scratch, saved.Level, saved.Ghidra, saved.Branch = c.Repo, c.Scratch, c.Level, c.Ghidra, branch
	*c = saved
	r.Record = rec

	if c.Branch != "" || isGitRepo(c.Repo) {
		if err := checkRunBranch(r); err != nil {
			return 0, err
		}
	}

	// Verify frozen prompt manifest if present or explicitly expected.
	manifestPath := filepath.Join(r.scratchDir, "manifest.json")
	if _, statErr := os.Stat(manifestPath); statErr == nil || r.ExpectedManifestHash != "" {
		m, err := ensurePromptManifest(r)
		if err != nil {
			return 0, fmt.Errorf("resume manifest check: %w", err)
		}
		if r.ExpectedManifestHash != "" && m.ManifestHash != r.ExpectedManifestHash {
			return 0, fmt.Errorf("stale manifest hash: got %s, want %s", m.ManifestHash, r.ExpectedManifestHash)
		}
	}

	// Verify candidate/expected tree hash against the working tree when in a git repo.
	if isGitRepo(c.Repo) && (rec.CandidateTree != "" || r.ExpectedTreeHash != "") {
		wantTree := r.ExpectedTreeHash
		if wantTree == "" {
			wantTree = rec.CandidateTree
		}
		if rec.CandidateTree != "" && r.ExpectedTreeHash != "" && rec.CandidateTree != r.ExpectedTreeHash {
			return 0, fmt.Errorf("stale candidate tree hash: got %s, want %s", rec.CandidateTree, r.ExpectedTreeHash)
		}
		headTree, headOK := git(r, "rev-parse", "HEAD^{tree}")
		wtTree, wtOK := git(r, "write-tree")
		if (!headOK || headTree != wantTree) && (!wtOK || wtTree != wantTree) {
			return 0, fmt.Errorf("working tree hash mismatch (head=%q, index=%q, want=%q)", headTree, wtTree, wantTree)
		}
	} else if r.ExpectedTreeHash != "" && rec.CandidateTree != r.ExpectedTreeHash {
		return 0, fmt.Errorf("stale candidate tree hash: got %s, want %s", rec.CandidateTree, r.ExpectedTreeHash)
	}

	// Verify diff artifact / hash integrity when recorded.
	if rec.DiffArtifact != "" {
		if err := verifyDiffArtifact(r.scratchDir, rec.DiffArtifact, rec.DiffHash); err != nil {
			return 0, fmt.Errorf("resume diff check: %w", err)
		}
	} else if rec.DiffHash != "" && saved.Diff != "" {
		if got := sha256Hex([]byte(saved.Diff)); got != rec.DiffHash {
			return 0, fmt.Errorf("ctx.json diff hash mismatch: got %s, want %s", got, rec.DiffHash)
		}
	}

	r.Rounds = max(rec.Rounds, saved.Rounds)
	c.Rounds = r.Rounds
	r.Visits = [numStates]int{}
	if !r.ResetVisits && len(rec.Visits) > 0 {
		for s := State(0); s < numStates; s++ {
			if v, ok := rec.Visits[steps[s].Name]; ok && v > 0 {
				r.Visits[s] = v
			}
		}
	}
	r.Budget.Seed(saved.Cost, saved.CostUnknown)
	for s := Plan; s < numStates; s++ { // prepare is a normal run
		if s.String() == from {
			return s, nil
		}
	}
	return 0, fmt.Errorf("--from must be one of: %s", strings.Join(stateNames()[Plan:], ", "))
}

func run(r *Run, s State) Exit {
	c := r.Ctx
	for {
		if r.Root.Err() != nil {
			return Stopped
		}
		snap := r.Budget.Snapshot()
		if snap.Exhausted() {
			r.Event(map[string]any{"event": "run-budget-reached", "before": r.Step(s).Name,
				"usage": snap.Spent, "limit": snap.Limit, "usage_unit": r.Profile.unit(), "usage_unknown": snap.Tainted})
			return GaveUp
		}
		r.Visits[s]++
		if s == Execute {
			r.Rounds++
			c.Rounds = r.Rounds
		}
		step := r.Step(s)
		model := ""
		if step.Role != "" {
			model = stepModel(r.Profile, step)
		}
		unit := ""
		if s == Investigate && c.UnitIdx >= 0 && c.UnitIdx < len(c.Units) {
			unit = c.Units[c.UnitIdx].ID
		}
		stateSpan := r.startStateSpan(step.Name, spanMeta{
			Model: model,
			Visit: r.Visits[s],
			Unit:  unit,
		})
		var o Out
		func() {
			panicked := true
			defer func() {
				if panicked {
					stateSpan.end(map[string]any{"result": "panic", "ok": false, "panicked": true})
				}
			}()
			o = step.Run(r)
			panicked = false
		}()
		stateSpan.end(map[string]any{
			"result": o.String(),
			"ok":     o != Fail && o != Invalid && o != Timeout && o != OverBudget && o != Cancelled && o != Blocked,
		})
		saveCtx(r)
		if err := r.SaveRecord(); err != nil {
			r.Event(map[string]any{"event": "artifact-error", "artifact": runRecordFile, "err": err.Error()})
		}
		if !contains(r.Step(s).Outs, o) {
			panic(fmt.Sprintf("step %v returned undeclared out %v", s, o))
		}
		snap = r.Budget.Snapshot()
		r.Event(map[string]any{"state": r.Step(s).Name, "out": o.String(), "visit": r.Visits[s],
			"usage": snap.Spent, "cost_usd": snap.Spent, "usage_unit": r.Profile.unit(), "provider": r.Profile.Provider, "usage_unknown": snap.Tainted})
		n := next(s, o, r.Visits)
		if o == More {
			r.Visits[s] = 0 // invalid-output retries count per unit
		}
		if n.Exit != "" {
			return n.Exit
		}
		if r.HasStopAfter && s == r.StopAfter {
			r.Event(map[string]any{"event": "stop-after-state", "state": r.Step(s).Name, "out": o.String(), "next_state": n.State.String()})
			return Ready
		}
		s = n.State
	}
}

func main() {
	runMain(defaultSandboxConfig())
}

func runMain(sb SandboxConfig) {
	args := os.Args[1:]
	configPath := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" {
			if i+1 == len(args) {
				fmt.Fprintln(os.Stderr, "--config requires a path")
				os.Exit(2)
			}
			configPath = args[i+1]
			args = append(args[:i], args[i+2:]...)
			i--
		}
	}
	if len(args) == 0 {
		args = []string{"serve"}
	}
	os.Args = append(os.Args[:1], args...)
	managementCommand = len(args) > 0 && (args[0] == "issues" || args[0] == "reconcile")
	if len(os.Args) >= 2 && os.Args[1] == "stats" {
		path := statsFile()
		var events [][]byte
		if len(os.Args) > 2 {
			path = os.Args[2]
			if len(os.Args) > 3 {
				eb, err := os.ReadFile(os.Args[3])
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(2)
				}
				events = append(events, eb)
			} else if eb, err := os.ReadFile(filepath.Join(filepath.Dir(path), "events.jsonl")); err == nil {
				events = append(events, eb)
			}
		} else {
			events = allEventLogs(scratchRoot())
		}
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Print(report(b, events...))
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "allow" {
		// allow prints the allow-list suggestions from stats; nothing to check here.
	} else if configPath == "" && len(args) > 0 && args[0] == "serve" {
		p, err := autoProfile(".")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		settings, autoSettings = p, true
	} else {
		p, err := loadProfile(configPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		settings = p
	}
	prof := settings
	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(args) == 4 && args[0] == "diagnose" { // agent-sm diagnose DIR REPO EXIT: the page's auditor, run by serve
		diagProf, perr := loadRunProfile(args[1])
		if perr != nil {
			diagProf = prof
		}
		if _, err := auditRun(rootCtx, args[1], args[2], args[3], diagProf, sb); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(args) >= 2 && args[0] == "distill" {
		if err := distillCLI(rootCtx, prof, sb, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(args) > 0 && args[0] == "capture" {
		if err := captureCLI(rootCtx, prof, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(args) >= 1 && args[0] == "revise" {
		if err := reviseCLI(rootCtx, prof, sb, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(args) > 0 && args[0] == "issues" {
		if err := issuesCLI(rootCtx, prof, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if (len(os.Args) == 4 || (len(os.Args) == 5 && os.Args[4] == "--apply")) && os.Args[1] == "reconcile" {
		n, err := strconv.Atoi(os.Args[3])
		if err != nil || n <= 0 {
			fmt.Fprintln(os.Stderr, "issue number must be positive")
			os.Exit(2)
		}
		if prof.Management.Mode == "service" {
			m, err := newManager(rootCtx, os.Args[2], prof)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			if len(os.Args) == 4 {
				result := reconcileJira(rootCtx, prof, &Ctx{Repo: os.Args[2], Issue: n})
				b, _ := json.Marshal(result)
				fmt.Println(string(b))
				if result.Status != "already aligned" {
					os.Exit(1)
				}
				return
			}
			if err == nil && len(os.Args) == 5 {
				err = m.register(rootCtx, n, false, 0, "")
				if err == nil {
					err = m.reconcile(rootCtx, n, true)
				}
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			b, err := m.snapshot(rootCtx)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Println(string(b))
			return
		}
		if len(os.Args) == 5 {
			fmt.Fprintln(os.Stderr, "--apply requires exclusive service-management mode")
			os.Exit(1)
		}
		result := reconcileJira(rootCtx, prof, &Ctx{Repo: os.Args[2], Issue: n})
		b, _ := json.Marshal(result)
		fmt.Println(string(b))
		if result.Status != "already aligned" {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "serve" { // agent-sm serve [--repo DIR] [issue] [addr]
		issue, addr, repo := "", "127.0.0.1:8787", ""
		args := os.Args[2:]
		for i := 0; i < len(args); i++ {
			if args[i] == "--repo" && i+1 < len(args) {
				repo = args[i+1]
				i++
			} else if _, err := strconv.Atoi(args[i]); err == nil {
				issue = args[i]
			} else {
				addr = args[i]
			}
		}
		if repo == "" && configPath == "" {
			var err error
			repo, err = canonicalRepo(".")
			if err != nil {
				fmt.Fprintf(os.Stderr, "agent-sm: could not auto-select the current repository: %v\n", err)
			}
		}
		fmt.Fprintln(os.Stderr, serve(rootCtx, prof, sb, issue, addr, repo))
		os.Exit(1)
	}
	if len(os.Args) >= 2 && os.Args[1] == "allow" {
		path := statsFile()
		if len(os.Args) > 2 {
			path = os.Args[2]
		}
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(allowJSON(b))
		return
	}
	var (
		from, stopAfter, expectedManifest, expectedTree, idempotencyKey string
		confirmReplay, dryRunReplay                                     bool
	)
	if len(os.Args) >= 3 {
		rest := os.Args[3:]
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case "--from":
				if i+1 >= len(rest) {
					fmt.Fprintln(os.Stderr, "--from requires a state")
					os.Exit(2)
				}
				from = rest[i+1]
				i++
			case "--stop-after":
				if i+1 >= len(rest) {
					fmt.Fprintln(os.Stderr, "--stop-after requires a state")
					os.Exit(2)
				}
				stopAfter = rest[i+1]
				i++
			case "--expected-manifest-hash":
				if i+1 >= len(rest) {
					fmt.Fprintln(os.Stderr, "--expected-manifest-hash requires a hash")
					os.Exit(2)
				}
				expectedManifest = rest[i+1]
				i++
			case "--expected-tree-hash":
				if i+1 >= len(rest) {
					fmt.Fprintln(os.Stderr, "--expected-tree-hash requires a hash")
					os.Exit(2)
				}
				expectedTree = rest[i+1]
				i++
			case "--idempotency-key":
				if i+1 >= len(rest) {
					fmt.Fprintln(os.Stderr, "--idempotency-key requires a value")
					os.Exit(2)
				}
				idempotencyKey = rest[i+1]
				i++
			case "--confirm":
				confirmReplay = true
			case "--dry-run":
				dryRunReplay = true
			default:
				fmt.Fprintf(os.Stderr, "unknown flag %q\n", rest[i])
				os.Exit(2)
			}
		}
		os.Args = os.Args[:3]
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: agent-sm <repo-dir> <issue-number> [--from <state> [--stop-after <state>] [--confirm|--dry-run]] | agent-sm stats|allow [file] | agent-sm serve [--repo DIR] [issue] [addr]  (SM_PUBLISH=pr|merge to push, open PRs, merge)")
		os.Exit(2)
	}
	ref, err := ParseIssueRef(os.Args[2])
	n, isGH := ref.GitHubNumber()
	if err != nil || !isGH || n <= 0 {
		fmt.Fprintln(os.Stderr, "issue must be a positive GitHub issue number (e.g. 42 or github:42)")
		os.Exit(2)
	}
	level := os.Getenv("SM_PUBLISH")
	if level != levelNone && level != levelPR && level != levelMerge {
		fmt.Fprintln(os.Stderr, "SM_PUBLISH must be empty, pr or merge")
		os.Exit(2)
	}
	mainRepo := os.Getenv("SM_RUN_REPO")
	if mainRepo == "" {
		mainRepo = canonicalMainRepo(os.Args[1])
	}
	branch := os.Getenv("SM_WORKTREE_BRANCH")
	attempt := 0
	if v := os.Getenv("SM_RUN_ATTEMPT"); v != "" {
		if a, perr := strconv.Atoi(v); perr == nil && a >= 0 {
			attempt = a
		}
	} else if a, ok := issueBranchAttempt(branch); ok {
		attempt = a
	}
	runID := RunID{Repo: mainRepo, Issue: n, Attempt: attempt}
	if v := os.Getenv("SM_RUN_ID"); v != "" {
		if parsed, perr := ParseRunID(v); perr == nil {
			runID = parsed
		}
	}
	scratch := os.Getenv("SM_SCRATCH")
	explicitScratch := scratch != ""
	if scratch == "" {
		scratch = runScratch(runID)
	}
	evPath := os.Getenv("SM_EVENTS")
	if evPath == "" {
		evPath = filepath.Join(scratch, "events.jsonl")
	}
	evWriter, err := NewEventWriter(evPath, runID, os.Stderr, from != "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer evWriter.Close()
	c := &Ctx{Repo: os.Args[1], Issue: n, Level: level, Ghidra: "none", Scratch: scratch, RunBudget: prof.RunLimit, Base: os.Getenv("SM_WORKTREE_BASE"), Branch: branch}
	if v := os.Getenv("SM_GHIDRA_COPY"); prof.Legacy && v != "" {
		c.Ghidra = v
	}
	var stopState State
	var hasStop bool
	if stopAfter != "" {
		st, ok := parseStateName(stopAfter)
		if !ok || st < Plan {
			fmt.Fprintf(os.Stderr, "--stop-after must be one of: %s\n", strings.Join(stateNames()[Plan:], ", "))
			os.Exit(2)
		}
		stopState, hasStop = st, true
	}
	r, err := NewRun(runID, prof, rootCtx, RunOptions{
		Ctx:                  c,
		Events:               evWriter,
		Stats:                NewStatsWriter(statsFile(), runID),
		Sandbox:              sb,
		ScratchDir:           scratch,
		ExplicitScratch:      explicitScratch,
		StopAfter:            stopState,
		HasStopAfter:         hasStop,
		ResetVisits:          os.Getenv("SM_REPLAY_RESET_VISITS") == "1",
		ExpectedManifestHash: expectedManifest,
		ExpectedTreeHash:     expectedTree,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// A panic means a hole in our table: log it, leave the branch as it is, exit non-zero.
	defer func() {
		if rec := recover(); rec != nil {
			r.Event(map[string]any{"event": "panic", "err": fmt.Sprint(rec)})
			os.Exit(2)
		}
	}()
	if err := saveRunProfile(scratch, prof); err != nil {
		r.Event(map[string]any{"event": "artifact-error", "artifact": runProfileFile, "err": err.Error()})
	}
	if _, err := ensurePromptManifest(r); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	start := Prepare
	if from != "" {
		if start, err = resume(r, from); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		st := r.Step(start)
		if dryRunReplay {
			out, _ := json.MarshalIndent(map[string]any{
				"dry_run":          true,
				"start_state":      st.Name,
				"stop_after_state": stopAfter,
				"effects":          st.Effects.String(),
				"run_id":           r.ID.String(),
				"branch":           r.Ctx.Branch,
				"manifest_hash":    r.manifestHash(),
			}, "", "  ")
			fmt.Println(string(out))
			return
		}
		if (st.Effects.Has(EffectWorkspace) || st.Effects.Has(EffectTrackerPublish)) && !confirmReplay && os.Getenv("SM_REPLAY_CONFIRMED") != "1" {
			fmt.Fprintf(os.Stderr, "refusing to resume %s (%s) without --confirm\n", st.Name, st.Effects.String())
			os.Exit(2)
		}
		r.Event(map[string]any{"event": "resume", "from": from, "stop_after": stopAfter, "idempotency_key": idempotencyKey})
	}
	exit := run(r, start)
	if !r.HasStopAfter {
		followUp(r, exit)
	}
	if err := writeSessionMarkdown(r, exit, time.Now().UTC()); err != nil {
		r.Event(map[string]any{"event": "session-md-error", "err": err.Error()})
	}
	if !r.HasStopAfter && prof.Management.Mode == "service" && exit != Ready {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		m, err := newManager(ctx, c.Repo, prof)
		if err == nil {
			err = m.deactivate(ctx, c.Issue, string(exit))
		}
		if err != nil {
			c.ManagementError = err.Error()
			r.Event(map[string]any{"event": "management-deactivation-failed", "err": err.Error()})
		}
		cancel()
	}
	if !r.HasStopAfter && prof.Management.Mode == "service" && exit != Stopped {
		manageRun(r, false, 0, fmt.Sprintf("Coding outcome: %s\n%s\n%s\n\nPoints:\n%s\n\nEvidence:\n%s", exit, c.Summary, c.Verdict, strings.Join(c.Points, "\n"), c.Evidence), true)
	}
	stopGhidra(r)
	if !r.HasStopAfter {
		cleanupWorktree(r)
	}
	management := ""
	if prof.Management.Mode == "service" {
		management = "aligned"
		if c.ManagementError != "" {
			management = "pending"
		}
	}
	snap := r.Budget.Snapshot()
	r.Event(map[string]any{"exit": string(exit), "management": management, "management_error": c.ManagementError, "provider": prof.Provider, "usage": snap.Spent, "cost_usd": snap.Spent, "usage_unit": prof.unit(), "sessions_with_unknown_cost": snap.Unknown})
	fmt.Println(exit)
	if c.ManagementError != "" {
		fmt.Fprintln(os.Stderr, "Synchronization incomplete: "+c.ManagementError)
	}
	if exit != Ready || c.ManagementError != "" {
		os.Exit(1)
	}
}
