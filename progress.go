package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// progress is the live state of one agent session, written to <scratch>/status.json (or
// <scratch>/status/<worker>.json for parallel workers) at most once a second so a long step
// can be watched without reading logs.
type progress struct {
	mu          sync.Mutex
	r           *Run
	c           *Ctx
	state       State
	stateName   string
	worker      string
	lens        string
	model       string
	parallel    bool
	issue       int
	scratch     string
	unit        string
	unitIdx     int
	unitsTotal  int
	provider    string
	usageUnit   string
	usageBefore float64
	start       time.Time
	last        time.Time
	calls       int
	lastTool    string
	lastCmd     string
	feed        []feedItem
}

func newProgress(r *Run, spec agentSpec, unit string, parallel bool) *progress {
	p := &progress{
		state:    spec.State,
		worker:   spec.Name,
		lens:     spec.Lens,
		model:    spec.Model,
		parallel: parallel,
		unit:     unit,
		start:    time.Now(),
	}
	if r != nil {
		p.stateName = r.Step(spec.State).Name
		p.provider = r.Profile.Provider
		p.usageUnit = r.Profile.unit()
		if r.Budget != nil {
			p.usageBefore = r.Budget.Snapshot().Spent
		}
		if r.Ctx != nil {
			p.issue = r.Ctx.Issue
			p.scratch = r.Ctx.Scratch
			p.unitIdx = r.Ctx.UnitIdx
			p.unitsTotal = len(r.Ctx.Units)
		} else {
			p.issue = r.ID.Issue
			p.scratch = r.scratchDir
		}
	} else {
		p.stateName = spec.State.String()
	}
	return p
}

// toolInput is the part of a tool call's input worth showing.
type toolInput struct {
	Command  string `json:"command"`
	FilePath string `json:"file_path"`
	Path     string `json:"path"`
	Pattern  string `json:"pattern"`
}

type feedItem struct {
	T    string `json:"t"`
	Kind string `json:"kind"` // tool, say, error
	Text string `json:"text"`
}

const feedKeep = 40

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func (p *progress) add(kind, text string) {
	if text = oneLine(text, 160); text == "" {
		return
	}
	p.mu.Lock()
	p.feed = append(p.feed, feedItem{T: time.Now().Format("15:04:05"), Kind: kind, Text: text})
	if len(p.feed) > feedKeep {
		p.feed = p.feed[1:]
	}
	p.flushLocked(false)
	p.mu.Unlock()
}

func (p *progress) tool(name string, in toolInput) {
	p.mu.Lock()
	p.calls++
	p.lastTool, p.lastCmd = name, ""
	if w := cmdWords(in.Command); len(w) > 0 {
		p.lastCmd = strings.Join(w, " | ")
	}
	what := in.FilePath
	switch {
	case name == "Bash" || name == "bash" || name == "shell":
		what = in.Command
	case in.Pattern != "":
		what = in.Pattern + " " + in.Path
	case what == "":
		what = in.Path
	}
	if text := oneLine(name+" "+what, 160); text != "" {
		p.feed = append(p.feed, feedItem{T: time.Now().Format("15:04:05"), Kind: "tool", Text: text})
		if len(p.feed) > feedKeep {
			p.feed = p.feed[1:]
		}
	}
	p.flushLocked(false)
	p.mu.Unlock()
}

func (p *progress) flush(force bool) {
	p.mu.Lock()
	p.flushLocked(force)
	p.mu.Unlock()
}

func (p *progress) flushLocked(force bool) {
	if !force && time.Since(p.last) < time.Second {
		return
	}
	p.last = time.Now()
	scratch := p.scratch
	issue := p.issue
	unitIdx := p.unitIdx
	unitsTotal := p.unitsTotal
	stateName := p.stateName
	provider := p.provider
	usageUnit := p.usageUnit
	usageBefore := p.usageBefore
	if scratch == "" && p.r != nil {
		c := p.c
		if c == nil {
			c = p.r.Ctx
		}
		if c != nil {
			scratch = c.Scratch
			issue = c.Issue
			unitIdx = c.UnitIdx
			unitsTotal = len(c.Units)
		}
		if stateName == "" {
			stateName = p.r.Step(p.state).Name
		}
		if provider == "" {
			provider = p.r.Profile.Provider
			usageUnit = p.r.Profile.unit()
		}
		if p.r.Budget != nil {
			usageBefore = p.r.Budget.Snapshot().Spent
		}
	}
	if stateName == "" {
		stateName = p.state.String()
	}
	if scratch == "" {
		return
	}
	payload := map[string]any{
		"issue": issue, "state": stateName, "unit": p.unit,
		"unit_index": unitIdx + 1, "units": unitsTotal,
		"elapsed_s": int(time.Since(p.start).Seconds()), "tool_calls": p.calls,
		"last_tool": p.lastTool, "last_command": p.lastCmd, "feed": p.feed,
		"provider": provider, "usage_unit": usageUnit, "usage_before_this_step": usageBefore,
		"tool_telemetry_available": true, "updated": p.last.Format(time.RFC3339),
	}
	if p.worker != "" {
		payload["worker"] = p.worker
	}
	if p.lens != "" {
		payload["lens"] = p.lens
	}
	if p.model != "" {
		payload["model"] = p.model
	}
	target := filepath.Join(scratch, "status.json")
	if p.parallel && p.worker != "" {
		statusDir := filepath.Join(scratch, "status")
		_ = os.MkdirAll(statusDir, privateDirMode)
		target = filepath.Join(statusDir, sanitizeWorkerName(p.worker)+".json")
	}
	_ = writeJSONAtomicNoSync(target, payload, true)
}

func sanitizeWorkerName(name string) string {
	return sanitizeUnitID(name)
}
