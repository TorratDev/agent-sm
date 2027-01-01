package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPromptManifestFreezeLoadAndReuse(t *testing.T) {
	scratch := t.TempDir()
	p := defaultProfile("pi")
	r := testRun(t, p, &Ctx{Repo: t.TempDir(), Scratch: scratch, Issue: 7}, "")

	m1, err := ensurePromptManifest(r)
	if err != nil {
		t.Fatalf("ensurePromptManifest #1: %v", err)
	}
	if m1.ManifestHash == "" {
		t.Fatal("ManifestHash is empty")
	}
	for _, state := range []State{Plan, Investigate, Execute, Review, Summarize, Diagnose, Resolve} {
		name := steps[state].Name
		if m1.PromptTree[name] == "" || m1.Models[name] == "" || m1.Schemas[name] == "" {
			t.Fatalf("manifest missing entry for %s: %+v", name, m1)
		}
	}

	// Atomic write: no temp leftovers in scratch.
	entries, err := os.ReadDir(scratch)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "manifest-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp manifest file left behind: %s", e.Name())
		}
	}

	manifestPath := filepath.Join(scratch, "manifest.json")
	info1, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatalf("stat manifest.json: %v", err)
	}

	// Second call on retry/resume loads without rewriting.
	r2 := testRun(t, p, &Ctx{Repo: r.Ctx.Repo, Scratch: scratch, Issue: 7}, "")
	m2, err := ensurePromptManifest(r2)
	if err != nil {
		t.Fatalf("ensurePromptManifest #2: %v", err)
	}
	if m2.ManifestHash != m1.ManifestHash {
		t.Fatalf("reloaded manifest hash = %s, want %s", m2.ManifestHash, m1.ManifestHash)
	}
	info2, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info2.ModTime().Equal(info1.ModTime()) {
		t.Fatalf("manifest.json was rewritten on second ensurePromptManifest")
	}

	// Tampered manifest fails loadPromptManifest.
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var tampered PromptManifest
	if err := json.Unmarshal(raw, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Models["plan"] = "tampered-model"
	tb, _ := json.Marshal(tampered)
	if err := os.WriteFile(manifestPath, tb, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPromptManifest(scratch); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected tampered manifest error, got %v", err)
	}
}

func TestPromptManifestMismatchFailsLoudly(t *testing.T) {
	scratch := t.TempDir()
	p := defaultProfile("pi")
	r1 := testRun(t, p, &Ctx{Repo: t.TempDir(), Scratch: scratch, Issue: 8}, "")
	if _, err := ensurePromptManifest(r1); err != nil {
		t.Fatalf("ensurePromptManifest #1: %v", err)
	}

	p2 := p
	p2.Models = map[string]string{"plan": "different-model"}
	r2 := testRun(t, p2, &Ctx{Repo: r1.Ctx.Repo, Scratch: scratch, Issue: 8}, "")
	if _, err := ensurePromptManifest(r2); err == nil {
		t.Fatal("expected manifest mismatch error when profile/model changed on resume")
	}
}

func TestPromptManifestHashInEventsAndTranscript(t *testing.T) {
	scratch := t.TempDir()
	p := defaultProfile("pi")
	r := testRun(t, p, &Ctx{Repo: t.TempDir(), Scratch: scratch, Issue: 9}, "")
	m, err := ensurePromptManifest(r)
	if err != nil {
		t.Fatalf("ensurePromptManifest: %v", err)
	}

	r.Event(map[string]any{"event": "step-start", "state": "plan"})
	evBytes, err := os.ReadFile(filepath.Join(scratch, "events.jsonl"))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	if !strings.Contains(string(evBytes), `"manifest_hash":"`+m.ManifestHash+`"`) {
		t.Fatalf("events.jsonl missing manifest_hash %s:\n%s", m.ManifestHash, evBytes)
	}

	tr, err := newTranscript(r, Plan)
	if err != nil {
		t.Fatalf("newTranscript: %v", err)
	}
	if err := tr.request([]string{"pi", "-p"}, Plan, func() {}); err != nil {
		t.Fatalf("transcript.request: %v", err)
	}
	_ = tr.finish(Ok)

	reqBytes, err := os.ReadFile(filepath.Join(tr.dir, "request.json"))
	if err != nil {
		t.Fatalf("read request.json: %v", err)
	}
	var req map[string]any
	if err := json.Unmarshal(reqBytes, &req); err != nil {
		t.Fatal(err)
	}
	if req["manifest_hash"] != m.ManifestHash {
		t.Fatalf("request.json manifest_hash = %v, want %s", req["manifest_hash"], m.ManifestHash)
	}
}

func TestPromptManifestReviewLensesAndReconcileDrift(t *testing.T) {
	overlayDir := t.TempDir()
	genericDir := filepath.Join(overlayDir, "generic")
	if err := os.MkdirAll(genericDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lensFile := filepath.Join(genericDir, "review-lens-security.md")
	reconcileFile := filepath.Join(genericDir, "reviewer-reconcile.md")
	if err := os.WriteFile(lensFile, []byte("security lens v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reconcileFile, []byte("reconcile v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	notesDir := t.TempDir()
	reconcileNote := filepath.Join(notesDir, "reviewer-reconcile.md")
	if err := os.WriteFile(reconcileNote, []byte("reconcile note v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := defaultProfile("pi")
	p.PromptsDir = overlayDir
	p.NotesDir = notesDir
	p.Review = ReviewPanel{
		Reviewers: []Reviewer{
			{Name: "r-corr", Model: piDecisionModel, Lens: "correctness"},
			{Name: "r-sec", Lens: "security"},
		},
		ReconcileModel: piWorkModel,
	}

	scratch := t.TempDir()
	r := testRun(t, p, &Ctx{Repo: t.TempDir(), Scratch: scratch, Issue: 10}, "")
	m, err := ensurePromptManifest(r)
	if err != nil {
		t.Fatalf("ensurePromptManifest: %v", err)
	}
	if m.PromptTree["review/lens:correctness"] == "" || m.PromptTree["review/lens:security"] == "" {
		t.Fatalf("manifest missing review lens entries: %+v", m.PromptTree)
	}
	if m.Models["review/reviewer:r-corr"] != piDecisionModel || m.Models["review/reviewer:r-sec"] != stepModel(p, steps[Review]) {
		t.Fatalf("manifest reviewer models mismatch: %+v", m.Models)
	}
	if m.PromptTree["reviewer-reconcile"] == "" || m.Models["reviewer-reconcile"] != piWorkModel || m.Schemas["reviewer-reconcile"] != reconcileSchema {
		t.Fatalf("manifest missing reviewer-reconcile entry: tree=%q model=%q schema=%q",
			m.PromptTree["reviewer-reconcile"], m.Models["reviewer-reconcile"], m.Schemas["reviewer-reconcile"])
	}

	// Drift in a review lens overlay fails resume verification.
	if err := os.WriteFile(lensFile, []byte("security lens v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	rLens := testRun(t, p, &Ctx{Repo: r.Ctx.Repo, Scratch: scratch, Issue: 10}, "")
	if _, err := ensurePromptManifest(rLens); err == nil {
		t.Fatal("expected manifest mismatch after lens overlay drift")
	}
	if err := os.WriteFile(lensFile, []byte("security lens v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Drift in reviewer-reconcile overlay fails resume verification.
	if err := os.WriteFile(reconcileFile, []byte("reconcile v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	rRec := testRun(t, p, &Ctx{Repo: r.Ctx.Repo, Scratch: scratch, Issue: 10}, "")
	if _, err := ensurePromptManifest(rRec); err == nil {
		t.Fatal("expected manifest mismatch after reviewer-reconcile overlay drift")
	}
	if err := os.WriteFile(reconcileFile, []byte("reconcile v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Drift in reviewer-reconcile.md notes fails resume verification.
	if err := os.WriteFile(reconcileNote, []byte("reconcile note v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	rNote := testRun(t, p, &Ctx{Repo: r.Ctx.Repo, Scratch: scratch, Issue: 10}, "")
	if _, err := ensurePromptManifest(rNote); err == nil {
		t.Fatal("expected manifest mismatch after reviewer-reconcile note drift")
	}
	if err := os.WriteFile(reconcileNote, []byte("reconcile note v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Drift in reviewer model or reconcile_model fails resume verification.
	pModel := p
	pModel.Review.Reviewers = []Reviewer{
		{Name: "r-corr", Model: piWorkModel, Lens: "correctness"},
		{Name: "r-sec", Lens: "security"},
	}
	rModel := testRun(t, pModel, &Ctx{Repo: r.Ctx.Repo, Scratch: scratch, Issue: 10}, "")
	if _, err := ensurePromptManifest(rModel); err == nil {
		t.Fatal("expected manifest mismatch after reviewer model drift")
	}
}
