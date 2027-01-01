package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	fieldGuideMount      = "/field-guide"
	fieldGuideIndexMount = "/field-guide/init.md"
	fieldGuidePointer    = "\n\nField guide (read-only, read on demand): " + fieldGuideIndexMount
)

func fieldGuidePointerText() string {
	return fieldGuidePointer
}

func canonicalExistingDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("directory path must not be blank")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(realPath)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("must be a directory: %s", realPath)
	}
	return filepath.Clean(realPath), nil
}

// validateFieldGuideDir validates static operator safety invariants for field_guide_dir:
// it must be an existing directory outside the user's home root.
func validateFieldGuideDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("field_guide_dir must not be blank")
	}
	realDir, err := canonicalExistingDir(dir)
	if err != nil {
		return "", fmt.Errorf("field_guide_dir: %w", err)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		realHome := filepath.Clean(home)
		if resolved, rerr := filepath.EvalSymlinks(realHome); rerr == nil {
			realHome = filepath.Clean(resolved)
		}
		if within(realHome, realDir) {
			return "", fmt.Errorf("field_guide_dir (%s) must be outside the user home root (%s)", realDir, realHome)
		}
	}
	return realDir, nil
}

// validateFieldGuideDirRuntime validates static invariants plus runtime containment:
// field_guide_dir must not be inside the target checkout or main repository (or vice versa).
func validateFieldGuideDirRuntime(dir, repo string) (string, error) {
	realDir, err := validateFieldGuideDir(dir)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(repo) == "" {
		return realDir, nil
	}
	candidates := []string{repo}
	if mainRepo := canonicalMainRepo(repo); mainRepo != "" && mainRepo != repo {
		candidates = append(candidates, mainRepo)
	}
	for _, cand := range candidates {
		absRepo, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		realRepo := filepath.Clean(absRepo)
		if resolved, rerr := filepath.EvalSymlinks(realRepo); rerr == nil {
			realRepo = filepath.Clean(resolved)
		}
		if within(realRepo, realDir) || within(realDir, realRepo) {
			return "", fmt.Errorf("field_guide_dir (%s) must be outside the target checkout (%s)", realDir, realRepo)
		}
	}
	return realDir, nil
}

func fieldGuideVisiblePath(fgDir string, sb SandboxConfig) string {
	if sb.Off {
		return fgDir
	}
	return fieldGuideMount
}

// resolveConfinedPath resolves rel inside realRoot, following symlinks on the target
// (or its longest existing ancestor for new paths) and rejecting any symlink escape or dangling symlink.
func resolveConfinedPath(realRoot, rel string) (string, error) {
	if strings.TrimSpace(realRoot) == "" {
		return "", fmt.Errorf("confinement root must not be blank")
	}
	canonRoot, err := canonicalExistingDir(realRoot)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("path must not be blank")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q must be relative", rel)
	}
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("path %q escapes root", rel)
		}
	}
	cleanRel := filepath.Clean(rel)
	if !filepath.IsLocal(cleanRel) {
		return "", fmt.Errorf("path %q escapes root", rel)
	}
	target := filepath.Join(canonRoot, cleanRel)
	cur := target
	var tail []string
	for {
		fi, lerr := os.Lstat(cur)
		if lerr == nil {
			resolved, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("path %q contains unresolvable symlink %q: %w", rel, cur, rerr)
				}
				return "", fmt.Errorf("resolve path %q: %w", rel, rerr)
			}
			resolved = filepath.Clean(resolved)
			if !within(canonRoot, resolved) {
				return "", fmt.Errorf("path %q escapes root %s", rel, canonRoot)
			}
			candidate := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				candidate = filepath.Join(candidate, tail[i])
			}
			candidate = filepath.Clean(candidate)
			if !within(canonRoot, candidate) {
				return "", fmt.Errorf("path %q escapes root %s", rel, canonRoot)
			}
			return candidate, nil
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return "", fmt.Errorf("stat path %q: %w", rel, lerr)
		}
		parent := filepath.Dir(cur)
		if parent == cur || !within(canonRoot, cur) {
			return "", fmt.Errorf("path %q has no existing ancestor under %s", rel, canonRoot)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// fieldGuideInitDigest reads <hostDir>/init.md and returns its sha256:<hex> digest.
func fieldGuideInitDigest(hostDir string) (string, error) {
	realDir, err := validateFieldGuideDir(hostDir)
	if err != nil {
		return "", err
	}
	initPath, err := resolveConfinedPath(realDir, "init.md")
	if err != nil {
		return "", fmt.Errorf("field_guide_dir init.md: %w", err)
	}
	st, err := os.Stat(initPath)
	if err != nil {
		return "", fmt.Errorf("field_guide_dir init.md: %w", err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("field_guide_dir init.md must be a file, not a directory")
	}
	b, err := os.ReadFile(initPath)
	if err != nil {
		return "", fmt.Errorf("read field_guide_dir init.md: %w", err)
	}
	return "sha256:" + sha256Hex(b), nil
}

// Annotation is a human-authored note recorded alongside a run.
type Annotation struct {
	At     string `json:"at,omitempty"`
	Author string `json:"author,omitempty"`
	Body   string `json:"body"`
}

// AnnotationsFile is the typed schema for <scratch>/annotations.json.
type AnnotationsFile struct {
	Annotations []Annotation `json:"annotations"`
}

// GitSnapshot captures deterministic git hashes for session.md.
type GitSnapshot struct {
	HeadSHA     string
	HeadTree    string
	StagedTree  string
	StagedFiles []string
}

// TranscriptRef summarizes one transcript directory under <scratch>/transcripts/.
type TranscriptRef struct {
	RelPath    string
	HasRequest bool
	HasResult  bool
	State      string
	Out        string
}

// SessionEvent summarizes one line from events.jsonl.
type SessionEvent struct {
	Time   string
	Event  string
	State  string
	Out    string
	Err    string
	Commit string
}

// SessionData holds all inputs to renderSessionMarkdown.
type SessionData struct {
	Ctx           Ctx
	Exit          Exit
	GeneratedAt   time.Time
	ManifestHash  string
	Annotations   []Annotation
	AnnotationsMD string
	RecordNotes   map[string]any
	Git           GitSnapshot
	Transcripts   []TranscriptRef
	Events        []SessionEvent
	EventsOmitted int
}

func captureGitSnapshot(repo string) GitSnapshot {
	snap := GitSnapshot{
		HeadSHA:    "unknown",
		HeadTree:   "unknown",
		StagedTree: "unknown",
	}
	if strings.TrimSpace(repo) == "" {
		return snap
	}
	st, err := os.Stat(repo)
	if err != nil || !st.IsDir() {
		return snap
	}
	if out, err := gitOutput(repo, "rev-parse", "HEAD"); err == nil {
		if v := strings.TrimSpace(out); v != "" {
			snap.HeadSHA = v
		}
	}
	if out, err := gitOutput(repo, "rev-parse", "HEAD^{tree}"); err == nil {
		if v := strings.TrimSpace(out); v != "" {
			snap.HeadTree = v
		}
	}
	// Note: `git write-tree` writes the current index tree object into the repo's object store.
	if out, err := gitOutput(repo, "write-tree"); err == nil {
		if v := strings.TrimSpace(out); v != "" {
			snap.StagedTree = v
		}
	}
	if out, err := gitOutput(repo, "diff", "--cached", "--name-only"); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				snap.StagedFiles = append(snap.StagedFiles, line)
			}
		}
		sort.Strings(snap.StagedFiles)
	}
	return snap
}

func collectTranscriptRefs(scratch string) []TranscriptRef {
	if scratch == "" {
		return nil
	}
	tDir := filepath.Join(scratch, "transcripts")
	entries, err := os.ReadDir(tDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	refs := make([]TranscriptRef, 0, len(names))
	for _, name := range names {
		sub := filepath.Join(tDir, name)
		ref := TranscriptRef{RelPath: filepath.ToSlash(filepath.Join("transcripts", name))}
		if _, err := os.Stat(filepath.Join(sub, "request.json")); err == nil {
			ref.HasRequest = true
		}
		if b, err := os.ReadFile(filepath.Join(sub, "result.json")); err == nil {
			ref.HasResult = true
			var res struct {
				State string `json:"state"`
				Out   string `json:"out"`
			}
			if json.Unmarshal(b, &res) == nil {
				ref.State = res.State
				ref.Out = res.Out
			}
		}
		refs = append(refs, ref)
	}
	return refs
}

const maxSessionEvents = 200

func collectSessionEvents(scratch string) ([]SessionEvent, int) {
	if scratch == "" {
		return nil, 0
	}
	f, err := os.Open(filepath.Join(scratch, "events.jsonl"))
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	var all []SessionEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var raw map[string]any
		if json.Unmarshal([]byte(line), &raw) != nil {
			continue
		}
		ev := SessionEvent{
			Time:   stringField(raw["t"]),
			Event:  stringField(raw["event"]),
			State:  stringField(raw["state"]),
			Out:    stringField(raw["out"]),
			Err:    stringField(raw["err"]),
			Commit: stringField(raw["commit"]),
		}
		if ev.Event == "" {
			if exitVal := stringField(raw["exit"]); exitVal != "" {
				ev.Event = "exit:" + exitVal
			}
		}
		all = append(all, ev)
	}
	if len(all) <= maxSessionEvents {
		return all, 0
	}
	head := all[:20]
	tail := all[len(all)-(maxSessionEvents-20):]
	omitted := len(all) - maxSessionEvents
	out := make([]SessionEvent, 0, maxSessionEvents)
	out = append(out, head...)
	out = append(out, tail...)
	return out, omitted
}

func stringField(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func collectAnnotations(scratch string) ([]Annotation, string) {
	if scratch == "" {
		return nil, ""
	}
	var anns []Annotation
	if b, err := os.ReadFile(filepath.Join(scratch, "annotations.json")); err == nil {
		var af AnnotationsFile
		if json.Unmarshal(b, &af) == nil {
			anns = af.Annotations
		}
	}
	var md string
	if b, err := os.ReadFile(filepath.Join(scratch, "annotations.md")); err == nil {
		md = strings.TrimSpace(string(b))
	}
	return anns, md
}

func collectSessionData(r *Run, exit Exit, now time.Time) SessionData {
	data := SessionData{
		Exit:        exit,
		GeneratedAt: now.UTC(),
	}
	if r == nil {
		return data
	}
	if r.Ctx != nil {
		data.Ctx = *r.Ctx
	}
	scratch := r.scratchDir
	if scratch == "" && r.Ctx != nil {
		scratch = r.Ctx.Scratch
	}
	if r.Manifest != nil && r.Manifest.ManifestHash != "" {
		data.ManifestHash = r.Manifest.ManifestHash
	} else if scratch != "" {
		if m, err := loadPromptManifest(scratch); err == nil {
			data.ManifestHash = m.ManifestHash
		}
	}
	var recordAnns []Annotation
	r.recordMu.RLock()
	if r.Record != nil {
		if data.Ctx.CommitSHA == "" && r.Record.CommitSHA != "" {
			data.Ctx.CommitSHA = r.Record.CommitSHA
		}
		if data.Ctx.CommitSHA == "" && r.Record.PRHead != "" {
			data.Ctx.CommitSHA = r.Record.PRHead
		}
		for _, ha := range r.Record.HumanAnnotations {
			recordAnns = append(recordAnns, Annotation{
				At:     ha.CreatedAt,
				Author: ha.Source,
				Body:   ha.Text,
			})
		}
		if len(r.Record.Annotations) > 0 {
			data.RecordNotes = make(map[string]any, len(r.Record.Annotations))
			for k, v := range r.Record.Annotations {
				data.RecordNotes[k] = v
			}
		}
	}
	r.recordMu.RUnlock()

	if data.Ctx.Repo != "" {
		data.Git = captureGitSnapshot(data.Ctx.Repo)
	} else {
		data.Git = GitSnapshot{HeadSHA: "unknown", HeadTree: "unknown", StagedTree: "unknown"}
	}
	data.Annotations, data.AnnotationsMD = collectAnnotations(scratch)
	if len(recordAnns) > 0 {
		data.Annotations = append(data.Annotations, recordAnns...)
	}
	data.Transcripts = collectTranscriptRefs(scratch)
	data.Events, data.EventsOmitted = collectSessionEvents(scratch)
	return data
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}

const (
	maxSessionTitleBytes     = 512
	maxSessionObjectiveBytes = 4 * 1024
	maxSessionEvidenceBytes  = 16 * 1024
	maxSessionSummaryBytes   = 8 * 1024
	maxSessionVerdictBytes   = 4 * 1024
	maxSessionFeedbackBytes  = 8 * 1024

	untrustedSessionStart = "--- untrusted session data ---"
	untrustedSessionEnd   = "--- end untrusted session data ---"
)

func capUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "\n...(truncated)"
}

func formatUntrustedSessionBlock(s string, maxBytes int) string {
	capped := capUTF8Bytes(strings.TrimSpace(s), maxBytes)
	capped = strings.ReplaceAll(capped, untrustedSessionStart, "--- untrusted session data (literal) ---")
	capped = strings.ReplaceAll(capped, untrustedSessionEnd, "--- end untrusted session data (literal) ---")
	return untrustedSessionStart + "\n" + capped + "\n" + untrustedSessionEnd
}

// renderSessionMarkdown deterministically renders SessionData into markdown (zero LLM calls).
func renderSessionMarkdown(data SessionData) string {
	var b strings.Builder
	c := data.Ctx
	exitStr := string(data.Exit)
	if exitStr == "" {
		exitStr = "unknown"
	}
	b.WriteString(fmt.Sprintf("# Session Summary — Issue #%d\n\n", c.Issue))

	b.WriteString("## Run Metadata\n\n")
	b.WriteString(fmt.Sprintf("- **Issue**: #%d (%s)\n", c.Issue, orUnknown(capUTF8Bytes(c.Title, maxSessionTitleBytes))))
	if c.IssueURL != "" {
		b.WriteString(fmt.Sprintf("- **Issue URL**: %s\n", c.IssueURL))
	}
	b.WriteString(fmt.Sprintf("- **Repo**: %s\n", orUnknown(c.Repo)))
	b.WriteString(fmt.Sprintf("- **Branch**: %s\n", orUnknown(c.Branch)))
	b.WriteString(fmt.Sprintf("- **Base**: %s\n", orUnknown(c.Base)))
	b.WriteString(fmt.Sprintf("- **Exit**: %s\n", exitStr))
	b.WriteString(fmt.Sprintf("- **Generated At**: %s\n", data.GeneratedAt.UTC().Format(time.RFC3339)))
	b.WriteString(fmt.Sprintf("- **Manifest Hash**: %s\n", orUnknown(data.ManifestHash)))
	b.WriteString(fmt.Sprintf("- **Final Commit SHA**: %s\n", orUnknown(c.CommitSHA)))
	if c.PR != "" {
		b.WriteString(fmt.Sprintf("- **PR**: #%s (merged=%t)\n", c.PR, c.Merged))
	}
	b.WriteString(fmt.Sprintf("- **Rounds**: %d (partial=%t)\n", c.Rounds, c.Partial))
	b.WriteString(fmt.Sprintf("- **Cost**: $%.4f (unknown_sessions=%d)\n\n", c.Cost, c.CostUnknown))

	b.WriteString("## Git State\n\n")
	b.WriteString(fmt.Sprintf("- **HEAD**: %s\n", orUnknown(data.Git.HeadSHA)))
	b.WriteString(fmt.Sprintf("- **HEAD Tree**: %s\n", orUnknown(data.Git.HeadTree)))
	b.WriteString(fmt.Sprintf("- **Staged Tree**: %s\n", orUnknown(data.Git.StagedTree)))
	if len(data.Git.StagedFiles) > 0 {
		b.WriteString("- **Staged Files**:\n")
		for _, f := range data.Git.StagedFiles {
			b.WriteString(fmt.Sprintf("  - `%s`\n", f))
		}
	}
	b.WriteString("\n")

	b.WriteString("## Typed Outputs\n\n")
	b.WriteString(fmt.Sprintf("- **Objective**: %s\n", orUnknown(capUTF8Bytes(c.Objective, maxSessionObjectiveBytes))))
	if len(c.Points) > 0 {
		b.WriteString("- **Points**:\n")
		for _, pt := range c.Points {
			b.WriteString(fmt.Sprintf("  - %s\n", pt))
		}
	}
	if len(c.Files) > 0 {
		b.WriteString("- **Files**:\n")
		for _, f := range c.Files {
			b.WriteString(fmt.Sprintf("  - `%s`\n", f))
		}
	}
	if c.Verification != "" {
		b.WriteString(fmt.Sprintf("- **Verification**: %s\n", c.Verification))
	}
	if len(c.Units) > 0 {
		b.WriteString("- **Units**:\n")
		for _, u := range c.Units {
			b.WriteString(fmt.Sprintf("  - `%s`: %s\n", u.ID, u.Title))
		}
	}
	if strings.TrimSpace(c.Evidence) != "" {
		b.WriteString(fmt.Sprintf("\n### Evidence\n\n%s\n", formatUntrustedSessionBlock(c.Evidence, maxSessionEvidenceBytes)))
	}
	if strings.TrimSpace(c.Summary) != "" {
		b.WriteString(fmt.Sprintf("\n### Summary\n\n%s\n", formatUntrustedSessionBlock(c.Summary, maxSessionSummaryBytes)))
	}
	if strings.TrimSpace(c.Verdict) != "" {
		b.WriteString(fmt.Sprintf("\n### Verdict\n\n%s\n", formatUntrustedSessionBlock(c.Verdict, maxSessionVerdictBytes)))
	}
	if strings.TrimSpace(c.Feedback) != "" {
		b.WriteString(fmt.Sprintf("\n### Feedback\n\n%s\n", formatUntrustedSessionBlock(c.Feedback, maxSessionFeedbackBytes)))
	}
	b.WriteString("\n")

	b.WriteString("## Human Annotations\n\n")
	if len(data.Annotations) == 0 && data.AnnotationsMD == "" && len(data.RecordNotes) == 0 {
		b.WriteString("_None._\n\n")
	} else {
		for _, a := range data.Annotations {
			author := orUnknown(a.Author)
			at := orUnknown(a.At)
			b.WriteString(fmt.Sprintf("- [%s] (%s): %s\n", at, author, strings.TrimSpace(a.Body)))
		}
		if data.AnnotationsMD != "" {
			b.WriteString("\n" + data.AnnotationsMD + "\n")
		}
		if len(data.RecordNotes) > 0 {
			keys := make([]string, 0, len(data.RecordNotes))
			for k := range data.RecordNotes {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString("\n### Run Record Annotations\n\n")
			for _, k := range keys {
				b.WriteString(fmt.Sprintf("- `%s`: %v\n", k, data.RecordNotes[k]))
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## Transcripts\n\n")
	if len(data.Transcripts) == 0 {
		b.WriteString("_None._\n\n")
	} else {
		for _, tr := range data.Transcripts {
			b.WriteString(fmt.Sprintf("- `%s` (state=%s, out=%s, request=%t, result=%t)\n",
				tr.RelPath, orUnknown(tr.State), orUnknown(tr.Out), tr.HasRequest, tr.HasResult))
		}
		b.WriteString("\n")
	}

	b.WriteString("## Run Events\n\n")
	if len(data.Events) == 0 {
		b.WriteString("_None._\n")
	} else {
		for i, ev := range data.Events {
			if data.EventsOmitted > 0 && i == 20 {
				b.WriteString(fmt.Sprintf("- ... (%d events omitted) ...\n", data.EventsOmitted))
			}
			parts := []string{orUnknown(ev.Time), orUnknown(ev.Event)}
			if ev.State != "" {
				parts = append(parts, "state="+ev.State)
			}
			if ev.Out != "" {
				parts = append(parts, "out="+ev.Out)
			}
			if ev.Commit != "" {
				parts = append(parts, "commit="+ev.Commit)
			}
			if ev.Err != "" {
				parts = append(parts, "err="+ev.Err)
			}
			b.WriteString("- " + strings.Join(parts, " | ") + "\n")
		}
	}
	return b.String()
}

// writeSessionMarkdown deterministically writes <scratch>/session.md with private permissions (0600).
func writeSessionMarkdown(r *Run, exit Exit, now time.Time) error {
	if r == nil {
		return fmt.Errorf("run is nil")
	}
	scratch := r.scratchDir
	if scratch == "" && r.Ctx != nil {
		scratch = r.Ctx.Scratch
	}
	if scratch == "" {
		return fmt.Errorf("run scratch directory is empty")
	}
	data := collectSessionData(r, exit, now)
	md := renderSessionMarkdown(data)
	err := writeFileAtomic(filepath.Join(scratch, "session.md"), []byte(md), privateFileMode)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return err
}
