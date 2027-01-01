package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxDistillProposals  = 5
	maxProposalTextBytes = 16 * 1024
)

// RuleProposal is a single host-validated Field Guide change proposed by the distiller.
type RuleProposal struct {
	ID           string   `json:"id"`
	Target       string   `json:"target"`
	Action       string   `json:"action"` // "add" | "update" | "remove"
	Rationale    string   `json:"rationale"`
	Evidence     []string `json:"evidence"`
	ProposedText string   `json:"proposed_text"`
}

// DistillResult is the JSON output schema of the Distill step.
type DistillResult struct {
	Status    string         `json:"status"` // "proposals" | "none" | "blocked"
	Proposals []RuleProposal `json:"proposals"`
}

// DistillEvidenceContext lists the verifiable run, commit, and file references
// from the curated evidence bundle and Field Guide directory.
type DistillEvidenceContext struct {
	ValidRunRefs map[string]bool
	ValidCommits []string
	ValidFiles   map[string]bool
}

func validateProposalTarget(target string) error {
	if strings.TrimSpace(target) == "" {
		return fmt.Errorf("proposal target must not be empty")
	}
	if strings.Contains(target, "\\") {
		return fmt.Errorf("proposal target %q must use forward slashes", target)
	}
	if strings.HasPrefix(target, "/") {
		return fmt.Errorf("proposal target %q must be relative", target)
	}
	clean := path.Clean(target)
	if clean != target {
		return fmt.Errorf("proposal target %q must be a clean relative path", target)
	}
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return fmt.Errorf("proposal target %q escapes field-guide root", target)
	}
	if !strings.HasPrefix(clean, "rules/") || len(clean) <= len("rules/") {
		return fmt.Errorf("proposal target %q must be under rules/", target)
	}
	if path.Ext(clean) != ".md" {
		return fmt.Errorf("proposal target %q must be a .md file", target)
	}
	return nil
}

func verifyEvidenceRef(ref string, ctx DistillEvidenceContext) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("evidence reference must not be empty")
	}
	kind, val, ok := strings.Cut(ref, ":")
	if !ok || strings.TrimSpace(val) == "" {
		return fmt.Errorf("invalid evidence reference %q (expected run:<id>, commit:<sha>, or file:<path>)", ref)
	}
	val = strings.TrimSpace(val)
	switch kind {
	case "run":
		if ctx.ValidRunRefs[val] {
			return nil
		}
		return fmt.Errorf("unverifiable run evidence reference %q", ref)
	case "commit":
		if len(val) < 7 {
			return fmt.Errorf("commit evidence reference %q too short", ref)
		}
		for _, sha := range ctx.ValidCommits {
			if strings.HasPrefix(sha, val) || sha == val {
				return nil
			}
		}
		return fmt.Errorf("unverifiable commit evidence reference %q", ref)
	case "file":
		clean := path.Clean(strings.ReplaceAll(val, "\\", "/"))
		if ctx.ValidFiles[clean] || ctx.ValidFiles[val] {
			return nil
		}
		return fmt.Errorf("unverifiable file evidence reference %q", ref)
	default:
		return fmt.Errorf("unsupported evidence reference kind %q in %q", kind, ref)
	}
}

// validateDistillStructure validates proposal structure, caps, targets, and duplicates/contradictions.
func validateDistillStructure(res *DistillResult) error {
	if res == nil {
		return fmt.Errorf("distill result is nil")
	}
	switch res.Status {
	case "proposals":
		if len(res.Proposals) == 0 {
			return fmt.Errorf("distill status is proposals but proposals list is empty")
		}
	case "none", "blocked":
		if len(res.Proposals) > 0 {
			return fmt.Errorf("distill status %q must not include proposals", res.Status)
		}
		return nil
	default:
		return fmt.Errorf("invalid distill status %q", res.Status)
	}
	if len(res.Proposals) > maxDistillProposals {
		return fmt.Errorf("distill returned %d proposals, max is %d", len(res.Proposals), maxDistillProposals)
	}

	seenIDs := map[string]bool{}
	seenTargets := map[string]bool{}
	for i, p := range res.Proposals {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			return fmt.Errorf("proposal[%d] id must not be empty", i)
		}
		if seenIDs[id] {
			return fmt.Errorf("duplicate proposal id %q", id)
		}
		seenIDs[id] = true

		if err := validateProposalTarget(p.Target); err != nil {
			return fmt.Errorf("proposal %q: %w", id, err)
		}
		if seenTargets[p.Target] {
			return fmt.Errorf("duplicate or conflicting proposal for target %q", p.Target)
		}
		seenTargets[p.Target] = true

		switch p.Action {
		case "add", "update":
			if strings.TrimSpace(p.ProposedText) == "" {
				return fmt.Errorf("proposal %q (%s) must have non-empty proposed_text", id, p.Action)
			}
		case "remove":
		default:
			return fmt.Errorf("proposal %q has invalid action %q", id, p.Action)
		}
		if len(p.ProposedText) > maxProposalTextBytes {
			return fmt.Errorf("proposal %q proposed_text exceeds %d bytes", id, maxProposalTextBytes)
		}
		if strings.TrimSpace(p.Rationale) == "" {
			return fmt.Errorf("proposal %q rationale must not be empty", id)
		}
		if len(p.Evidence) == 0 {
			return fmt.Errorf("proposal %q must cite at least one evidence reference", id)
		}
	}
	return nil
}

// validateDistillResult validates structure plus evidence verification against the curated bundle.
func validateDistillResult(res *DistillResult, ctx DistillEvidenceContext) error {
	if err := validateDistillStructure(res); err != nil {
		return err
	}
	for _, p := range res.Proposals {
		for _, ref := range p.Evidence {
			if err := verifyEvidenceRef(ref, ctx); err != nil {
				return fmt.Errorf("proposal %q: %w", p.ID, err)
			}
		}
	}
	return nil
}

func buildDistillEvidenceContext(r *Run, scratchDir, bundleDir, fgDir string) DistillEvidenceContext {
	ctx := DistillEvidenceContext{
		ValidRunRefs: map[string]bool{"current": true, "session.md": true},
		ValidFiles:   map[string]bool{},
	}
	seenCommits := map[string]bool{}
	addCommit := func(sha string) {
		sha = strings.TrimSpace(sha)
		if sha != "" && sha != "unknown" && !seenCommits[sha] {
			seenCommits[sha] = true
			ctx.ValidCommits = append(ctx.ValidCommits, sha)
		}
	}
	if r != nil {
		if r.ID.Issue > 0 {
			ctx.ValidRunRefs[fmt.Sprintf("issue-%d", r.ID.Issue)] = true
			ctx.ValidRunRefs[r.ID.String()] = true
		}
		if r.Ctx != nil {
			if r.Ctx.Issue > 0 {
				ctx.ValidRunRefs[fmt.Sprintf("issue-%d", r.Ctx.Issue)] = true
			}
			addCommit(r.Ctx.CommitSHA)
			for _, f := range r.Ctx.Files {
				if clean := path.Clean(strings.ReplaceAll(f, "\\", "/")); clean != "." {
					ctx.ValidFiles[clean] = true
				}
			}
			if r.Ctx.Repo != "" {
				if head, err := gitOutput(r.Ctx.Repo, "rev-parse", "HEAD"); err == nil {
					addCommit(head)
				}
			}
		}
		r.recordMu.RLock()
		if r.Record != nil {
			addCommit(r.Record.CommitSHA)
			addCommit(r.Record.PRHead)
		}
		r.recordMu.RUnlock()
	}
	events, _ := collectSessionEvents(scratchDir)
	for _, ev := range events {
		addCommit(ev.Commit)
	}
	if bundleDir != "" {
		if entries, err := os.ReadDir(bundleDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					ctx.ValidFiles[e.Name()] = true
				}
			}
		}
	}
	if fgDir != "" {
		_ = filepath.WalkDir(fgDir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if rel, rerr := filepath.Rel(fgDir, p); rerr == nil {
				ctx.ValidFiles[filepath.ToSlash(rel)] = true
			}
			return nil
		})
	}
	sort.Strings(ctx.ValidCommits)
	return ctx
}

func copyPrivateFile(src, dst string, maxBytes int64) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if maxBytes > 0 && int64(len(b)) > maxBytes {
		b = append(b[:maxBytes], []byte("\n...(truncated)\n")...)
	}
	return writeFileAtomic(dst, b, privateFileMode)
}

// prepareDistillBundle populates bundleDir with only curated read-only evidence:
// session.md, human annotations, and approved diff.patch. Never raw transcripts or host secrets.
func prepareDistillBundle(r *Run, scratchDir, bundleDir, fgDir string) (DistillEvidenceContext, error) {
	if err := os.MkdirAll(bundleDir, privateDirMode); err != nil {
		return DistillEvidenceContext{}, err
	}
	sessionPath := filepath.Join(scratchDir, "session.md")
	if _, err := os.Stat(sessionPath); errors.Is(err, os.ErrNotExist) {
		if werr := writeSessionMarkdown(r, "", time.Now().UTC()); werr != nil {
			return DistillEvidenceContext{}, fmt.Errorf("generate session.md for distill: %w", werr)
		}
	}
	if err := copyPrivateFile(sessionPath, filepath.Join(bundleDir, "session.md"), 0); err != nil {
		return DistillEvidenceContext{}, fmt.Errorf("bundle session.md: %w", err)
	}
	for _, name := range []string{"annotations.json", "annotations.md"} {
		src := filepath.Join(scratchDir, name)
		if st, err := os.Stat(src); err == nil && !st.IsDir() {
			if cerr := copyPrivateFile(src, filepath.Join(bundleDir, name), 64*1024); cerr != nil {
				return DistillEvidenceContext{}, fmt.Errorf("bundle %s: %w", name, cerr)
			}
		}
	}
	var diffRel string
	if r != nil {
		r.recordMu.RLock()
		if r.Record != nil {
			diffRel = r.Record.DiffArtifact
		}
		r.recordMu.RUnlock()
	}
	if diffRel != "" {
		cleanRel := filepath.Clean(filepath.FromSlash(diffRel))
		if filepath.IsLocal(cleanRel) {
			diffSrc := filepath.Join(scratchDir, cleanRel)
			if st, err := os.Stat(diffSrc); err == nil && !st.IsDir() {
				if cerr := copyPrivateFile(diffSrc, filepath.Join(bundleDir, "diff.patch"), maxDiff); cerr != nil {
					return DistillEvidenceContext{}, fmt.Errorf("bundle diff.patch: %w", cerr)
				}
			}
		}
	}
	return buildDistillEvidenceContext(r, scratchDir, bundleDir, fgDir), nil
}

func renderDistillProposalMarkdown(res *DistillResult, fgDir string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# Field Guide Distill Proposals (%s)\n\n", res.Status))
	if len(res.Proposals) == 0 {
		b.WriteString("_No rule proposals._\n")
		return b.String()
	}
	for _, p := range res.Proposals {
		b.WriteString(fmt.Sprintf("## %s: `%s` (%s)\n\n", p.ID, p.Target, p.Action))
		b.WriteString(fmt.Sprintf("**Rationale:** %s\n\n", p.Rationale))
		b.WriteString("**Evidence:**\n")
		for _, ev := range p.Evidence {
			b.WriteString(fmt.Sprintf("- `%s`\n", ev))
		}
		b.WriteString("\n**Preview:**\n```diff\n")
		b.WriteString(renderProposalDiff(fgDir, p))
		b.WriteString("```\n\n")
	}
	return b.String()
}

func renderProposalDiff(fgDir string, p RuleProposal) string {
	var oldText string
	if fgDir != "" {
		if b, err := os.ReadFile(filepath.Join(fgDir, filepath.FromSlash(p.Target))); err == nil {
			oldText = string(b)
		}
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("--- a/%s\n+++ b/%s\n", p.Target, p.Target))
	if oldText != "" {
		for _, line := range strings.Split(strings.TrimSuffix(oldText, "\n"), "\n") {
			b.WriteString("-" + line + "\n")
		}
	}
	if p.Action != "remove" && p.ProposedText != "" {
		for _, line := range strings.Split(strings.TrimSuffix(p.ProposedText, "\n"), "\n") {
			b.WriteString("+" + line + "\n")
		}
	}
	return b.String()
}

// writeDistillProposal writes validated proposals into quarantine (<scratch>/field-guide-proposals/)
// with private permissions (0700 dir, 0600 files).
func writeDistillProposal(scratchDir string, res *DistillResult, fgDir string, now time.Time) (string, string, error) {
	if scratchDir == "" {
		return "", "", fmt.Errorf("scratch directory is empty")
	}
	dir := filepath.Join(scratchDir, "field-guide-proposals")
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		return "", "", err
	}
	stamp := now.UTC().Format("20060102T150405Z")
	jsonPath := filepath.Join(dir, stamp+".json")
	mdPath := filepath.Join(dir, stamp+".md")
	for i := 1; i < 100; i++ {
		if _, err := os.Stat(jsonPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		jsonPath = filepath.Join(dir, fmt.Sprintf("%s-%d.json", stamp, i))
		mdPath = filepath.Join(dir, fmt.Sprintf("%s-%d.md", stamp, i))
	}
	if err := writeJSONAtomic(jsonPath, res, true); err != nil {
		return "", "", err
	}
	md := renderDistillProposalMarkdown(res, fgDir)
	if err := writeFileAtomic(mdPath, []byte(md), privateFileMode); err != nil {
		return "", "", err
	}
	return jsonPath, mdPath, nil
}

// distillRun executes the proposal-only Distill step against a run's curated evidence bundle.
func distillRun(ctx context.Context, scratchDir, repo string, profile Profile, sb SandboxConfig) (*DistillResult, string, string, error) {
	if strings.TrimSpace(scratchDir) == "" {
		return nil, "", "", fmt.Errorf("scratch directory is required")
	}
	if profile.FieldGuideDir == "" {
		if saved, err := loadRunProfile(scratchDir); err == nil && saved.FieldGuideDir != "" {
			profile.FieldGuideDir = saved.FieldGuideDir
		}
	}
	if profile.FieldGuideDir == "" {
		return nil, "", "", fmt.Errorf("field_guide_dir must be configured to run distill")
	}
	c := &Ctx{}
	if b, err := os.ReadFile(filepath.Join(scratchDir, "ctx.json")); err == nil {
		_ = json.Unmarshal(b, c)
	}
	if repo != "" {
		c.Repo = repo
	}
	c.Scratch = scratchDir
	c.RunBudget, c.Cost, c.CostUnknown = 0, 0, 0

	fgDir, err := validateFieldGuideDirRuntime(profile.FieldGuideDir, c.Repo)
	if err != nil {
		return nil, "", "", err
	}

	issue := max(c.Issue, 1)
	id := RunID{Repo: canonicalMainRepo(c.Repo), Issue: issue, Attempt: 0}
	if rec, err := LoadRunRecord(scratchDir); err == nil {
		if parsed, perr := ParseRunID(rec.RunID); perr == nil {
			id = parsed
		}
	}
	if id.Repo == "" {
		id.Repo = filepath.Clean(scratchDir)
	}
	r, err := NewRun(id, profile, ctx, RunOptions{
		Ctx:        c,
		Budget:     NewBudget(0, profile.SessionLimit),
		Sandbox:    sb,
		ScratchDir: scratchDir,
	})
	if err != nil {
		return nil, "", "", err
	}
	if _, err := ensurePromptManifest(r); err != nil {
		return nil, "", "", err
	}

	bundleDir, err := os.MkdirTemp("", "agent-sm-distill-*")
	if err != nil {
		return nil, "", "", err
	}
	defer os.RemoveAll(bundleDir)

	evCtx, err := prepareDistillBundle(r, scratchDir, bundleDir, fgDir)
	if err != nil {
		return nil, "", "", err
	}
	r.distillBundle = bundleDir

	bundleView := bundleDir
	if sb.Mode == "podman" && !sb.Off {
		bundleView = "/sm"
	}
	in := PromptInput{
		State: Distill,
		Preamble: fmt.Sprintf("Distill run for issue #%d.\nCurated evidence bundle (read-only): %s (session.md, annotations if present, diff.patch if present).\nField guide (read-only): %s",
			c.Issue, bundleView, fieldGuideMount),
	}
	var res DistillResult
	if o := agentPrompt(r, Distill, in, &res); o != Ok {
		return nil, "", "", fmt.Errorf("distill session ended %s", o)
	}
	if err := validateDistillResult(&res, evCtx); err != nil {
		return nil, "", "", fmt.Errorf("distill output rejected: %w", err)
	}
	jsonPath, mdPath, err := writeDistillProposal(scratchDir, &res, fgDir, time.Now().UTC())
	if err != nil {
		return nil, "", "", err
	}
	return &res, jsonPath, mdPath, nil
}

// applyDistillProposal validates a quarantined proposal JSON, renders its diff,
// requires explicit approval, applies changes atomically to fgDir, and commits if fgDir is a git repo.
func applyDistillProposal(proposalPath, fgDir string, approve bool, confirm func(preview string) bool) error {
	realFG, err := validateFieldGuideDir(fgDir)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(proposalPath)
	if err != nil {
		return fmt.Errorf("read proposal: %w", err)
	}
	var res DistillResult
	if err := json.Unmarshal(b, &res); err != nil {
		return fmt.Errorf("parse proposal: %w", err)
	}
	if err := validateDistillStructure(&res); err != nil {
		return fmt.Errorf("invalid proposal: %w", err)
	}
	if res.Status != "proposals" || len(res.Proposals) == 0 {
		return fmt.Errorf("proposal %s has no actionable proposals (status=%s)", proposalPath, res.Status)
	}

	preview := renderDistillProposalMarkdown(&res, realFG)
	if !approve {
		if confirm == nil || !confirm(preview) {
			return fmt.Errorf("refusing to apply distill proposal without explicit approval (--approve)")
		}
	}

	// Pre-flight check all target preconditions before mutating any file.
	for _, p := range res.Proposals {
		dst := filepath.Join(realFG, filepath.FromSlash(p.Target))
		_, statErr := os.Stat(dst)
		switch p.Action {
		case "add":
			if statErr == nil {
				return fmt.Errorf("cannot add %s: file already exists", p.Target)
			}
			if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
		case "update", "remove":
			if statErr != nil {
				return fmt.Errorf("cannot %s %s: %w", p.Action, p.Target, statErr)
			}
		}
	}

	var changed []string
	for _, p := range res.Proposals {
		dst := filepath.Join(realFG, filepath.FromSlash(p.Target))
		switch p.Action {
		case "add", "update":
			text := p.ProposedText
			if !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			if err := writeFileAtomic(dst, []byte(text), 0o644); err != nil {
				return fmt.Errorf("write %s: %w", p.Target, err)
			}
		case "remove":
			if err := os.Remove(dst); err != nil {
				return fmt.Errorf("remove %s: %w", p.Target, err)
			}
		}
		changed = append(changed, filepath.FromSlash(p.Target))
	}

	if out, err := gitOutput(realFG, "rev-parse", "--is-inside-work-tree"); err == nil && strings.TrimSpace(out) == "true" {
		addArgs := append([]string{"add", "-A", "--"}, changed...)
		if out, err := gitOutput(realFG, addArgs...); err != nil {
			return fmt.Errorf("git add in field_guide_dir: %s: %w", strings.TrimSpace(out), err)
		}
		msg := fmt.Sprintf("field-guide: apply distill proposal %s", filepath.Base(proposalPath))
		if out, err := gitOutput(realFG, "commit", "-m", msg); err != nil {
			return fmt.Errorf("git commit in field_guide_dir: %s: %w", strings.TrimSpace(out), err)
		}
	}
	return nil
}

func promptTerminalApproval(in io.Reader, out io.Writer, preview string) bool {
	if in == nil || out == nil {
		return false
	}
	fmt.Fprintln(out, preview)
	fmt.Fprint(out, "Apply these Field Guide changes? Type 'yes' to confirm: ")
	sc := bufio.NewScanner(in)
	if !sc.Scan() {
		return false
	}
	return strings.TrimSpace(sc.Text()) == "yes"
}

func distillCLI(ctx context.Context, prof Profile, sb SandboxConfig, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: agent-sm distill <scratch-dir> [--repo <dir>] | agent-sm distill apply <scratch-dir> --proposal <file> [--approve]")
	}
	if args[0] == "apply" {
		var scratchDir, proposalPath string
		var approve bool
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--proposal":
				if i+1 >= len(args) {
					return fmt.Errorf("--proposal requires a path")
				}
				proposalPath = args[i+1]
				i++
			case "--approve":
				approve = true
			default:
				if scratchDir == "" && !strings.HasPrefix(args[i], "-") {
					scratchDir = args[i]
				} else {
					return fmt.Errorf("unknown distill apply argument %q", args[i])
				}
			}
		}
		if proposalPath == "" {
			return fmt.Errorf("distill apply requires --proposal <file>")
		}
		fgDir := prof.FieldGuideDir
		if fgDir == "" && scratchDir != "" {
			if saved, err := loadRunProfile(scratchDir); err == nil {
				fgDir = saved.FieldGuideDir
			}
		}
		if fgDir == "" {
			return fmt.Errorf("field_guide_dir must be configured to apply distill proposals")
		}
		return applyDistillProposal(proposalPath, fgDir, approve, func(preview string) bool {
			return promptTerminalApproval(os.Stdin, os.Stderr, preview)
		})
	}

	var scratchDir, repo string
	for i := 0; i < len(args); i++ {
		if args[i] == "--repo" {
			if i+1 >= len(args) {
				return fmt.Errorf("--repo requires a directory")
			}
			repo = args[i+1]
			i++
		} else if scratchDir == "" && !strings.HasPrefix(args[i], "-") {
			scratchDir = args[i]
		} else {
			return fmt.Errorf("unknown distill argument %q", args[i])
		}
	}
	if scratchDir == "" {
		return fmt.Errorf("distill requires <scratch-dir>")
	}
	res, jsonPath, mdPath, err := distillRun(ctx, scratchDir, repo, prof, sb)
	if err != nil {
		return err
	}
	fmt.Printf("status=%s proposals=%d json=%s md=%s\n", res.Status, len(res.Proposals), jsonPath, mdPath)
	return nil
}
