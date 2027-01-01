package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const defaultSandboxImage = "agent-sm-pi"

// sandboxed returns the command that runs `pi args` for one step. repo is the worktree, writable
// only when the step edits; files is the directory holding the prompt files that args name.
func sandboxed(ctx context.Context, cfg SandboxConfig, p Profile, repo, files string, writable bool, scratch ScratchMount, args []string) (*exec.Cmd, error) {
	dir := repo
	if dir == "" {
		dir = files
	}
	if cfg.Off {
		cmd := process(ctx, dir, "pi", args...)
		cmd.Env = cleanAgentEnv(p)
		if !writable {
			cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
		}
		return cmd, nil
	}
	switch cfg.Mode {
	case "bwrap":
		// The agent's /tmp and home live on disk: on tmpfs a downloaded JDK or a venv used RAM until the host ran out.
		root := filepath.Join(scratchRoot(), "sandbox-tmp")
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, err
		}
		tmp, err := os.MkdirTemp(root, "")
		if err != nil {
			return nil, err
		}
		lockF, err := os.OpenFile(filepath.Join(tmp, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return nil, err
		}
		if err := lockFile(lockF); err != nil {
			_ = lockF.Close()
			_ = os.RemoveAll(tmp)
			return nil, err
		}
		cleanup := func() {
			_ = unlockFile(lockF)
			_ = lockF.Close()
			_ = os.RemoveAll(tmp)
		}
		b, err := bwrapArgs(p, repo, files, tmp, writable, scratch)
		if err != nil {
			cleanup()
			return nil, err
		}
		var once sync.Once
		context.AfterFunc(ctx, func() { once.Do(cleanup) }) // the caller cancels ctx once pi has exited
		cmd := process(ctx, dir, "bwrap", append(append(b, "--", "pi"), args...)...)
		cmd.Env = sandboxEnv(p)
		if !writable {
			cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
		}
		return cmd, nil
	case "podman":
		if err := sandboxPreflight(cfg); err != nil {
			return nil, err
		}
		image := cfg.imageName()
		name := "agent-sm-" + rand.Text()
		pArgs, err := podmanArgs(p, repo, files, writable, scratch, image, name, args)
		if err != nil {
			return nil, err
		}
		cmd := process(ctx, dir, "podman", pArgs...)
		cmd.Env = sandboxEnv(p)
		kill := cmd.Cancel
		// Killing the podman client leaves the container running; remove it as well.
		cmd.Cancel = func() error {
			exec.Command("podman", "rm", "-f", name).Run()
			return kill()
		}
		return cmd, nil
	}
	return nil, fmt.Errorf("SM_SANDBOX must be bwrap or podman, not %q", cfg.Mode)
}

// sandboxPreflight fails before any step runs when the podman sandbox cannot start: the podman
// machine is down, or the image is not built. Runs without podman pass.
func sandboxPreflight(cfg SandboxConfig) error {
	if cfg.Off || cfg.Mode != "podman" {
		return nil
	}
	image := cfg.imageName()
	// `podman image exists` exits 1 only when the image is absent; any other failure
	// (for example the podman machine is stopped) must not be reported as a missing image.
	if out, err := exec.Command("podman", "image", "exists", image).CombinedOutput(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return fmt.Errorf("podman image %s not found; build it with: podman build -t %s sandbox", image, image)
		}
		return fmt.Errorf("podman cannot check image %s (is the podman machine started?): %s", image, strings.TrimSpace(string(out)))
	}
	return nil
}

// bwrapOverlay reports whether the installed bwrap can mount overlays (0.11+)
// under the current unprivileged/userns policy.
var bwrapOverlay = sync.OnceValue(func() bool {
	out, err := exec.Command("bwrap", "--help").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--overlay-src") {
		return false
	}
	probeDir, err := os.MkdirTemp("", "agent-sm-overlay-probe-*")
	if err != nil {
		return false
	}
	defer os.RemoveAll(probeDir)
	lower := filepath.Join(probeDir, "lower")
	upper := filepath.Join(probeDir, "upper")
	work := filepath.Join(probeDir, "work")
	if err := errors.Join(os.MkdirAll(lower, 0o700), os.MkdirAll(upper, 0o700), os.MkdirAll(work, 0o700)); err != nil {
		return false
	}
	err = exec.Command("bwrap",
		"--unshare-all",
		"--ro-bind-try", "/usr", "/usr",
		"--ro-bind-try", "/bin", "/bin",
		"--ro-bind-try", "/lib", "/lib",
		"--ro-bind-try", "/lib64", "/lib64",
		"--overlay-src", lower,
		"--overlay", upper, work, lower,
		"--", "true",
	).Run()
	return err == nil
})

// sandboxEnvAllow is the complete set of host variables an agent session inherits.
// An allowlist is deliberate: provider keys (OPENCODE_API_KEY, ANTHROPIC_API_KEY,
// OPENAI_API_KEY, ...), cloud credentials and tracker tokens must never reach an agent,
// and new secret variables added to the host stay private without a code change.
var sandboxEnvAllow = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"TERM": true, "COLORTERM": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true,
	"NO_COLOR": true, "FORCE_COLOR": true, "CI": true,
	"TMPDIR": true, "TEMP": true, "TMP": true,
	// Windows process essentials for the podman client (no secrets).
	"SYSTEMROOT": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true, "OS": true,
	"USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true,
	"PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMDATA": true,
	"NUMBER_OF_PROCESSORS": true, "PROCESSOR_ARCHITECTURE": true,
}

// sandboxEnv is the agent environment: only harmless host variables, with no API keys,
// cloud credentials, GitHub tokens or SSH agent.
func sandboxEnv(p Profile) []string {
	var env []string
	for _, e := range cleanAgentEnv(p) {
		k, _, _ := strings.Cut(e, "=")
		if sandboxEnvAllow[k] {
			env = append(env, e)
		}
	}
	return env
}

// sandboxCacheDir returns this job's private cache tree. Each job gets its own overlay upper/work
// directories so concurrent sessions never share a writable overlayfs layer.
func sandboxCacheDir(repo string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(repo)))
	return filepath.Join(scratchRoot(), "sandbox-cache", "jobs", hex.EncodeToString(sum[:8]))
}

const sandboxCacheMaxAge = 7 * 24 * time.Hour

func isDirLocked(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return isLockHeld(err)
	}
	_ = unlockFile(f)
	return false
}

// sweepSandboxTmp removes unlocked session directories left behind by crashed runs,
// skipping any directory held by an active concurrent process, and prunes stale sandbox caches.
func sweepSandboxTmp() {
	root := filepath.Join(scratchRoot(), "sandbox-tmp")
	if entries, err := os.ReadDir(root); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			dir := filepath.Join(root, entry.Name())
			if isDirLocked(dir) {
				continue
			}
			_ = os.RemoveAll(dir)
		}
	}
	sweepSandboxCache()
}

// sweepSandboxCache removes unlocked sandbox-cache/jobs/<hash> directories whose recorded
// repo.path no longer exists or that are older than 7 days.
func sweepSandboxCache() {
	jobsRoot := filepath.Join(scratchRoot(), "sandbox-cache", "jobs")
	entries, err := os.ReadDir(jobsRoot)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-sandboxCacheMaxAge)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(jobsRoot, entry.Name())
		if isDirLocked(dir) {
			continue
		}
		remove := false
		repoPathFile := filepath.Join(dir, "repo.path")
		if b, err := os.ReadFile(repoPathFile); err == nil {
			target := strings.TrimSpace(string(b))
			if target != "" {
				if _, statErr := os.Stat(target); errors.Is(statErr, os.ErrNotExist) {
					remove = true
				}
			}
		}
		if !remove {
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				remove = true
			}
			if st, err := os.Stat(repoPathFile); err == nil && st.ModTime().After(cutoff) {
				remove = false
			}
		}
		if remove {
			_ = os.RemoveAll(dir)
		}
	}
}

// bwrapArgs mounts an explicit read-only set of system directories (never the host root or
// home wholesale), an empty home and /tmp (directories under tmp, on disk) and an empty /run,
// then brings back read-only only what an agent needs: the PATH directories and toolchains under
// home, pi's code and login, add_dirs and the prompt files. The worktree is the only host
// directory it can write. Files written anywhere else vanish with the sandbox.
//
// Credential isolation note: pi's auth.json is currently mounted read-only with open network,
// so a compromised agent can read (but not rotate) the host's model credential. Planned
// hardening is a per-job credential broker or short-lived scoped token instead of mounting the
// host's auth.json directly; see README "Sandbox credentials".
type cachedGoEnv struct {
	goroot     string
	gomodcache string
	gocache    string
}

var (
	goEnvCache  sync.Map
	gitDirCache sync.Map
)

func lookupGoEnv() cachedGoEnv {
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s",
		os.Getenv("HOME"), os.Getenv("GOPATH"), os.Getenv("GOMODCACHE"),
		os.Getenv("GOCACHE"), os.Getenv("XDG_CACHE_HOME"))
	if cached, ok := goEnvCache.Load(key); ok {
		return cached.(cachedGoEnv)
	}
	if out, err := exec.Command("go", "env", "GOROOT", "GOMODCACHE", "GOCACHE").Output(); err == nil {
		if v := strings.Split(strings.TrimSpace(string(out)), "\n"); len(v) == 3 {
			res := cachedGoEnv{goroot: v[0], gomodcache: v[1], gocache: v[2]}
			goEnvCache.Store(key, res)
			return res
		}
	}
	return cachedGoEnv{}
}

func bwrapArgs(profile Profile, repo, files, tmp string, writable bool, scratch ScratchMount) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	tmpDir, homeDir := filepath.Join(tmp, "tmp"), filepath.Join(tmp, "home")
	if err := errors.Join(os.MkdirAll(tmpDir, 0o700), os.MkdirAll(homeDir, 0o700)); err != nil {
		return nil, err
	}
	args := []string{"--die-with-parent", "--new-session", "--unshare-all", "--share-net"}
	// Explicit read-only system mounts instead of `--ro-bind / /`: the agent never sees host
	// /home, /root, /tmp, /var or arbitrary top-level directories.
	for _, sys := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/etc", "/opt"} {
		args = append(args, "--ro-bind-try", sys, sys)
	}
	args = append(args, "--dev", "/dev", "--proc", "/proc", "--bind", tmpDir, "/tmp", "--tmpfs", "/run",
		// systemd hosts point /etc/resolv.conf here; without it there is no DNS.
		"--ro-bind-try", "/run/systemd/resolve", "/run/systemd/resolve",
		"--bind", homeDir, home)
	ro := func(p string) { args = append(args, "--ro-bind-try", p, p) }
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" && within(home, dir) {
			ro(dir)
		}
	}
	if repo != "" {
		ge := lookupGoEnv()
		if ge.goroot != "" && within(home, ge.goroot) {
			ro(ge.goroot)
		}
		// Toolchain installs without credentials in them.
		ro(filepath.Join(home, ".rustup"))
		ro(filepath.Join(home, ".dotnet"))
		// Module, build and crate caches: the agent writes only agent-sm's own cache, never the host's,
		// so it cannot poison what the host's checks build with, and its downloads persist between
		// steps. With bwrap 0.11+ the host's cache is the read-only layer underneath, so what the host
		// already downloaded is not fetched again.
		cache := sandboxCacheDir(repo)
		if err := os.MkdirAll(cache, 0o700); err == nil {
			_ = os.WriteFile(filepath.Join(cache, "repo.path"), []byte(filepath.Clean(repo)), 0o600)
		}
		for _, c := range []struct{ name, dst string }{
			{"go-mod", ge.gomodcache}, {"go-build", ge.gocache},
			{"cargo-registry", filepath.Join(home, ".cargo", "registry")},
			{"cargo-git", filepath.Join(home, ".cargo", "git")},
			{"nuget", filepath.Join(home, ".nuget", "packages")},
		} {
			if c.dst == "" {
				continue // no Go toolchain
			}
			upper, work := filepath.Join(cache, c.name, "upper"), filepath.Join(cache, c.name, "work")
			if err := errors.Join(os.MkdirAll(upper, 0o700), os.MkdirAll(work, 0o700)); err != nil {
				return nil, err
			}
			if st, err := os.Stat(c.dst); err == nil && st.IsDir() && bwrapOverlay() {
				// Each job has its own upper/work pair under sandboxCacheDir(repo), so concurrent
				// sessions never share a writable overlay layer.
				args = append(args, "--overlay-src", c.dst, "--overlay", upper, work, c.dst)
			} else {
				args = append(args, "--bind", upper, c.dst)
			}
		}
	}
	// pi's managed install and login. Its own state directory stays writable (it takes locks there).
	// shortcut: assumes pi's installer layout (~/.pi/agent); an npm-global pi outside PATH dirs is not mounted.
	// Credential isolation is still pending: auth.json is readable by any agent session because the
	// sandbox has open network; planned replacement is a per-job credential broker/short-lived token.
	agentDir := filepath.Join(home, ".pi", "agent")
	for _, f := range []string{"bin", "install", "auth.json", "settings.json", "models-store.json"} {
		ro(filepath.Join(agentDir, f))
	}
	if repo != "" {
		for _, d := range profile.AddDirs {
			ro(d)
		}
		// Linked files are symlinks into the main checkout, which the empty home would otherwise hide.
		for _, f := range linkNames(profile.Links) {
			if t, err := filepath.EvalSymlinks(filepath.Join(repo, f)); err == nil && !within(repo, t) {
				ro(t)
			}
		}
	}
	ro(files)
	if profile.FieldGuideDir != "" {
		fgDir, err := validateFieldGuideDirRuntime(profile.FieldGuideDir, repo)
		if err != nil {
			return nil, err
		}
		args = append(args, "--dir", fieldGuideMount, "--ro-bind", fgDir, fieldGuideMount)
	}
	if scratch.Host != "" {
		guest := scratch.Guest
		if guest == "" {
			guest = scratch.Host
		}
		if scratch.ReadOnly {
			args = append(args, "--ro-bind", scratch.Host, guest)
		} else {
			args = append(args, "--bind", scratch.Host, guest)
		}
	}
	if scratch.ArtifactsHost != "" && scratch.ArtifactsGuest != "" {
		args = append(args, "--ro-bind-try", scratch.ArtifactsHost, scratch.ArtifactsGuest)
	}
	if repo == "" {
		return append(args, "--chdir", files), nil
	}
	if common, err := gitDir(repo, "--git-common-dir"); err == nil && !within(repo, common) {
		ro(common) // a worktree's .git file points into the main checkout's .git
	}
	if writable {
		args = append(args, "--bind", repo, repo)
	} else {
		ro(repo)
	}
	return append(args, "--chdir", repo), nil
}

// podmanArgs runs pi in the agent-sm-pi image with the worktree at /work and the prompt files at
// /sm (or -w /sm with no repo mounted when repo is empty). Git there cannot follow the worktree's
// host path, so GIT_DIR points at the mounted .git.
func podmanArgs(profile Profile, repo, files string, writable bool, scratch ScratchMount, image, name string, args []string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	p := []string{"run", "--rm", "-i", "--name", name}
	if repo != "" {
		mode := ":ro"
		if writable {
			mode = ""
		}
		p = append(p, "-v", repo+":/work"+mode, "-w", "/work")
	} else {
		p = append(p, "-w", "/sm")
	}
	p = append(p,
		"-v", files+":/sm:ro",
		"-v", filepath.Join(home, ".pi", "agent", "auth.json")+":/root/.pi/agent/auth.json:ro",
		// The mounts belong to the host user, not the container's root.
		"-e", "GIT_CONFIG_COUNT=1", "-e", "GIT_CONFIG_KEY_0=safe.directory", "-e", "GIT_CONFIG_VALUE_0=*")
	if !writable {
		p = append(p, "-e", "GIT_OPTIONAL_LOCKS=0")
	}
	if scratch.Host != "" {
		guest := scratch.Guest
		if guest == "" {
			guest = "/scratch"
		}
		sMode := ""
		if scratch.ReadOnly {
			sMode = ":ro"
		}
		p = append(p, "-v", scratch.Host+":"+guest+sMode)
	}
	if scratch.ArtifactsHost != "" && scratch.ArtifactsGuest != "" {
		if st, err := os.Stat(scratch.ArtifactsHost); err == nil && st.IsDir() {
			p = append(p, "-v", scratch.ArtifactsHost+":"+scratch.ArtifactsGuest+":ro")
		}
	}
	if repo != "" {
		gd, gerr := gitDir(repo, "--git-dir")
		common, cerr := gitDir(repo, "--git-common-dir")
		if gerr == nil && cerr == nil {
			if rel, err := filepath.Rel(repo, gd); err == nil && filepath.IsLocal(rel) {
				p = append(p, "-e", "GIT_DIR=/work/"+filepath.ToSlash(rel))
			} else if rel, err := filepath.Rel(common, gd); err == nil && (rel == "." || filepath.IsLocal(rel)) {
				p = append(p, "-v", common+":/git:ro", "-e", "GIT_DIR=/git/"+filepath.ToSlash(rel))
			}
			p = append(p, "-e", "GIT_WORK_TREE=/work")
		}
		// add_dirs read-only: under home at the same place in the container's home, so ~/x stays ~/x;
		// anything else under /host (C:\x is /host/C/x).
		for _, d := range profile.AddDirs {
			v := filepath.VolumeName(d)
			dst := path.Join("/host", filepath.ToSlash(strings.TrimSuffix(v, ":")), filepath.ToSlash(d[len(v):]))
			if rel, err := filepath.Rel(home, d); err == nil && filepath.IsLocal(rel) {
				dst = "/root/" + filepath.ToSlash(rel)
			}
			p = append(p, "-v", d+":"+dst+":ro")
		}
	}
	if profile.FieldGuideDir != "" {
		fgDir, err := validateFieldGuideDirRuntime(profile.FieldGuideDir, repo)
		if err != nil {
			return nil, err
		}
		p = append(p, "-v", fgDir+":"+fieldGuideMount+":ro")
	}
	if repo != "" {
		// Linked files: the worktree's symlinks point at host paths the container cannot follow, and a
		// hard link would let a writable step change the main checkout's copy, so mount each read-only.
		for _, f := range linkNames(profile.Links) {
			if src := filepath.Join(repo, f); filepath.IsLocal(f) {
				if st, err := os.Stat(src); err == nil && !st.IsDir() {
					p = append(p, "-v", src+":/work/"+filepath.ToSlash(filepath.Clean(f))+":ro")
				}
			}
		}
	}
	p = append(p, image, "pi")
	for _, a := range args {
		path, at := strings.CutPrefix(a, "@")
		if rel, err := filepath.Rel(files, path); err == nil && filepath.IsLocal(rel) {
			a = "/sm/" + filepath.ToSlash(rel)
			if at {
				a = "@" + a
			}
		}
		p = append(p, a)
	}
	return p, nil
}

func gitDir(repo, flag string) (string, error) {
	if repo == "" {
		return "", fmt.Errorf("git rev-parse %s: empty repo", flag)
	}
	_, hasGitErr := os.Stat(filepath.Join(repo, ".git"))
	cacheKey := filepath.Clean(repo) + "\x00" + flag
	if hasGitErr == nil {
		if cached, ok := gitDirCache.Load(cacheKey); ok {
			return cached.(string), nil
		}
	}
	out, err := shWithProfile(Profile{}, context.Background(), repo, "git", "rev-parse", "--path-format=absolute", flag)
	if err != nil {
		return "", fmt.Errorf("git rev-parse %s: %s", flag, strings.TrimSpace(out))
	}
	res := filepath.Clean(strings.TrimSpace(out))
	if hasGitErr == nil {
		gitDirCache.Store(cacheKey, res)
	}
	return res, nil
}

// within reports whether path is base or inside it.
func within(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}
