package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
)

const PromptManifestVersion = 1

// PromptManifest is the frozen per-run prompt manifest written to <scratch>/manifest.json.
type PromptManifest struct {
	Version      int               `json:"version"`
	PromptTree   map[string]string `json:"prompt_tree"` // state name -> sha256 of compiled static prompt tree
	Profile      string            `json:"profile"`     // sha256 of canonical profile JSON
	Models       map[string]string `json:"models"`      // state name -> resolved model
	Schemas      map[string]string `json:"schemas"`     // state name -> result JSON schema
	Notes             string            `json:"notes"`                         // sha256 of frozen notes dir content; "" when none
	FieldGuideDigest  string            `json:"field_guide_digest,omitempty"`  // sha256:<hex> of host init.md bytes; "" when unconfigured
	FieldGuideMount   string            `json:"field_guide_mount,omitempty"`   // "/field-guide/init.md" when configured
	FieldGuidePointer string            `json:"field_guide_pointer,omitempty"` // exact short pointer string passed to Prompt Compiler
	ManifestHash      string            `json:"manifest_hash"`
}

// manifestHash computes the deterministic SHA-256 hex digest of m excluding ManifestHash.
func manifestHash(m *PromptManifest) (string, error) {
	if m == nil {
		return "", fmt.Errorf("manifest is nil")
	}
	cp := *m
	cp.ManifestHash = ""
	b, err := json.Marshal(cp)
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

// freeze computes and sets m.ManifestHash.
func (m *PromptManifest) freeze() error {
	h, err := manifestHash(m)
	if err != nil {
		return err
	}
	m.ManifestHash = h
	return nil
}

// writePromptManifest atomically writes m to <dir>/manifest.json via a temp file and rename.
func writePromptManifest(dir string, m *PromptManifest) error {
	if dir == "" {
		return fmt.Errorf("manifest directory is empty")
	}
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(dir, "manifest-*.tmp")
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
	if _, err := tmp.Write(b); err != nil {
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
	if err := os.Rename(tmpPath, filepath.Join(dir, "manifest.json")); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// loadPromptManifest reads and verifies <dir>/manifest.json.
func loadPromptManifest(dir string) (*PromptManifest, error) {
	path := filepath.Join(dir, "manifest.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m PromptManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m.Version != PromptManifestVersion {
		return nil, fmt.Errorf("unsupported manifest version %d", m.Version)
	}
	if m.ManifestHash == "" {
		return nil, fmt.Errorf("manifest %s missing manifest_hash", path)
	}
	want, err := manifestHash(&m)
	if err != nil {
		return nil, err
	}
	if m.ManifestHash != want {
		return nil, fmt.Errorf("manifest hash mismatch: got %s, want %s", m.ManifestHash, want)
	}
	return &m, nil
}

func buildPromptManifest(p Profile, st *StepTable, notes map[string]string, notesHash string) (*PromptManifest, error) {
	profBytes, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	var fgDigest, fgMount, fgPointer string
	if p.FieldGuideDir != "" {
		var derr error
		fgDigest, derr = fieldGuideInitDigest(p.FieldGuideDir)
		if derr != nil {
			return nil, derr
		}
		fgMount = fieldGuideIndexMount
		fgPointer = fieldGuidePointerText()
	}
	m := &PromptManifest{
		Version:           PromptManifestVersion,
		PromptTree:        map[string]string{},
		Profile:           sha256Hex(profBytes),
		Models:            map[string]string{},
		Schemas:           map[string]string{},
		Notes:             notesHash,
		FieldGuideDigest:  fgDigest,
		FieldGuideMount:   fgMount,
		FieldGuidePointer: fgPointer,
	}
	for s := State(0); s < numSteps; s++ {
		var step Step
		if st != nil {
			step = st[s]
		} else {
			step = steps[s]
		}
		if step.Role == "" {
			continue
		}
		tree, err := compilePrompt(PromptInput{
			State:   s,
			Step:    step,
			Profile: p,
			Notes:   notesForRole(notes, step.Role),
		})
		if err != nil {
			return nil, fmt.Errorf("compile manifest for %s: %w", step.Name, err)
		}
		m.PromptTree[step.Name] = sha256Hex([]byte(tree.System + "\x00" + tree.User))
		m.Models[step.Name] = stepModel(p, step)
		m.Schemas[step.Name] = step.Schema
	}
	if err := m.freeze(); err != nil {
		return nil, err
	}
	return m, nil
}

func verifyManifestMatch(loaded, expected *PromptManifest) error {
	if loaded.Profile != expected.Profile {
		return fmt.Errorf("manifest profile mismatch: frozen %s, current %s", loaded.Profile, expected.Profile)
	}
	if loaded.Notes != expected.Notes {
		return fmt.Errorf("manifest notes mismatch: frozen %s, current %s", loaded.Notes, expected.Notes)
	}
	if loaded.FieldGuideDigest != expected.FieldGuideDigest {
		return fmt.Errorf("manifest field_guide_digest mismatch: frozen %s, current %s", loaded.FieldGuideDigest, expected.FieldGuideDigest)
	}
	if loaded.FieldGuidePointer != expected.FieldGuidePointer {
		return fmt.Errorf("manifest field_guide_pointer mismatch")
	}
	if !maps.Equal(loaded.Models, expected.Models) {
		return fmt.Errorf("manifest models mismatch")
	}
	if !maps.Equal(loaded.Schemas, expected.Schemas) {
		return fmt.Errorf("manifest schemas mismatch")
	}
	if !maps.Equal(loaded.PromptTree, expected.PromptTree) {
		return fmt.Errorf("manifest prompt_tree mismatch")
	}
	return nil
}

// ensurePromptManifest freezes a new manifest at <scratch>/manifest.json or loads and verifies
// an existing one on retry/resume, attaching it and frozen notes to r.
func ensurePromptManifest(r *Run) (*PromptManifest, error) {
	if r == nil {
		return nil, fmt.Errorf("run is nil")
	}
	if r.scratchDir == "" {
		return nil, fmt.Errorf("run scratch directory is empty")
	}
	if r.Profile.FieldGuideDir != "" {
		repo := ""
		if r.Ctx != nil {
			repo = r.Ctx.Repo
		}
		if _, err := validateFieldGuideDirRuntime(r.Profile.FieldGuideDir, repo); err != nil {
			return nil, err
		}
	}
	notes, notesHash, err := readNotesDir(r.Profile.NotesDir, r.Steps)
	if err != nil {
		return nil, err
	}
	expected, err := buildPromptManifest(r.Profile, r.Steps, notes, notesHash)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(r.scratchDir, "manifest.json")
	if _, statErr := os.Stat(path); statErr == nil {
		loaded, err := loadPromptManifest(r.scratchDir)
		if err != nil {
			return nil, err
		}
		if err := verifyManifestMatch(loaded, expected); err != nil {
			return nil, err
		}
		r.Manifest = loaded
		r.Notes = notes
		if r.Events != nil {
			r.Events.SetManifestHash(loaded.ManifestHash)
		}
		return loaded, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	if err := writePromptManifest(r.scratchDir, expected); err != nil {
		return nil, err
	}
	r.Manifest = expected
	r.Notes = notes
	if r.Events != nil {
		r.Events.SetManifestHash(expected.ManifestHash)
	}
	return expected, nil
}
