package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type transcriptOutput struct {
	*os.File
	cancel context.CancelFunc
	err    error
}

func (w *transcriptOutput) Write(p []byte) (int, error) {
	n, err := w.File.Write(p)
	if err != nil {
		w.err = err
		w.cancel()
	}
	return n, err
}

type agentTranscript struct {
	dir, provider, sessionID, repo, schema, manifestHash string
	worker, lens, model, role                            string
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
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func (t *agentTranscript) request(args []string, state State, cancel context.CancelFunc) error {
	t.stdout.cancel, t.stderr.cancel = cancel, cancel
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
	err := errors.Join(t.stdout.err, t.stderr.err, t.stdout.Close(), t.stderr.Close())
	var messagesErr error
	outcome := map[string]any{"outcome": result.String(), "finished": time.Now().UTC()}
	if messagesErr != nil {
		outcome["messages_error"] = messagesErr.Error()
	}
	if err != nil {
		outcome["capture_error"] = err.Error()
	}
	return errors.Join(err, transcriptJSON(filepath.Join(t.dir, "result.json"), outcome))
}
