package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	issueBranchAttemptRe    = regexp.MustCompile(`^sm/issue-([1-9][0-9]*)(?:-([1-9][0-9]*))?$`)
	issueRefBranchAttemptRe = regexp.MustCompile(`^sm/issue-([a-z][a-z0-9_-]*-[A-Za-z0-9._-]+?)(?:-attempt-([1-9][0-9]*))?$`)
)

// RunID uniquely identifies one execution attempt of an issue in a repository.
type RunID struct {
	Repo     string   `json:"repo"`
	Issue    int      `json:"issue,omitempty"`
	IssueRef IssueRef `json:"issue_ref,omitzero"`
	Attempt  int      `json:"attempt"`
}

// EffectiveIssueRef returns the canonical IssueRef for id, falling back to GitHub integer Issue.
func (id RunID) EffectiveIssueRef() IssueRef {
	if !id.IssueRef.IsZero() {
		return id.IssueRef.Normalized()
	}
	if id.Issue > 0 {
		return GitHubIssueRef(id.Issue)
	}
	return IssueRef{}
}

// Validate checks that id has a non-empty repo, a valid issue (integer or IssueRef), and non-negative attempt.
func (id RunID) Validate() error {
	if strings.TrimSpace(id.Repo) == "" {
		return fmt.Errorf("run_id repo is required")
	}
	if !id.IssueRef.IsZero() {
		if err := id.IssueRef.Validate(); err != nil {
			return fmt.Errorf("run_id issue_ref: %w", err)
		}
		if id.Issue < 0 {
			return fmt.Errorf("run_id issue must not be negative, got %d", id.Issue)
		}
		if n, ok := id.IssueRef.GitHubNumber(); ok && id.Issue > 0 && id.Issue != n {
			return fmt.Errorf("run_id issue %d mismatches issue_ref %s", id.Issue, id.IssueRef.String())
		}
	} else if id.Issue <= 0 {
		return fmt.Errorf("run_id issue must be positive, got %d", id.Issue)
	}
	if id.Attempt < 0 {
		return fmt.Errorf("run_id attempt must be non-negative, got %d", id.Attempt)
	}
	return nil
}

// String encodes id as a stable, URL-safe opaque token.
func (id RunID) String() string {
	norm := RunID{
		Repo:     filepath.Clean(id.Repo),
		Issue:    id.Issue,
		IssueRef: id.IssueRef.Normalized(),
		Attempt:  id.Attempt,
	}
	if id.IssueRef.IsZero() {
		norm.IssueRef = IssueRef{}
	}
	b, _ := json.Marshal(norm)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ParseRunID decodes and validates a RunID produced by RunID.String.
func ParseRunID(s string) (RunID, error) {
	if s == "" {
		return RunID{}, fmt.Errorf("empty run_id")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return RunID{}, fmt.Errorf("invalid run_id encoding: %w", err)
	}
	var id RunID
	if err := decodeStrict(raw, &id); err != nil {
		return RunID{}, fmt.Errorf("invalid run_id payload: %w", err)
	}
	id.Repo = filepath.Clean(id.Repo)
	if !id.IssueRef.IsZero() {
		id.IssueRef = id.IssueRef.Normalized()
	}
	if err := id.Validate(); err != nil {
		return RunID{}, err
	}
	return id, nil
}

// issueBranchAttempt extracts the retry attempt number from a branch named sm/issue-N, sm/issue-N-K,
// sm/issue-<slug>, or sm/issue-<slug>-attempt-K.
func issueBranchAttempt(branch string) (int, bool) {
	b := strings.TrimSpace(branch)
	if m := issueBranchAttemptRe.FindStringSubmatch(b); m != nil {
		if m[1] == "" {
			return 0, false
		}
		if m[2] == "" {
			return 0, true
		}
		n, err := strconv.Atoi(m[2])
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	}
	if m := issueRefBranchAttemptRe.FindStringSubmatch(b); m != nil {
		if m[2] == "" {
			return 0, true
		}
		n, err := strconv.Atoi(m[2])
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// canonicalMainRepo resolves dir to the canonical path of the main git checkout (not a linked worktree).
func canonicalMainRepo(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if out, err := cmd.Output(); err == nil {
		common := filepath.Clean(strings.TrimSpace(string(out)))
		if common != "" && filepath.Base(common) == ".git" {
			mainRoot := filepath.Dir(common)
			if c, err := canonicalRepo(mainRoot); err == nil {
				return c
			}
			if eval, err := filepath.EvalSymlinks(mainRoot); err == nil {
				return filepath.Clean(eval)
			}
			return filepath.Clean(mainRoot)
		}
	}
	if c, err := canonicalRepo(dir); err == nil {
		return c
	}
	if eval, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(eval)
	}
	return filepath.Clean(dir)
}

func runScratch(id RunID) string {
	return runScratchUnder(scratchRoot(), id)
}

func runScratchUnder(root string, id RunID) string {
	repoHash := sha256.Sum256([]byte(filepath.Clean(id.Repo)))
	seg := id.EffectiveIssueRef().ScratchSegment()
	if seg == "" {
		seg = strconv.Itoa(id.Issue)
	}
	base := filepath.Join(root, "repos", hex.EncodeToString(repoHash[:8]), seg)
	if id.Attempt > 0 {
		return filepath.Join(base, "attempt-"+strconv.Itoa(id.Attempt))
	}
	return base
}

// EventWriter appends structured JSONL events for a single Run under a mutex.
type EventWriter struct {
	mu           sync.Mutex
	path         string
	file         *os.File
	runID        RunID
	stderr       io.Writer
	manifestHash string
}

// SetManifestHash sets the frozen manifest_hash stamped onto every emitted event.
func (w *EventWriter) SetManifestHash(h string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.manifestHash = h
	w.mu.Unlock()
}

// NewEventWriter opens or creates path (0600) for run event logging.
func NewEventWriter(path string, id RunID, stderr io.Writer, appendMode bool) (*EventWriter, error) {
	w := &EventWriter{
		path:   path,
		runID:  id,
		stderr: stderr,
	}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), privateDirMode); err != nil {
			return nil, err
		}
		flags := os.O_CREATE | os.O_WRONLY
		if appendMode {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		f, err := os.OpenFile(path, flags, privateFileMode)
		if err != nil {
			return nil, err
		}
		if err := f.Chmod(privateFileMode); err != nil {
			f.Close()
			return nil, err
		}
		w.file = f
	}
	return w, nil
}

// SetRunID updates the RunID stamped onto subsequent events and optionally redirects output to newPath.
func (w *EventWriter) SetRunID(id RunID, newPath string) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runID = id
	if newPath == "" || (w.path != "" && filepath.Clean(newPath) == filepath.Clean(w.path)) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(newPath), privateDirMode); err != nil {
		return err
	}
	f, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, privateFileMode)
	if err != nil {
		return err
	}
	if err := f.Chmod(privateFileMode); err != nil {
		f.Close()
		return err
	}
	if w.file != nil {
		_ = w.file.Close()
	}
	w.file = f
	w.path = newPath
	return nil
}

// Emit stamps timestamp and RunID identity on kv and writes one JSON line atomically under lock.
func (w *EventWriter) Emit(kv map[string]any) error {
	if w == nil {
		return nil
	}
	cp := make(map[string]any, len(kv)+5)
	for k, v := range kv {
		cp[k] = v
	}
	cp["t"] = time.Now().UTC().Format(time.RFC3339Nano)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runID.Issue > 0 || w.runID.Repo != "" {
		cp["run_id"] = w.runID.String()
		cp["repo"] = w.runID.Repo
		cp["issue"] = w.runID.Issue
		cp["attempt"] = w.runID.Attempt
	}
	if w.manifestHash != "" {
		cp["manifest_hash"] = w.manifestHash
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	line := append(b, '\n')
	if w.stderr != nil {
		_, _ = w.stderr.Write(line)
	}
	if w.file != nil {
		if _, err := w.file.Write(line); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the underlying event file if open.
func (w *EventWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// StatsWriter appends per-session Stats JSONL records with RunID identity under a mutex.
type StatsWriter struct {
	mu    sync.Mutex
	path  string
	runID RunID
}

// NewStatsWriter creates a StatsWriter targeting path for id.
func NewStatsWriter(path string, id RunID) *StatsWriter {
	return &StatsWriter{path: path, runID: id}
}

// SetRunID updates the RunID stamped onto subsequent stats records.
func (w *StatsWriter) SetRunID(id RunID) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.runID = id
	w.mu.Unlock()
}

// Write stamps timestamp and RunID fields on st and appends one line to the stats file.
func (w *StatsWriter) Write(st *Stats) error {
	if w == nil || w.path == "" || st == nil {
		return nil
	}
	cp := *st
	cp.T = time.Now().UTC().Format(time.RFC3339)
	if cp.Worker == "" {
		cp.Worker = workerLabel()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runID.Issue > 0 || w.runID.Repo != "" {
		cp.RunID = w.runID.String()
		cp.Attempt = w.runID.Attempt
		if cp.Repo == "" {
			cp.Repo = w.runID.Repo
		}
		if cp.Issue == 0 {
			cp.Issue = w.runID.Issue
		}
	}
	b, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	return appendPrivateLine(w.path, append(b, '\n'))
}

// SandboxConfig holds explicit sandbox configuration for a Run or Runner.
type SandboxConfig struct {
	Mode  string // "bwrap" | "podman"
	Off   bool
	Image string
}

func defaultSandboxConfig() SandboxConfig {
	mode := os.Getenv("SM_SANDBOX")
	if mode == "" {
		if runtime.GOOS == "windows" {
			mode = "podman"
		} else {
			mode = "bwrap"
		}
	}
	img := os.Getenv("SM_SANDBOX_IMAGE")
	if img == "" {
		img = defaultSandboxImage
	}
	return SandboxConfig{Mode: mode, Image: img}
}

func (c SandboxConfig) imageName() string {
	if c.Image != "" {
		return c.Image
	}
	return defaultSandboxImage
}

// StepTable is a per-run snapshot of the state machine's step definitions.
type StepTable [numSteps]Step

func defaultSteps() *StepTable {
	var t StepTable
	t = steps
	return &t
}

// RunOptions configures optional dependencies when constructing a Run.
type RunOptions struct {
	Ctx                  *Ctx
	Events               *EventWriter
	Stats                *StatsWriter
	Budget               *Budget
	Steps                *StepTable
	Sandbox              SandboxConfig
	Record               *RunRecord
	AttemptID            string
	ScratchDir           string
	ExplicitScratch      bool
	AgentScratch         string
	Rounds               int
	StopAfter            State
	HasStopAfter         bool
	ResetVisits          bool
	ExpectedManifestHash string
	ExpectedTreeHash     string
}

// Run owns all per-run execution state, replacing package globals.
type Run struct {
	ID                   RunID
	AttemptID            string
	Profile              Profile
	Ctx                  *Ctx
	Root                 context.Context
	Events               *EventWriter
	Stats                *StatsWriter
	Budget               *Budget
	Visits               [numStates]int
	Rounds               int
	Steps                *StepTable
	Sandbox              SandboxConfig
	Record               *RunRecord
	Telemetry            *tracer
	recordMu             sync.RWMutex
	Manifest             *PromptManifest
	Notes                map[string]string
	StopAfter            State
	HasStopAfter         bool
	ResetVisits          bool
	ExpectedManifestHash string
	ExpectedTreeHash     string
	scratchDir           string
	explicitScratch      bool
	agentScratch         string
	unitScratchMu        sync.Mutex
	unitScratch          map[string]string
	distillBundle        string
	sessionSequencer     atomic.Uint64
}

// NewRun constructs an isolated Run for id and profile.
func NewRun(id RunID, p Profile, root context.Context, opts RunOptions) (*Run, error) {
	id.Repo = filepath.Clean(id.Repo)
	if err := id.Validate(); err != nil {
		return nil, err
	}
	if root == nil {
		root = context.Background()
	}
	st := opts.Steps
	if st == nil {
		st = defaultSteps()
	}
	c := opts.Ctx
	if c == nil {
		c = &Ctx{Repo: id.Repo, Issue: id.Issue, RunBudget: p.RunLimit, Base: p.Base}
	}
	scratchDir := opts.ScratchDir
	if scratchDir == "" {
		scratchDir = c.Scratch
	}
	if scratchDir == "" {
		scratchDir = runScratch(id)
	}
	c.Scratch = scratchDir
	agentScratch := opts.AgentScratch
	if agentScratch == "" {
		agentScratch = filepath.Join(scratchDir, "scratch")
	}
	b := opts.Budget
	if b == nil {
		b = NewBudget(p.RunLimit, p.SessionLimit)
		b.Seed(c.Cost, c.CostUnknown)
	}
	attemptID := opts.AttemptID
	if attemptID == "" {
		if c.Branch != "" {
			attemptID = c.Branch
		} else {
			attemptID = fmt.Sprintf("attempt-%d", id.Attempt)
		}
	}
	rounds := opts.Rounds
	if rounds == 0 && opts.Record != nil {
		rounds = opts.Record.Rounds
	}
	rec := opts.Record
	if rec == nil {
		rec = &RunRecord{
			SchemaVersion: RunRecordSchemaVersion,
			RunID:         id.String(),
			Attempt:       id.Attempt,
			Repo:          id.Repo,
			Issue:         id.Issue,
			Branch:        c.Branch,
			Base:          c.Base,
			PR:            c.PR,
			Rounds:        rounds,
		}
	}
	runObj := &Run{
		ID:                   id,
		AttemptID:            attemptID,
		Profile:              p,
		Ctx:                  c,
		Root:                 root,
		Events:               opts.Events,
		Stats:                opts.Stats,
		Budget:               b,
		Rounds:               rounds,
		Steps:                st,
		Sandbox:              opts.Sandbox,
		Record:               rec,
		StopAfter:            opts.StopAfter,
		HasStopAfter:         opts.HasStopAfter,
		ResetVisits:          opts.ResetVisits,
		ExpectedManifestHash: opts.ExpectedManifestHash,
		ExpectedTreeHash:     opts.ExpectedTreeHash,
		scratchDir:           scratchDir,
		explicitScratch:      opts.ExplicitScratch,
		agentScratch:         agentScratch,
		unitScratch:          map[string]string{},
	}
	runObj.Telemetry = newTracer(runObj)
	return runObj, nil
}

// Step returns the Step definition for s from this Run's step table.
func (r *Run) Step(s State) Step {
	if r != nil && r.Steps != nil {
		return r.Steps[s]
	}
	return steps[s]
}

// nextStatsID returns a unique, race-free identifier for a session Stats record.
func (r *Run) nextStatsID(worker string) string {
	w := sanitizeWorkerName(worker)
	if w == "" {
		w = "agent"
	}
	if r == nil {
		return w + "-1"
	}
	seq := r.sessionSequencer.Add(1)
	return fmt.Sprintf("%s-%d", w, seq)
}

func (r *Run) manifestHash() string {
	if r != nil && r.Manifest != nil {
		return r.Manifest.ManifestHash
	}
	return ""
}

// Event emits a structured event to this Run's EventWriter, reporting write failures to stderr.
func (r *Run) Event(kv map[string]any) {
	if r == nil || r.Events == nil {
		return
	}
	if err := r.Events.Emit(kv); err != nil {
		fmt.Fprintf(os.Stderr, "agent-sm: event write failed: %v\n", err)
	}
}

func (r *Run) visitsSnapshot() map[string]int {
	m := make(map[string]int, numStates)
	for s := State(0); s < numStates; s++ {
		if r.Visits[s] > 0 {
			m[r.Step(s).Name] = r.Visits[s]
		}
	}
	return m
}

// SaveRecord persists the Run's RunRecord atomically to <scratchDir>/run.json.
func (r *Run) SaveRecord() error {
	if r == nil || r.scratchDir == "" {
		return nil
	}
	r.recordMu.Lock()
	defer r.recordMu.Unlock()
	if r.Record == nil {
		return nil
	}
	r.Record.Rounds = r.Rounds
	r.Record.Visits = r.visitsSnapshot()
	if r.Ctx != nil {
		if r.Ctx.Branch != "" {
			r.Record.Branch = r.Ctx.Branch
		}
		if r.Ctx.Base != "" {
			r.Record.Base = r.Ctx.Base
		}
		if r.Ctx.PR != "" {
			r.Record.PR = r.Ctx.PR
		}
	}
	return SaveRunRecord(r.scratchDir, r.Record)
}

// UpdateRecord mutates the Run's RunRecord under recordMu and saves it atomically.
func (r *Run) UpdateRecord(fn func(*RunRecord)) error {
	if r == nil {
		return nil
	}
	r.recordMu.Lock()
	if r.Record == nil {
		r.Record = &RunRecord{
			SchemaVersion: RunRecordSchemaVersion,
			RunID:         r.ID.String(),
			Attempt:       r.ID.Attempt,
			Repo:          r.ID.Repo,
			Issue:         r.ID.Issue,
		}
	}
	if fn != nil {
		fn(r.Record)
	}
	r.Record.Rounds = r.Rounds
	r.Record.Visits = r.visitsSnapshot()
	var err error
	if r.scratchDir != "" {
		err = SaveRunRecord(r.scratchDir, r.Record)
	}
	r.recordMu.Unlock()
	return err
}

// SyncAttempt updates RunID, RunRecord, Telemetry, EventWriter, StatsWriter, and (when scratch
// was not explicitly overridden and attempt transitions from 0 to >0) the scratch directory paths.
func (r *Run) SyncAttempt(attempt int) {
	if r == nil || attempt < 0 {
		return
	}
	oldID := r.ID
	if attempt == oldID.Attempt {
		return
	}
	newID := oldID
	newID.Attempt = attempt
	r.ID = newID
	newRunID := newID.String()

	r.recordMu.Lock()
	if r.Record != nil {
		r.Record.RunID = newRunID
		r.Record.Attempt = attempt
	}
	r.recordMu.Unlock()

	if r.Telemetry != nil {
		r.Telemetry.mu.Lock()
		r.Telemetry.runID = newRunID
		r.Telemetry.attempt = attempt
		r.Telemetry.mu.Unlock()
	}

	var newEvPath string
	if !r.explicitScratch && oldID.Attempt == 0 && attempt > 0 {
		oldScratch := r.scratchDir
		newScratch := runScratch(newID)
		if err := os.MkdirAll(newScratch, privateDirMode); err == nil {
			r.scratchDir = newScratch
			if r.agentScratch == "" || filepath.Clean(r.agentScratch) == filepath.Clean(filepath.Join(oldScratch, "scratch")) {
				r.agentScratch = filepath.Join(newScratch, "scratch")
			}
			if r.Ctx != nil {
				r.Ctx.Scratch = newScratch
			}
			if r.Events != nil {
				r.Events.mu.Lock()
				curEv := r.Events.path
				r.Events.mu.Unlock()
				if curEv != "" && filepath.Clean(curEv) == filepath.Clean(filepath.Join(oldScratch, "events.jsonl")) {
					newEvPath = filepath.Join(newScratch, "events.jsonl")
				}
			}
			if err := saveRunProfile(newScratch, r.Profile); err != nil {
				r.Event(map[string]any{"event": "artifact-error", "artifact": runProfileFile, "err": err.Error()})
			}
			if srcManifest, err := os.ReadFile(filepath.Join(oldScratch, "manifest.json")); err == nil {
				if err := writeFileAtomic(filepath.Join(newScratch, "manifest.json"), srcManifest, privateFileMode); err != nil {
					r.Event(map[string]any{"event": "artifact-error", "artifact": "manifest.json", "err": err.Error()})
				}
			}
		} else {
			r.Event(map[string]any{"event": "artifact-error", "artifact": "scratch-dir", "err": err.Error()})
		}
	}
	if r.Events != nil {
		if err := r.Events.SetRunID(newID, newEvPath); err != nil {
			r.Event(map[string]any{"event": "artifact-error", "artifact": "events.jsonl", "err": err.Error()})
		}
	}
	if r.Stats != nil {
		r.Stats.SetRunID(newID)
	}
}

// Sh executes a host command with this Run's service-mode environment and root context.
func (r *Run) Sh(dir, name string, args ...string) (string, error) {
	var p Profile
	var ctx context.Context
	if r != nil {
		p = r.Profile
		ctx = r.Root
	}
	return shWithProfile(p, ctx, dir, name, args...)
}

func (r *Run) effectiveSandbox() SandboxConfig {
	if r != nil && (r.Sandbox.Mode != "" || r.Sandbox.Off || r.Sandbox.Image != "") {
		return r.Sandbox
	}
	return defaultSandboxConfig()
}

// scratchSpec computes the host and sandbox-visible scratch mount for state s.
func (r *Run) scratchSpec(s State) (ScratchMount, error) {
	return r.scratchSpecFor(s, "")
}

// scratchSpecFor computes the host and sandbox-visible scratch mount for state s and an explicit unitID.
func (r *Run) scratchSpecFor(s State, unitID string) (ScratchMount, error) {
	if r == nil || r.agentScratch == "" {
		return ScratchMount{}, nil
	}
	host := r.agentScratch
	readOnly := true
	switch s {
	case Execute:
		readOnly = false
	case Investigate:
		readOnly = false
		if unitID == "" && r.Ctx != nil && r.Ctx.UnitIdx >= 0 && r.Ctx.UnitIdx < len(r.Ctx.Units) {
			unitID = r.Ctx.Units[r.Ctx.UnitIdx].ID
		}
		if unitID == "" {
			unitID = "unit-0"
		}
		safe := sanitizeUnitID(unitID)
		r.unitScratchMu.Lock()
		if prev, ok := r.unitScratch[unitID]; ok {
			host = prev
		} else {
			host = filepath.Join(r.agentScratch, "unit-"+safe)
			if r.unitScratch == nil {
				r.unitScratch = map[string]string{}
			}
			r.unitScratch[unitID] = host
		}
		r.unitScratchMu.Unlock()
	case Plan, Review, Diagnose, Summarize, Resolve, Distill:
		if s == Distill {
			// Distill reads only the curated evidence bundle via files, never raw scratch/transcripts.
			return ScratchMount{}, nil
		}
		readOnly = true
	default:
		readOnly = true
	}
	if err := os.MkdirAll(host, privateDirMode); err != nil {
		return ScratchMount{}, err
	}
	guest := host
	cfg := r.effectiveSandbox()
	if !cfg.Off && cfg.Mode == "podman" {
		guest = "/scratch"
	}
	var artHost, artGuest string
	if r.scratchDir != "" {
		artHost = filepath.Join(r.scratchDir, "artifacts")
		artGuest = filepath.Join(guest, "artifacts")
		if !cfg.Off && cfg.Mode == "podman" {
			artGuest = "/scratch/artifacts"
		}
	}
	return ScratchMount{
		Host:           host,
		Guest:          guest,
		ReadOnly:       readOnly,
		Unit:           unitID,
		ArtifactsHost:  artHost,
		ArtifactsGuest: artGuest,
	}, nil
}

// visibleScratchPath returns the scratch path visible inside the sandbox for state s.
func (r *Run) visibleScratchPath(s State) string {
	return r.visibleScratchPathFor(s, "")
}

// visibleScratchPathFor returns the scratch path visible inside the sandbox for state s and an explicit unitID.
func (r *Run) visibleScratchPathFor(s State, unitID string) string {
	m, err := r.scratchSpecFor(s, unitID)
	if err != nil || m.Guest == "" {
		if r != nil && r.Ctx != nil {
			return r.Ctx.Scratch
		}
		return ""
	}
	return m.Guest
}

// shWithProfile runs name args in dir, stripping GitHub tokens for `gh` when in service mode.
func shWithProfile(p Profile, ctx context.Context, dir, name string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if name == "gh" && p.Management.Mode == "service" {
		cmd.Env = serviceEnv()
	}
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}
