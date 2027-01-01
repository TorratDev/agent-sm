package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

var runNotesMu sync.Mutex

// PromptTree is the compiled prompt for one agent step.
type PromptTree struct {
	State        State
	System       string // trusted system prompt; prefix-static within a run
	User         string // trusted dispatch/preamble text plus delimited untrusted slot blocks
	Schema       string // the step's result JSON schema
	ManifestHash string
}

// PromptInput is what a step hands to the pure prompt compiler.
type PromptInput struct {
	State        State
	Step         Step
	Profile      Profile
	PromptFS     fs.FS             // defaults to promptFS when nil
	Role         string            // optional override for Step.Role (e.g. "reviewer-reconcile")
	Lens         string            // optional review lens ("correctness", "contracts", "simplicity", "security")
	Preamble     string            // trusted dispatch/preamble text
	Notes        string            // frozen operator notes (trusted)
	Untrusted    map[string]string // slot name -> data; absent/empty means the slot is not rendered
	ManifestHash string
}

type promptSlot struct {
	name string
	cap  int
}

// slotOrder defines the known untrusted data slots and their deterministic render order.
var slotOrder = []promptSlot{
	{name: "issue", cap: 20000},
	{name: "comments", cap: 20000},
	{name: "agents", cap: 8000},
	{name: "evidence", cap: 20000},
	{name: "handoff", cap: 20000},
	{name: "feedback", cap: 20000},
	{name: "human_notes", cap: 20000},
	{name: "check", cap: 8000},
	{name: "diff", cap: maxDiff},
	{name: "summary", cap: 20000},
	{name: "verdict", cap: 8000},
	{name: "findings", cap: 20000},
	{name: "logs", cap: 20000},
}

var promptSlots = func() map[string]promptSlot {
	m := make(map[string]promptSlot, len(slotOrder))
	for _, s := range slotOrder {
		m[s.name] = s
	}
	return m
}()

const servicePolicyNote = "\n\nThe service supplies tracker context and owns all GitHub/Jira operations. Do not run tracker commands or skills. Only when decomposition is needed, you may include an issue_plan matching the supplied result schema (its items must have 1 to 100 entries; omit issue_plan rather than sending an empty list); it is an unapproved proposal, never an instruction to apply changes. In issue_plan, parent and depends_on are local item ids from the same plan, never issue numbers. To attach tasks to the dispatched issue, add a story item with its number set to that issue's number and make the tasks children of that story's local id."

// readPromptFragment resolves a relative prompt path (e.g. "rtk.md" or "generic/planner.md")
// from the operator overlay directory if present, falling back to the embedded prompt FS.
func readPromptFragment(fsys fs.FS, promptsDir, rel string) (string, error) {
	if fsys == nil {
		fsys = promptFS
	}
	cleanSlash := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
	cleanLocal := filepath.Clean(filepath.FromSlash(rel))
	if cleanLocal == "." || !filepath.IsLocal(cleanLocal) || strings.HasPrefix(cleanSlash, "..") || strings.HasPrefix(cleanSlash, "/") {
		return "", fmt.Errorf("prompt fragment path %q escapes prompts_dir", rel)
	}
	if promptsDir != "" {
		overlayPath := filepath.Join(promptsDir, cleanLocal)
		b, err := os.ReadFile(overlayPath)
		if err == nil {
			return string(b), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("read prompt overlay %q: %w", overlayPath, err)
		}
	}
	embedPath := path.Join("prompts", cleanSlash)
	b, err := fs.ReadFile(fsys, embedPath)
	if err != nil {
		return "", fmt.Errorf("missing required prompt fragment %q: %w", embedPath, err)
	}
	return string(b), nil
}

// capUntrusted truncates data to cap bytes and appends a marker when truncated.
func capUntrusted(data string, cap int) string {
	if cap <= 0 || len(data) <= cap {
		return data
	}
	omitted := len(data) - cap
	return fmt.Sprintf("%s\n...(truncated: %d bytes omitted)", data[:cap], omitted)
}

// untrustedBlock wraps untrusted slot content in explicit delimiters and enforces its size cap.
func untrustedBlock(name string, cap int, data string) string {
	return fmt.Sprintf("--- untrusted slot: %s (cap %d) ---\n%s\n--- end untrusted slot: %s ---",
		name, cap, capUntrusted(data, cap), name)
}

// compilePrompt purely compiles a PromptInput into a PromptTree, enforcing trust boundaries,
// required fragments, and untrusted slot validation/caps.
func compilePrompt(in PromptInput) (PromptTree, error) {
	roleName := in.Role
	if roleName == "" {
		roleName = in.Step.Role
	}
	if roleName == "" {
		return PromptTree{}, fmt.Errorf("step %s has no role", in.State)
	}
	if strings.TrimSpace(in.Step.Schema) == "" {
		return PromptTree{}, fmt.Errorf("step %s (%s) has no schema", in.State, roleName)
	}
	for name := range in.Untrusted {
		if _, ok := promptSlots[name]; !ok {
			return PromptTree{}, fmt.Errorf("unknown untrusted prompt slot %q", name)
		}
	}

	rtk, err := readPromptFragment(in.PromptFS, in.Profile.PromptsDir, "rtk.md")
	if err != nil {
		return PromptTree{}, err
	}
	roleDir := "generic/"
	if in.Profile.Legacy {
		roleDir = ""
	}
	role, err := readPromptFragment(in.PromptFS, in.Profile.PromptsDir, roleDir+roleName+".md")
	if err != nil && in.Profile.Legacy {
		// Fall back to generic/ for new roles like reviewer-reconcile on legacy profiles.
		if gRole, gErr := readPromptFragment(in.PromptFS, in.Profile.PromptsDir, "generic/"+roleName+".md"); gErr == nil {
			role, err = gRole, nil
		}
	}
	if err != nil {
		return PromptTree{}, err
	}
	system := rtk + "\n\n" + role
	if in.Lens != "" {
		lensRel := roleDir + "review-lens-" + in.Lens + ".md"
		lensFrag, lErr := readPromptFragment(in.PromptFS, in.Profile.PromptsDir, lensRel)
		if lErr != nil && in.Profile.Legacy {
			lensFrag, lErr = readPromptFragment(in.PromptFS, in.Profile.PromptsDir, "generic/review-lens-"+in.Lens+".md")
		}
		if lErr != nil {
			return PromptTree{}, lErr
		}
		system += "\n\n" + lensFrag
	}
	if in.Profile.Legacy { // SM_PROBE_PYTHON belongs to legacy profiles only
		system = strings.ReplaceAll(system, defaultProbePython, probePython(in.Profile))
	}
	if in.Profile.Management.Mode == "service" {
		system += servicePolicyNote
	}

	var parts []string
	if notes := strings.TrimLeft(in.Notes, "\r\n"); notes != "" {
		parts = append(parts, notes)
	}
	if in.Profile.FieldGuideDir != "" {
		if fg := strings.TrimLeft(fieldGuidePointerText(), "\r\n"); fg != "" {
			parts = append(parts, fg)
		}
	}
	if in.Preamble != "" {
		parts = append(parts, in.Preamble)
	}
	for _, slot := range slotOrder {
		val := in.Untrusted[slot.name]
		if val == "" {
			continue
		}
		parts = append(parts, untrustedBlock(slot.name, slot.cap, val))
	}
	user := strings.Join(parts, "\n\n")

	return PromptTree{
		State:        in.State,
		System:       system,
		User:         user,
		Schema:       in.Step.Schema,
		ManifestHash: in.ManifestHash,
	}, nil
}

// readNotesDir reads all operator note files (all.md and <role>.md) from dir once
// and returns the filename->content map and a deterministic sha256 hash.
func readNotesDir(dir string, st *StepTable) (map[string]string, string, error) {
	if dir == "" {
		return nil, "", nil
	}
	seen := map[string]bool{"all.md": true, "reviewer-reconcile.md": true}
	names := []string{"all.md", "reviewer-reconcile.md"}
	for s := State(0); s < numSteps; s++ {
		var role string
		if st != nil {
			role = st[s].Role
		} else {
			role = steps[s].Role
		}
		if role != "" {
			f := role + ".md"
			if !seen[f] {
				seen[f] = true
				names = append(names, f)
			}
		}
	}
	sort.Strings(names)

	notes := map[string]string{}
	for _, f := range names {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, "", fmt.Errorf("read notes %q: %w", filepath.Join(dir, f), err)
		}
		notes[f] = string(b)
	}
	if len(notes) == 0 {
		return notes, "", nil
	}
	b, err := json.Marshal(notes)
	if err != nil {
		return nil, "", err
	}
	return notes, sha256Hex(b), nil
}

// notesForRole formats frozen operator notes for role without touching the filesystem.
func notesForRole(notes map[string]string, role string) string {
	var out string
	for _, f := range []string{"all.md", role + ".md"} {
		if s := notes[f]; s != "" {
			out += "\n\nOperator notes:\n" + s
		}
	}
	return out
}

// readAgentsMD reads AGENTS.md from repo if present and readable; returns "" otherwise.
func readAgentsMD(repo string) string {
	if repo == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(repo, "AGENTS.md"))
	if err != nil {
		return ""
	}
	return string(b)
}

// compileRunPrompt compiles a PromptInput using the Run's frozen notes and manifest hash.
func compileRunPrompt(r *Run, in PromptInput) (PromptTree, error) {
	if r != nil {
		if in.Step.Name == "" && in.Step.Role == "" {
			in.Step = r.Step(in.State)
		}
		if in.Profile.Provider == "" {
			in.Profile = r.Profile
		}
		if in.Notes == "" && r.Profile.NotesDir != "" {
			roleName := in.Role
			if roleName == "" {
				roleName = in.Step.Role
			}
			runNotesMu.Lock()
			notes := r.Notes
			if notes == nil {
				loaded, _, err := readNotesDir(r.Profile.NotesDir, r.Steps)
				if err != nil {
					runNotesMu.Unlock()
					return PromptTree{}, err
				}
				r.Notes = loaded
				notes = loaded
			}
			runNotesMu.Unlock()
			in.Notes = notesForRole(notes, roleName)
		}
		if in.ManifestHash == "" {
			in.ManifestHash = r.manifestHash()
		}
	}
	return compilePrompt(in)
}
