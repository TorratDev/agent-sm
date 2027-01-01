package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	workerOnce  sync.Once
	cachedWork  string
)

// workerLabel returns SM_WORKER if set, otherwise hostname:pid (cached once per process).
func workerLabel() string {
	if w := strings.TrimSpace(os.Getenv("SM_WORKER")); w != "" {
		return w
	}
	workerOnce.Do(func() {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "unknown"
		}
		cachedWork = fmt.Sprintf("%s:%d", host, os.Getpid())
	})
	return cachedWork
}

// promptHash returns a SHA-256 hex digest of the canonical system+message prompt, or "" when empty.
func promptHash(system, message string) string {
	if system == "" && message == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(system + "\x00" + message))
	return hex.EncodeToString(sum[:])
}

func randomRunIDHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// spanMeta carries per-span context attributes attached to span_start and span_end events.
type spanMeta struct {
	Model      string
	PromptHash string
	Visit      int
	Unit       string
}

// span represents an open state or sub-phase timing span.
type span struct {
	tracer      *tracer
	ID          string
	ParentID    string
	ParentPhase string
	Phase       string
	Kind        string // "state" | "subphase"
	Start       time.Time
	StartWall   string
	Meta        spanMeta
	mu          sync.Mutex
	ended       bool
}

// setPromptHash updates the span's PromptHash if it was not yet known when the span started.
func (s *span) setPromptHash(h string) {
	if s == nil || h == "" {
		return
	}
	s.mu.Lock()
	if s.Meta.PromptHash == "" {
		s.Meta.PromptHash = h
	}
	s.mu.Unlock()
}

// end closes the span exactly once and emits a span_end event using monotonic elapsed duration.
func (s *span) end(extra map[string]any) {
	if s == nil || s.tracer == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	meta := s.Meta
	s.mu.Unlock()

	dur := s.tracer.elapsed(s.Start)
	durMs := int(dur.Milliseconds())
	if durMs < 0 {
		durMs = 0
	}
	endWall := time.Now().UTC().Format(time.RFC3339Nano)

	kv := map[string]any{
		"event":        "span_end",
		"span_id":      s.ID,
		"parent_id":    s.ParentID,
		"phase":        s.Phase,
		"kind":         s.Kind,
		"parent_phase": s.ParentPhase,
		"start":        s.StartWall,
		"end":          endWall,
		"duration_ms":  durMs,
		"run_id":       s.tracer.runID,
		"attempt":      s.tracer.attempt,
		"worker":       s.tracer.worker,
		"model":        meta.Model,
		"prompt_hash":  meta.PromptHash,
		"visit":        meta.Visit,
		"unit":         meta.Unit,
	}
	for k, v := range extra {
		// Never emit top-level state/out/exit/url keys on span events so readRun never misclassifies them.
		switch k {
		case "state", "out", "exit", "url":
			continue
		}
		kv[k] = v
	}
	if s.tracer.emit != nil {
		s.tracer.emit(kv)
	}
	if s.Kind == "state" {
		s.tracer.clearActive(s)
	}
}

// tracer manages run-scoped span creation and event emission.
type tracer struct {
	mu      sync.Mutex
	runID   string
	attempt int
	worker  string
	seq     uint64
	active  *span
	elapsed func(time.Time) time.Duration
	emit    func(map[string]any)
}

func newTracer(r *Run) *tracer {
	if r == nil {
		return nil
	}
	runID := randomRunIDHex()
	if r.ID.Issue > 0 || r.ID.Repo != "" {
		runID = r.ID.String()
	}
	return &tracer{
		runID:   runID,
		attempt: r.ID.Attempt,
		worker:  workerLabel(),
		elapsed: time.Since,
		emit:    func(kv map[string]any) { r.Event(kv) },
	}
}

func (t *tracer) nextID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	prefix := t.runID
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	return fmt.Sprintf("%s-%d", prefix, t.seq)
}

func (t *tracer) currentParent() *span {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

func (t *tracer) clearActive(s *span) {
	if t == nil || s == nil {
		return
	}
	t.mu.Lock()
	if t.active == s {
		t.active = nil
	}
	t.mu.Unlock()
}

func (t *tracer) enrichActivePromptHash(h string) {
	if t == nil || h == "" {
		return
	}
	if p := t.currentParent(); p != nil {
		p.setPromptHash(h)
	}
}

func (t *tracer) begin(parent *span, phase, kind string, meta spanMeta) *span {
	if t == nil {
		return nil
	}
	id := t.nextID()
	now := time.Now().UTC()
	startWall := now.Format(time.RFC3339Nano)

	var parentID, parentPhase string
	if parent != nil {
		parentID = parent.ID
		parentPhase = parent.Phase
		parent.mu.Lock()
		if meta.Model == "" {
			meta.Model = parent.Meta.Model
		}
		if meta.PromptHash == "" {
			meta.PromptHash = parent.Meta.PromptHash
		}
		if meta.Unit == "" {
			meta.Unit = parent.Meta.Unit
		}
		parent.mu.Unlock()
	}

	s := &span{
		tracer:      t,
		ID:          id,
		ParentID:    parentID,
		ParentPhase: parentPhase,
		Phase:       phase,
		Kind:        kind,
		Start:       now,
		StartWall:   startWall,
		Meta:        meta,
	}

	if kind == "state" {
		t.mu.Lock()
		t.active = s
		t.mu.Unlock()
	}

	if t.emit != nil {
		t.emit(map[string]any{
			"event":        "span_start",
			"span_id":      s.ID,
			"parent_id":    s.ParentID,
			"phase":        s.Phase,
			"kind":         s.Kind,
			"parent_phase": s.ParentPhase,
			"start":        s.StartWall,
			"run_id":       t.runID,
			"attempt":      t.attempt,
			"worker":       t.worker,
			"model":        s.Meta.Model,
			"prompt_hash":  s.Meta.PromptHash,
			"visit":        s.Meta.Visit,
			"unit":         s.Meta.Unit,
		})
	}
	return s
}

func (r *Run) startStateSpan(phase string, meta spanMeta) *span {
	if r == nil || r.Telemetry == nil {
		return nil
	}
	return r.Telemetry.begin(nil, phase, "state", meta)
}

func (r *Run) startSubphase(phase string, meta spanMeta) *span {
	if r == nil || r.Telemetry == nil {
		return nil
	}
	return r.Telemetry.begin(r.Telemetry.currentParent(), phase, "subphase", meta)
}
