package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Run artifacts can contain source code, prompts, logs and credentials-adjacent tool output.
// Keep their directories private and their files owner-only.
const (
	privateDirMode  os.FileMode = 0o700
	privateFileMode os.FileMode = 0o600
)

// writeFileAtomic writes data to a temporary file in the same directory, syncs it and renames it
// over path. A crash therefore leaves either the old complete file or the new complete file, never
// a truncated one. Parent directories are created private.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomicMode(path, data, perm, true)
}

// writeFileAtomicNoSync writes data atomically via temp file, chmod, close, and rename without
// fsyncing the file or directory, suitable for high-frequency ephemeral status snapshots.
func writeFileAtomicNoSync(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomicMode(path, data, perm, false)
}

func writeFileAtomicMode(path string, data []byte, perm os.FileMode, syncDisk bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		f.Close()
		os.Remove(tmp)
	}
	if err := f.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if syncDisk {
		if err := f.Sync(); err != nil {
			cleanup()
			return err
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	if syncDisk {
		return fsyncDir(dir)
	}
	return nil
}

func writeJSONAtomic(path string, value any, indent bool) error {
	return writeJSONAtomicMode(path, value, indent, true)
}

func writeJSONAtomicNoSync(path string, value any, indent bool) error {
	return writeJSONAtomicMode(path, value, indent, false)
}

func writeJSONAtomicMode(path string, value any, indent, syncDisk bool) error {
	var b []byte
	var err error
	if indent {
		b, err = json.MarshalIndent(value, "", "  ")
	} else {
		b, err = json.Marshal(value)
	}
	if err != nil {
		return err
	}
	return writeFileAtomicMode(path, append(b, '\n'), privateFileMode, syncDisk)
}

// appendPrivateLine appends one line to a private log file, creating its directory private.
func appendPrivateLine(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), privateDirMode); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, privateFileMode)
	if err != nil {
		return err
	}
	if err := f.Chmod(privateFileMode); err != nil {
		f.Close()
		return err
	}
	_, werr := f.Write(line)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// createPrivateLog creates or truncates a private log file.
func createPrivateLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), privateDirMode); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, privateFileMode)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(privateFileMode); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

const runProfileFile = "profile.json"

// saveRunProfile persists the exact effective profile (including the transcript choice) beside a
// run so a later audit inherits it instead of rebuilding one from server defaults.
func saveRunProfile(dir string, p Profile) error {
	return writeJSONAtomic(filepath.Join(dir, runProfileFile), p, true)
}

// loadRunProfile reads the profile saved with a run.
func loadRunProfile(dir string) (Profile, error) {
	b, err := os.ReadFile(filepath.Join(dir, runProfileFile))
	if err != nil {
		return Profile{}, err
	}
	p, err := decodeProfile(b, "")
	if err != nil {
		return Profile{}, err
	}
	if err := p.validate(); err != nil {
		return Profile{}, err
	}
	return p, nil
}

const readOnlyArtifactMode os.FileMode = 0o444

// ScratchMount describes a per-run or per-unit scratch directory mounted into a sandbox.
type ScratchMount struct {
	Host           string // absolute host path, created 0700
	Guest          string // sandbox-visible path
	ReadOnly       bool
	Unit           string // non-empty for per-unit investigate
	ArtifactsHost  string // optional <runDir>/artifacts host path
	ArtifactsGuest string // sandbox-visible artifacts path
}

// sha256Hex returns the lowercase hex SHA-256 digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sanitizeUnitID converts an arbitrary unit identifier into a safe single path component
// without traversal sequences.
func sanitizeUnitID(unitID string) string {
	var b strings.Builder
	changed := false
	for _, r := range unitID {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
			changed = true
		}
	}
	s := b.String()
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || strings.HasPrefix(s, ".") {
		changed = true
		s = strings.ReplaceAll(s, ".", "_")
		if s == "" {
			s = "unit"
		}
	}
	if changed {
		s += "-" + sha256Hex([]byte(unitID))[:8]
	}
	return s
}

// writeDiffArtifact writes diff to <runDir>/artifacts/diff-<short>.patch with read-only mode
// and returns the run-dir-relative path and SHA-256 hex digest.
func writeDiffArtifact(runDir, candidateTree, diff string) (relPath, hash string, err error) {
	if runDir == "" {
		return "", "", fmt.Errorf("run directory is required for diff artifact")
	}
	hash = sha256Hex([]byte(diff))
	short := candidateTree
	if len(short) > 12 {
		short = short[:12]
	}
	if short == "" {
		short = hash[:12]
	}
	relPath = "artifacts/diff-" + short + ".patch"
	absPath := filepath.Join(runDir, filepath.FromSlash(relPath))
	_ = os.Chmod(absPath, privateFileMode) // allow replacing an existing 0444 artifact on Windows
	if err := writeFileAtomic(absPath, []byte(diff), readOnlyArtifactMode); err != nil {
		return "", "", err
	}
	return relPath, hash, nil
}

// verifyDiffArtifact reads the diff artifact under runDir and checks its SHA-256 against expectedHash.
func verifyDiffArtifact(runDir, relPath, expectedHash string) error {
	if relPath == "" || expectedHash == "" {
		return fmt.Errorf("missing diff artifact path or hash")
	}
	local := filepath.FromSlash(relPath)
	if !filepath.IsLocal(local) {
		return fmt.Errorf("diff artifact path %q escapes run directory", relPath)
	}
	b, err := os.ReadFile(filepath.Join(runDir, local))
	if err != nil {
		return fmt.Errorf("read diff artifact %q: %w", relPath, err)
	}
	if got := sha256Hex(b); got != expectedHash {
		return fmt.Errorf("diff artifact %q hash mismatch: got %s want %s", relPath, got, expectedHash)
	}
	return nil
}
