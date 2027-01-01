package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return fsyncDir(dir)
}

func writeJSONAtomic(path string, value any, indent bool) error {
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
	return writeFileAtomic(path, append(b, '\n'), privateFileMode)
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
