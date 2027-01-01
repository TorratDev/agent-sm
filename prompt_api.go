package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var auditLogMu sync.Mutex

func appendAuditEvent(root string, ev map[string]any) {
	if strings.TrimSpace(root) == "" || ev == nil {
		return
	}
	cp := make(map[string]any, len(ev)+1)
	for k, v := range ev {
		cp[k] = v
	}
	if _, ok := cp["ts"]; !ok {
		cp["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return
	}
	b = append(b, '\n')

	auditLogMu.Lock()
	defer auditLogMu.Unlock()
	if err := os.MkdirAll(root, privateDirMode); err != nil {
		return
	}
	p := filepath.Join(root, "audit.jsonl")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, privateFileMode)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}

type promptTarget struct {
	ID       string
	RelPath  string
	HasState bool
	State    State
	Step     Step
	Lens     string
}

func resolvePromptTarget(rawID string, profile Profile) (promptTarget, bool) {
	id := strings.TrimSpace(rawID)
	if id == "" || strings.Contains(id, "..") || strings.Contains(id, "\\") {
		return promptTarget{}, false
	}
	roleDir := "generic/"
	if profile.Legacy {
		roleDir = ""
	}
	// Match by state name (e.g. "plan", "execute", "review").
	if s, ok := parseStateName(id); ok && steps[s].Role != "" {
		st := steps[s]
		return promptTarget{
			ID:       st.Name,
			RelPath:  roleDir + st.Role + ".md",
			HasState: true,
			State:    s,
			Step:     st,
		}, true
	}
	// Match off-graph states (summarize, diagnose, resolve, distill) or role names.
	for s := State(0); s < numSteps; s++ {
		st := steps[s]
		if st.Role == "" {
			continue
		}
		if id == st.Name || id == st.Role || id == roleDir+st.Role+".md" {
			return promptTarget{
				ID:       st.Name,
				RelPath:  roleDir + st.Role + ".md",
				HasState: true,
				State:    s,
				Step:     st,
			}, true
		}
	}
	// Shared fragments: rtk, reviewer-reconcile, review lenses.
	switch id {
	case "rtk", "rtk.md":
		return promptTarget{ID: "rtk", RelPath: "rtk.md"}, true
	case "reviewer-reconcile", roleDir + "reviewer-reconcile.md":
		return promptTarget{
			ID:       "reviewer-reconcile",
			RelPath:  roleDir + "reviewer-reconcile.md",
			HasState: true,
			State:    Review,
			Step:     steps[Review],
		}, true
	}
	for _, lens := range []string{"correctness", "contracts", "simplicity", "security"} {
		lensID := "review-lens-" + lens
		if id == lensID || id == roleDir+lensID+".md" {
			return promptTarget{
				ID:       lensID,
				RelPath:  roleDir + lensID + ".md",
				HasState: true,
				State:    Review,
				Step:     steps[Review],
				Lens:     lens,
			}, true
		}
	}
	return promptTarget{}, false
}

func allPromptTargets(profile Profile) []promptTarget {
	var out []promptTarget
	roleDir := "generic/"
	if profile.Legacy {
		roleDir = ""
	}
	for s := State(0); s < numSteps; s++ {
		st := steps[s]
		if st.Role == "" {
			continue
		}
		out = append(out, promptTarget{
			ID:       st.Name,
			RelPath:  roleDir + st.Role + ".md",
			HasState: true,
			State:    s,
			Step:     st,
		})
	}
	out = append(out,
		promptTarget{ID: "rtk", RelPath: "rtk.md"},
		promptTarget{ID: "reviewer-reconcile", RelPath: roleDir + "reviewer-reconcile.md", HasState: true, State: Review, Step: steps[Review]},
	)
	for _, lens := range []string{"correctness", "contracts", "simplicity", "security"} {
		out = append(out, promptTarget{
			ID:       "review-lens-" + lens,
			RelPath:  roleDir + "review-lens-" + lens + ".md",
			HasState: true,
			State:    Review,
			Step:     steps[Review],
			Lens:     lens,
		})
	}
	return out
}

func isPromptOverlaid(promptsDir, rel string) bool {
	if promptsDir == "" {
		return false
	}
	cleanLocal := filepath.Clean(filepath.FromSlash(rel))
	if cleanLocal == "." || !filepath.IsLocal(cleanLocal) {
		return false
	}
	_, err := os.Stat(filepath.Join(promptsDir, cleanLocal))
	return err == nil
}

func promptRequiredSlots(t promptTarget) map[string]string {
	slots := map[string]string{
		"issue": "preview issue body",
	}
	switch t.State {
	case Investigate:
		slots["handoff"] = "preview handoff"
	case Execute, Resolve:
		slots["evidence"] = "preview evidence"
		slots["feedback"] = "preview feedback"
	case Review:
		slots["diff"] = "preview diff"
		slots["check"] = "preview check output"
		slots["summary"] = "preview summary"
	}
	return slots
}

func compilePromptPreview(t promptTarget, profile Profile, overrideContent *string) (PromptTree, error) {
	st := t.Step
	state := t.State
	if !t.HasState {
		// Shared fragment (e.g. rtk.md): compile against Plan to verify full PromptTree composition.
		state = Plan
		st = steps[Plan]
	}
	var fsys fs.FS = promptFS
	promptsDir := profile.PromptsDir
	if overrideContent != nil {
		// Build an in-memory overlay FS for validation without mutating disk or global steps.
		mem := map[string][]byte{}
		_ = fs.WalkDir(promptFS, "prompts", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if b, rerr := fs.ReadFile(promptFS, p); rerr == nil {
				mem[p] = b
			}
			return nil
		})
		if promptsDir != "" {
			for _, other := range allPromptTargets(profile) {
				if content, rerr := readPromptFragment(promptFS, promptsDir, other.RelPath); rerr == nil {
					mem[path.Join("prompts", filepath.ToSlash(other.RelPath))] = []byte(content)
				}
			}
		}
		mem[path.Join("prompts", filepath.ToSlash(t.RelPath))] = []byte(*overrideContent)
		mapFS := make(memPromptFS, len(mem))
		for k, v := range mem {
			mapFS[k] = v
		}
		fsys = mapFS
		promptsDir = ""
	}
	profCopy := profile
	profCopy.PromptsDir = promptsDir
	role := ""
	if t.ID == "reviewer-reconcile" {
		role = "reviewer-reconcile"
	}
	return compilePrompt(PromptInput{
		State:     state,
		Step:      st,
		Profile:   profCopy,
		PromptFS:  fsys,
		Role:      role,
		Lens:      t.Lens,
		Preamble:  "Preview dispatch for " + t.ID,
		Untrusted: promptRequiredSlots(t),
	})
}

type memPromptFS map[string][]byte

func (m memPromptFS) Open(name string) (fs.File, error) {
	b, ok := m[path.Clean(name)]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return &memPromptFile{data: b}, nil
}

type memPromptFile struct {
	data []byte
	off  int
}

func (f *memPromptFile) Stat() (fs.FileInfo, error) { return nil, fs.ErrInvalid }
func (f *memPromptFile) Read(p []byte) (int, error) {
	if f.off >= len(f.data) {
		return 0, io.EOF
	}
	n := copy(p, f.data[f.off:])
	f.off += n
	return n, nil
}
func (f *memPromptFile) Close() error { return nil }

func normalizeETag(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "W/")
	v = strings.Trim(v, `"`)
	return v
}

func validatePromptEditContent(t promptTarget, profile Profile, content string, requiredSlots []string) (PromptTree, error) {
	if strings.TrimSpace(content) == "" {
		return PromptTree{}, fmt.Errorf("prompt content must not be empty")
	}
	if len(content) > maxAPIArtifactBytes {
		return PromptTree{}, fmt.Errorf("prompt content exceeds %d bytes", maxAPIArtifactBytes)
	}
	if strings.Contains(content, "--- untrusted slot:") || strings.Contains(content, "--- end untrusted slot:") {
		return PromptTree{}, fmt.Errorf("prompt content must not contain untrusted slot delimiters")
	}
	for _, slot := range requiredSlots {
		if _, ok := promptSlots[slot]; !ok {
			return PromptTree{}, fmt.Errorf("unknown required slot %q", slot)
		}
	}
	tree, err := compilePromptPreview(t, profile, &content)
	if err != nil {
		return PromptTree{}, err
	}
	if strings.TrimSpace(tree.System) == "" || strings.TrimSpace(tree.Schema) == "" {
		return PromptTree{}, fmt.Errorf("compiled prompt missing system or schema")
	}
	for _, slot := range requiredSlots {
		marker := "--- untrusted slot: " + slot + " "
		if !strings.Contains(tree.User, marker) {
			return PromptTree{}, fmt.Errorf("required slot %q missing from compiled prompt", slot)
		}
	}
	return tree, nil
}

func writePromptOverlayAtomic(promptsDir, rel, content string) error {
	cleanLocal := filepath.Clean(filepath.FromSlash(rel))
	if cleanLocal == "." || !filepath.IsLocal(cleanLocal) {
		return fmt.Errorf("prompt path %q escapes prompts_dir", rel)
	}
	dst := filepath.Join(promptsDir, cleanLocal)
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "prompt-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(privateFileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// registerPromptAPI registers authenticated, audited Prompt Tree inspection and editing endpoints.
func registerPromptAPI(mux *http.ServeMux, root string, profile Profile, authValid func(*http.Request) bool) {
	handleList := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if authValid == nil || !authValid(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		targets := allPromptTargets(profile)
		items := make([]map[string]any, 0, len(targets))
		for _, t := range targets {
			content, err := readPromptFragment(promptFS, profile.PromptsDir, t.RelPath)
			if err != nil && profile.Legacy && strings.HasPrefix(t.RelPath, "generic/") == false {
				content, err = readPromptFragment(promptFS, profile.PromptsDir, "generic/"+t.RelPath)
			}
			if err != nil {
				continue
			}
			hash := sha256Hex([]byte(content))
			entry := map[string]any{
				"id":            t.ID,
				"fragment_path": t.RelPath,
				"overlaid":      isPromptOverlaid(profile.PromptsDir, t.RelPath),
				"hash":          hash,
			}
			if t.HasState {
				entry["state"] = t.Step.Name
				entry["role"] = t.Step.Role
				entry["effects"] = t.Step.Effects.String()
				if tree, cerr := compilePromptPreview(t, profile, nil); cerr == nil {
					entry["tree_hash"] = sha256Hex([]byte(tree.System + "\x00" + tree.User))
				}
			}
			items = append(items, entry)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"api":         apiVersion,
			"prompts_dir": profile.PromptsDir != "",
			"prompts":     items,
		})
	}
	mux.HandleFunc("/api/prompts", handleList)
	mux.HandleFunc("/api/v1/prompts", handleList)

	handleItem := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if authValid == nil || !authValid(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			rawID := strings.Trim(strings.TrimPrefix(r.URL.Path, prefix), "/")
			if rawID == "" {
				handleList(w, r)
				return
			}
			t, ok := resolvePromptTarget(rawID, profile)
			if !ok {
				http.Error(w, "unknown prompt id", http.StatusNotFound)
				return
			}
			content, err := readPromptFragment(promptFS, profile.PromptsDir, t.RelPath)
			if err != nil && profile.Legacy {
				content, err = readPromptFragment(promptFS, profile.PromptsDir, "generic/"+t.RelPath)
			}
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					http.Error(w, "prompt not found", http.StatusNotFound)
				} else {
					http.Error(w, err.Error(), http.StatusBadRequest)
				}
				return
			}
			currentHash := sha256Hex([]byte(content))

			switch r.Method {
			case http.MethodGet:
				w.Header().Set("ETag", `"`+currentHash+`"`)
				resp := map[string]any{
					"api":           apiVersion,
					"id":            t.ID,
					"fragment_path": t.RelPath,
					"overlaid":      isPromptOverlaid(profile.PromptsDir, t.RelPath),
					"hash":          currentHash,
					"content":       content,
				}
				if tree, cerr := compilePromptPreview(t, profile, nil); cerr == nil {
					resp["resolved"] = map[string]any{
						"state":     tree.State.String(),
						"system":    tree.System,
						"user":      tree.User,
						"schema":    tree.Schema,
						"tree_hash": sha256Hex([]byte(tree.System + "\x00" + tree.User)),
					}
				}
				writeJSON(w, http.StatusOK, resp)

			case http.MethodPut:
				ifMatch := normalizeETag(r.Header.Get("If-Match"))
				if ifMatch == "" {
					http.Error(w, "If-Match header is required", http.StatusPreconditionRequired)
					return
				}
				if !tokenEqual(currentHash, ifMatch) {
					http.Error(w, fmt.Sprintf("If-Match hash mismatch: current=%s", currentHash), http.StatusPreconditionFailed)
					return
				}
				if strings.TrimSpace(profile.PromptsDir) == "" {
					http.Error(w, "prompts_dir is not configured on profile", http.StatusBadRequest)
					return
				}
				var body struct {
					Content       string   `json:"content"`
					RequiredSlots []string `json:"required_slots,omitempty"`
				}
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPIArtifactBytes+4096))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&body); err != nil {
					http.Error(w, "invalid prompt body: "+err.Error(), http.StatusBadRequest)
					return
				}
				if dec.Decode(new(any)) != io.EOF {
					http.Error(w, "invalid prompt body: trailing data", http.StatusBadRequest)
					return
				}
				tree, err := validatePromptEditContent(t, profile, body.Content, body.RequiredSlots)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if err := writePromptOverlayAtomic(profile.PromptsDir, t.RelPath, body.Content); err != nil {
					http.Error(w, "write prompt overlay: "+err.Error(), http.StatusInternalServerError)
					return
				}
				newHash := sha256Hex([]byte(body.Content))
				appendAuditEvent(root, map[string]any{
					"event":         "prompt-updated",
					"id":            t.ID,
					"fragment_path": t.RelPath,
					"old_hash":      currentHash,
					"new_hash":      newHash,
					"remote_addr":   r.RemoteAddr,
				})
				w.Header().Set("ETag", `"`+newHash+`"`)
				writeJSON(w, http.StatusOK, map[string]any{
					"api":           apiVersion,
					"id":            t.ID,
					"fragment_path": t.RelPath,
					"overlaid":      true,
					"hash":          newHash,
					"tree_hash":     sha256Hex([]byte(tree.System + "\x00" + tree.User)),
				})

			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
		}
	}
	mux.HandleFunc("/api/prompts/", handleItem("/api/prompts/"))
	mux.HandleFunc("/api/v1/prompts/", handleItem("/api/v1/prompts/"))
}
