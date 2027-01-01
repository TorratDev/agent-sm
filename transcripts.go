package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const maxTranscriptFileBytes int64 = 8 << 20

type transcriptOutput struct {
	*os.File
	mu        sync.Mutex
	written   int64
	truncated bool
	err       error
}

func (w *transcriptOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return len(p), nil
	}
	if w.truncated || w.written >= maxTranscriptFileBytes {
		w.truncated = true
		return len(p), nil
	}
	remaining := maxTranscriptFileBytes - w.written
	toWrite := p
	hitCap := false
	if int64(len(toWrite)) > remaining {
		toWrite = toWrite[:remaining]
		hitCap = true
	}
	if len(toWrite) > 0 {
		n, err := w.File.Write(toWrite)
		w.written += int64(n)
		if err != nil {
			w.err = err
			return len(p), nil
		}
	}
	if hitCap {
		w.truncated = true
	}
	return len(p), nil
}

type agentTranscript struct {
	dir, provider, sessionID, repo, schema, manifestHash string
	worker, lens, model, role                            string
	durationMs                                           int
	inputTokens, outputTokens                            int
	cacheReadTokens, cacheCreationTokens                 int
	costUSD                                              float64
	usageUnknown                                         bool
	truncated                                            bool
	stdout, stderr                                       *transcriptOutput
}

func newTranscript(r *Run, state State) (*agentTranscript, error) {
	step := r.Step(state)
	return newTranscriptFor(r, agentSpec{
		State:  state,
		Name:   step.Name,
		Role:   step.Role,
		Model:  stepModel(r.Profile, step),
		Schema: step.Schema,
		Edit:   step.Edit,
	})
}

func newTranscriptFor(r *Run, spec agentSpec) (*agentTranscript, error) {
	c := r.Ctx
	scratch := r.scratchDir
	repo := r.ID.Repo
	issue := r.ID.Issue
	if c != nil {
		if c.Scratch != "" {
			scratch = c.Scratch
		}
		if c.Repo != "" {
			repo = c.Repo
		}
		if c.Issue > 0 {
			issue = c.Issue
		}
	}
	root := filepath.Join(scratch, "transcripts")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	step := r.Step(spec.State)
	prefix := r.Profile.Provider + "-" + step.Name
	if w := sanitizeWorkerName(spec.Name); w != "" && w != step.Name {
		prefix += "-" + w
	}
	dir, err := os.MkdirTemp(root, prefix+"-")
	if err != nil {
		return nil, err
	}
	stdout, err := os.OpenFile(filepath.Join(dir, "stdout.log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	stderr, err := os.OpenFile(filepath.Join(dir, "stderr.log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, errors.Join(err, stdout.Close())
	}
	schema := spec.Schema
	if schema == "" {
		schema = step.Schema
	}
	role := spec.Role
	if role == "" {
		role = step.Role
	}
	t := &agentTranscript{
		dir: dir, provider: r.Profile.Provider, repo: repo, schema: schema,
		manifestHash: r.manifestHash(), worker: spec.Name, lens: spec.Lens,
		model: spec.Model, role: role,
		stdout: &transcriptOutput{File: stdout}, stderr: &transcriptOutput{File: stderr},
	}
	ev := map[string]any{"event": "transcript", "path": dir, "state": step.Name, "issue": issue}
	if spec.Name != "" {
		ev["worker"] = spec.Name
	}
	if spec.Lens != "" {
		ev["lens"] = spec.Lens
	}
	r.Event(ev)
	return t, nil
}

func transcriptJSON(path string, value any) error {
	return writeJSONAtomic(path, value, true)
}

func (t *agentTranscript) request(args []string, state State, _ context.CancelFunc) error {
	schema := t.schema
	if schema == "" {
		schema = steps[state].Schema
	}
	req := map[string]any{
		"provider": t.provider, "args": args, "cwd": t.repo,
		"state": state.String(), "schema": schema, "manifest_hash": t.manifestHash, "started": time.Now().UTC(),
	}
	if t.worker != "" {
		req["worker"] = t.worker
	}
	if t.lens != "" {
		req["lens"] = t.lens
	}
	if t.model != "" {
		req["model"] = t.model
	}
	if t.role != "" {
		req["role"] = t.role
	}
	return transcriptJSON(filepath.Join(t.dir, "request.json"), req)
}

func (t *agentTranscript) finish(result Out) error {
	t.stdout.mu.Lock()
	outErr, outTrunc := t.stdout.err, t.stdout.truncated
	t.stdout.mu.Unlock()
	t.stderr.mu.Lock()
	errErr, errTrunc := t.stderr.err, t.stderr.truncated
	t.stderr.mu.Unlock()
	err := errors.Join(outErr, errErr, t.stdout.Close(), t.stderr.Close())
	outcome := map[string]any{
		"outcome":               result.String(),
		"finished":              time.Now().UTC(),
		"session_id":            t.sessionID,
		"model":                 t.model,
		"duration_ms":           t.durationMs,
		"input_tokens":          t.inputTokens,
		"output_tokens":         t.outputTokens,
		"cache_read_tokens":     t.cacheReadTokens,
		"cache_creation_tokens": t.cacheCreationTokens,
		"cost_usd":              t.costUSD,
		"usage_unknown":         t.usageUnknown,
		"truncated":             t.truncated || outTrunc || errTrunc,
	}
	if err != nil {
		outcome["capture_error"] = err.Error()
	}
	return errors.Join(err, transcriptJSON(filepath.Join(t.dir, "result.json"), outcome))
}
