package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// worktreeFixture is a main checkout and a linked worktree of it, as runs create them.
func worktreeFixture(t *testing.T) (main, wt string) {
	t.Helper()
	dir := realTempDir(t)
	main, wt = filepath.Join(dir, "main"), filepath.Join(dir, "wt")
	for _, args := range [][]string{
		{"init", "-q", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", main, "worktree", "add", "-q", wt, "-b", "work"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	return main, wt
}

func TestBwrapSandboxIsolates(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bwrap is Linux only")
	}
	if err := exec.Command("bwrap", "--ro-bind", "/", "/", "--unshare-all", "true").Run(); err != nil {
		t.Skipf("bwrap cannot create a sandbox here: %v", err)
	}
	_, wt := worktreeFixture(t)
	home, files := realTempDir(t), realTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("SM_SCRATCH_ROOT", realTempDir(t))
	for _, k := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "XDG_CACHE_HOME"} {
		t.Setenv(k, "") // derive the caches from the fake home
	}
	writeFile(t, filepath.Join(home, "secret"), "token", 0o600)
	writeFile(t, filepath.Join(files, "prompt.md"), "prompt", 0o600)
	tmp := realTempDir(t)
	run := func(writable bool, script string) (string, error) {
		args, err := bwrapArgs(defaultProfile("pi"), wt, files, tmp, writable, ScratchMount{})
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("bwrap", append(append(args, "--", "sh", "-c"), script)...).CombinedOutput()
		return string(out), err
	}
	out, err := run(true, `cat "$HOME/secret" 2>/dev/null && echo LEAK
echo escape > "$HOME/escape"
cat `+files+`/prompt.md && echo
echo edit > edited.txt && git status --short`)
	if err != nil || strings.Contains(out, "LEAK") || !strings.Contains(out, "prompt") || !strings.Contains(out, "edited.txt") {
		t.Fatalf("sandbox run: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, "escape")); err == nil {
		t.Fatal("a write outside the worktree reached the host")
	}
	// home and /tmp are on disk under tmp, not tmpfs that holds RAM.
	if out, err := run(false, "echo t > /tmp/big"); err != nil {
		t.Fatalf("sandbox /tmp not writable: %v %s", err, out)
	}
	for _, f := range []string{"home/escape", "tmp/big"} {
		if _, err := os.Stat(filepath.Join(tmp, f)); err != nil {
			t.Fatalf("%s is not on disk: %v", f, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "edited.txt")); string(b) != "edit\n" {
		t.Fatal("the edit step's write did not reach the worktree")
	}
	if out, err := run(false, "echo x > review.txt"); err == nil {
		t.Fatalf("a read-only step wrote the worktree: %s", out)
	}
	// The module cache is agent-sm's own and outlives the step; the host's stays untouched.
	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Skip("no Go toolchain for the cache check")
	}
	mc := strings.TrimSpace(string(modcache))
	if out, err := run(false, "echo m > "+mc+"/marker"); err != nil {
		t.Fatalf("module cache not writable: %v %s", err, out)
	}
	if out, err := run(false, "cat "+mc+"/marker"); err != nil || out != "m\n" {
		t.Fatalf("module cache did not persist between steps: %v %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(mc, "marker")); err == nil {
		t.Fatal("the agent wrote the host's module cache")
	}
	if b, _ := os.ReadFile(filepath.Join(sandboxCacheDir(wt), "go-mod", "upper", "marker")); string(b) != "m\n" {
		t.Fatal("the module cache is not agent-sm's own")
	}
	if !bwrapOverlay() {
		t.Log("bwrap has no overlays (needs 0.11+): the host's caches are not shared")
		return
	}
	// With overlays the host's cache shows through read-only underneath agent-sm's.
	if err := os.MkdirAll(mc, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(mc, "hostmod"), "host", 0o644)
	if out, err := run(false, "cat "+mc+"/hostmod && echo agent > "+mc+"/hostmod && cat "+mc+"/marker"); err != nil || out != "hostm\n" {
		t.Fatalf("overlay cache: %v %q", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(mc, "hostmod")); string(b) != "host" {
		t.Fatal("the agent changed the host's module cache through the overlay")
	}
}

// A linked ROM dump in a main checkout under home must be readable, not a dangling symlink.
func TestBwrapSandboxReadsLinkedFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bwrap is Linux only")
	}
	if err := exec.Command("bwrap", "--ro-bind", "/", "/", "--unshare-all", "true").Run(); err != nil {
		t.Skipf("bwrap cannot create a sandbox here: %v", err)
	}
	main, wt := worktreeFixture(t)
	t.Setenv("HOME", filepath.Dir(main))
	t.Setenv("SM_SCRATCH_ROOT", realTempDir(t))
	for _, k := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "XDG_CACHE_HOME"} {
		t.Setenv(k, "")
	}
	writeFile(t, filepath.Join(main, "pmdb.nds"), "rom", 0o644)
	p := defaultProfile("pi")
	p.Links = []string{"pmdb.nds"}
	if err := linkFiles(main, wt, p.Links); err != nil {
		t.Fatal(err)
	}
	args, err := bwrapArgs(p, wt, realTempDir(t), realTempDir(t), true, ScratchMount{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("bwrap", append(args, "--", "sh", "-c", "cat pmdb.nds; echo x > pmdb.nds && echo WROTE")...).CombinedOutput()
	if !strings.HasPrefix(string(out), "rom") || strings.Contains(string(out), "WROTE") {
		t.Fatalf("linked file in sandbox: %v\n%s", err, out)
	}
}

func TestSandboxEnvDropsCredentials(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-secret")
	t.Setenv("SSH_AUTH_SOCK", "/run/ssh-secret")
	t.Setenv("OPENCODE_API_KEY", "opencode-secret")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")
	t.Setenv("SM_SANDBOX_KEEP", "kept")
	t.Setenv("LANG", "en_US.UTF-8")
	env := strings.Join(sandboxEnv(defaultProfile("pi")), "\n")
	for _, secret := range []string{"secret", "SM_SANDBOX_KEEP", "SSH_AUTH_SOCK"} {
		if strings.Contains(env, secret) {
			t.Fatalf("sandbox env leaked %q: %s", secret, env)
		}
	}
	if !strings.Contains(env, "LANG=en_US.UTF-8") || !strings.Contains(env, "PATH=") {
		t.Fatalf("sandbox env dropped allowlisted variables: %s", env)
	}
}

// bwrap must not mount host / wholesale, and each repository/job gets its own cache overlays.
func TestBwrapArgsExplicitMountsAndPerJobCache(t *testing.T) {
	useProfile(t, defaultProfile("pi"))
	_, wtA := worktreeFixture(t)
	_, wtB := worktreeFixture(t)
	home := realTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SM_SCRATCH_ROOT", realTempDir(t))
	for _, k := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "XDG_CACHE_HOME"} {
		t.Setenv(k, "")
	}
	if err := os.MkdirAll(filepath.Join(home, ".cargo", "registry"), 0o755); err != nil {
		t.Fatal(err)
	}
	argsA, err := bwrapArgs(defaultProfile("pi"), wtA, realTempDir(t), realTempDir(t), false, ScratchMount{})
	if err != nil {
		t.Fatal(err)
	}
	argsB, err := bwrapArgs(defaultProfile("pi"), wtB, realTempDir(t), realTempDir(t), false, ScratchMount{})
	if err != nil {
		t.Fatal(err)
	}
	joinedA := strings.Join(argsA, " ")
	if strings.Contains(joinedA, "--ro-bind / /") || !strings.Contains(joinedA, "--ro-bind-try /usr /usr") {
		t.Fatalf("expected explicit system mounts, not host root: %s", joinedA)
	}
	for _, sys := range []string{"/usr", "/bin", "/sbin", "/lib", "/etc"} {
		if !strings.Contains(joinedA, "--ro-bind-try "+sys+" "+sys) {
			t.Errorf("missing explicit system mount %s: %s", sys, joinedA)
		}
	}
	upperA := filepath.Join(sandboxCacheDir(wtA), "cargo-registry", "upper")
	upperB := filepath.Join(sandboxCacheDir(wtB), "cargo-registry", "upper")
	if !strings.Contains(joinedA, upperA) || !strings.Contains(strings.Join(argsB, " "), upperB) {
		t.Fatalf("cache uppers not wired per job: %s / %s", joinedA, strings.Join(argsB, " "))
	}
	if upperA == upperB {
		t.Fatalf("two jobs share cache overlay upper %s", upperA)
	}
	if sandboxCacheDir(wtA) != sandboxCacheDir(wtA) {
		t.Fatal("cache directory is not stable for one job")
	}
}

func TestSweepSandboxTmpRemovesStaleSessions(t *testing.T) {
	t.Setenv("SM_SCRATCH_ROOT", t.TempDir())
	root := filepath.Join(scratchRoot(), "sandbox-tmp")
	stale := filepath.Join(root, "stale-session", "tmp")
	keep := filepath.Join(scratchRoot(), "other")
	for _, d := range []string{stale, keep} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(stale, "leftover"), "x", 0o600)
	writeFile(t, filepath.Join(keep, "keep"), "ok", 0o600)
	sweepSandboxTmp()
	if _, err := os.Stat(filepath.Join(root, "stale-session")); !os.IsNotExist(err) {
		t.Fatalf("stale sandbox-tmp session was not swept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(keep, "keep")); err != nil {
		t.Fatalf("sweep touched unrelated scratch data: %v", err)
	}
}

func TestPodmanArgsMapPathsIntoContainer(t *testing.T) {
	main, wt := worktreeFixture(t)
	files := realTempDir(t)
	common := filepath.Join(main, ".git")
	got := strings.Join(mustPodman(t, wt, files, false, []string{"-p", "--append-system-prompt", filepath.Join(files, "system.md"), "@" + filepath.Join(files, "prompt.md")}), " ")
	for _, want := range []string{
		wt + ":/work:ro", files + ":/sm:ro", common + ":/git:ro",
		"GIT_DIR=/git/worktrees/wt", "GIT_WORK_TREE=/work",
		"img pi -p --append-system-prompt /sm/system.md @/sm/prompt.md",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in: %s", want, got)
		}
	}
	if got := strings.Join(mustPodman(t, main, files, true, nil), " "); !strings.Contains(got, main+":/work ") || !strings.Contains(got, "GIT_DIR=/work/.git") {
		t.Errorf("main checkout args: %s", got)
	}
}

// add_dirs and linked files reach the podman sandbox read-only; ~/x keeps its place under home.
func TestPodmanArgsMountAddDirsAndLinks(t *testing.T) {
	_, wt := worktreeFixture(t)
	if err := os.WriteFile(filepath.Join(wt, "p569.nds"), []byte("rom"), 0o644); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	outside, want := "/data/saves", "/host/data/saves"
	if runtime.GOOS == "windows" {
		outside, want = `D:\data\saves`, "/host/D/data/saves"
	}
	old := settings
	t.Cleanup(func() { settings = old })
	settings.AddDirs = []string{filepath.Join(home, "venvs", "desmume"), outside}
	settings.Links = []string{"p569.nds", "missing.bin"}
	got := strings.Join(mustPodman(t, wt, realTempDir(t), true, nil), "\n")
	for _, w := range []string{
		filepath.Join(home, "venvs", "desmume") + ":/root/venvs/desmume:ro",
		outside + ":" + want + ":ro",
		filepath.Join(wt, "p569.nds") + ":/work/p569.nds:ro",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "missing.bin") {
		t.Errorf("mounted a link the worktree does not have:\n%s", got)
	}
}

func mustPodman(t *testing.T, repo, files string, writable bool, args []string) []string {
	t.Helper()
	p, err := podmanArgs(settings, repo, files, writable, ScratchMount{}, "img", "agent-sm-test", args)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A podman that cannot run (no binary, stopped machine) must not be reported as a missing image.
func TestSandboxedPodmanFailureIsNotMissingImage(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SM_SANDBOX_IMAGE", "")
	cfg := SandboxConfig{Mode: "podman", Off: false}
	_, err := sandboxed(context.Background(), cfg, defaultProfile("pi"), t.TempDir(), t.TempDir(), false, ScratchMount{}, []string{"-p"})
	if err == nil || strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "podman cannot check image") {
		t.Fatalf("want a podman failure, got: %v", err)
	}
}

// The preflight only gates podman: runs with the sandbox off or in bwrap never ask podman.
func TestSandboxPreflightSkipsWithoutPodman(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := sandboxPreflight(SandboxConfig{Mode: "podman", Off: true}); err != nil {
		t.Errorf("sandbox off: %v", err)
	}
	if err := sandboxPreflight(SandboxConfig{Mode: "bwrap", Off: false}); err != nil {
		t.Errorf("bwrap: %v", err)
	}
}

// The diagnose step passes the whole scratch directory as its prompt files: podman must mount it
// at /sm, where the auditor's prompt says it is, and find the prompt file in its transcripts.
func TestPodmanMountsScratchForAuditor(t *testing.T) {
	scratch := t.TempDir()
	prompt := filepath.Join(scratch, "transcripts", "pi-diagnose-1", "prompt.md")
	got := strings.Join(mustPodman(t, t.TempDir(), scratch, false, []string{"@" + prompt}), " ")
	for _, w := range []string{scratch + ":/sm:ro", "@/sm/transcripts/pi-diagnose-1/prompt.md"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func TestBwrapAndPodmanScratchMounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SM_SCRATCH_ROOT", t.TempDir())
	p := defaultProfile("pi")
	repo := t.TempDir()
	files := t.TempDir()
	runDir := t.TempDir()

	c := &Ctx{
		Repo:    repo,
		Scratch: runDir,
		Issue:   12,
		Units:   []Unit{{ID: "../evil", Title: "t"}},
		UnitIdx: 0,
	}
	r := testRun(t, p, c, "")

	// Check podman mode scratch mounts and dispatch visible path.
	r.Sandbox = SandboxConfig{Mode: "podman", Off: false}
	for _, tc := range []struct {
		state    State
		writable bool
		wantRO   bool
		wantUnit bool
	}{
		{Plan, false, true, false},
		{Review, false, true, false},
		{Diagnose, false, true, false},
		{Investigate, false, false, true},
		{Execute, true, false, false},
	} {
		sm, err := r.scratchSpec(tc.state)
		if err != nil {
			t.Fatalf("%v scratchSpec: %v", tc.state, err)
		}
		if sm.ReadOnly != tc.wantRO {
			t.Errorf("%v ReadOnly = %v, want %v", tc.state, sm.ReadOnly, tc.wantRO)
		}
		if sm.Guest != "/scratch" {
			t.Errorf("%v podman Guest = %q, want /scratch", tc.state, sm.Guest)
		}
		if tc.wantUnit {
			if strings.Contains(sm.Host, "..") || !strings.HasPrefix(filepath.Base(sm.Host), "unit-") {
				t.Errorf("Investigate unit dir not sanitized: %q", sm.Host)
			}
		}
		podArgs, err := podmanArgs(p, repo, files, tc.writable, sm, "img", "name", []string{"-p"})
		if err != nil {
			t.Fatalf("%v podmanArgs: %v", tc.state, err)
		}
		joined := strings.Join(podArgs, " ")
		wantVol := sm.Host + ":/scratch"
		if tc.wantRO {
			wantVol += ":ro"
		}
		if !strings.Contains(joined, wantVol) {
			t.Errorf("%v podman missing %q in %s", tc.state, wantVol, joined)
		}
		if !strings.Contains(joined, files+":/sm:ro") {
			t.Errorf("%v podman missing /sm:ro in %s", tc.state, joined)
		}
		if tree, err := compileRunPrompt(r, dispatchInput(r, tc.state, "", nil)); err != nil || !strings.Contains(tree.User, "Scratch directory: /scratch.") {
			t.Errorf("%v dispatch missing /scratch (err=%v): %s", tc.state, err, tree.User)
		}
	}

	// Check bwrap mode scratch mounts.
	r.Sandbox = SandboxConfig{Mode: "bwrap", Off: false}
	for _, tc := range []struct {
		state    State
		writable bool
		wantFlag string
	}{
		{Plan, false, "--ro-bind"},
		{Investigate, false, "--bind"},
		{Execute, true, "--bind"},
	} {
		sm, err := r.scratchSpec(tc.state)
		if err != nil {
			t.Fatalf("%v bwrap scratchSpec: %v", tc.state, err)
		}
		bArgs, err := bwrapArgs(p, repo, files, t.TempDir(), tc.writable, sm)
		if err != nil {
			t.Fatalf("%v bwrapArgs: %v", tc.state, err)
		}
		joined := strings.Join(bArgs, " ")
		wantBind := tc.wantFlag + " " + sm.Host + " " + sm.Guest
		if !strings.Contains(joined, wantBind) {
			t.Errorf("%v bwrap missing %q in %s", tc.state, wantBind, joined)
		}
	}
}

func TestGITOptionalLocksReadOnlySteps(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SM_SCRATCH_ROOT", t.TempDir())
	p := defaultProfile("pi")
	repo := t.TempDir()
	files := t.TempDir()

	// sandboxOff: cmd.Env has GIT_OPTIONAL_LOCKS=0 for read-only, absent for writable.
	roCmd, err := sandboxed(context.Background(), SandboxConfig{Off: true}, p, repo, files, false, ScratchMount{}, []string{"-p"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(roCmd.Env, "GIT_OPTIONAL_LOCKS=0") {
		t.Errorf("sandboxOff read-only missing GIT_OPTIONAL_LOCKS=0: %v", roCmd.Env)
	}
	rwCmd, err := sandboxed(context.Background(), SandboxConfig{Off: true}, p, repo, files, true, ScratchMount{}, []string{"-p"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rwCmd.Env, "GIT_OPTIONAL_LOCKS=0") {
		t.Errorf("sandboxOff writable unexpectedly set GIT_OPTIONAL_LOCKS=0: %v", rwCmd.Env)
	}

	// podman: -e GIT_OPTIONAL_LOCKS=0 present for read-only, absent for writable.
	roPod, err := podmanArgs(p, repo, files, false, ScratchMount{}, "img", "n", []string{"-p"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(roPod, "GIT_OPTIONAL_LOCKS=0") {
		t.Errorf("podman read-only missing GIT_OPTIONAL_LOCKS=0: %v", roPod)
	}
	rwPod, err := podmanArgs(p, repo, files, true, ScratchMount{}, "img", "n", []string{"-p"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rwPod, "GIT_OPTIONAL_LOCKS=0") {
		t.Errorf("podman writable unexpectedly set GIT_OPTIONAL_LOCKS=0: %v", rwPod)
	}
}

func TestRepoLessSandboxArgs(t *testing.T) {
	home, fgDir := setupExternalFieldGuide(t, true)
	realFG, err := filepath.EvalSymlinks(fgDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SM_SCRATCH_ROOT", t.TempDir())
	files := t.TempDir()
	addDir := t.TempDir()

	p := defaultProfile("pi")
	p.FieldGuideDir = fgDir
	p.AddDirs = []string{addDir}
	p.Links = []string{"linked.bin"}

	// sb.Off uses files as working directory when repo is empty.
	offCmd, err := sandboxed(context.Background(), SandboxConfig{Off: true}, p, "", files, false, ScratchMount{}, []string{"-p"})
	if err != nil {
		t.Fatalf("sandboxed off repo-less: %v", err)
	}
	if offCmd.Dir != files {
		t.Fatalf("sb.Off Dir = %q, want %q", offCmd.Dir, files)
	}

	// bwrap skips repo caches, add_dirs, links, git-common-dir, and repo bind; keeps auth.json:ro and --chdir files.
	bArgs, err := bwrapArgs(p, "", files, t.TempDir(), false, ScratchMount{})
	if err != nil {
		t.Fatalf("bwrapArgs repo-less: %v", err)
	}
	bJoined := strings.Join(bArgs, " ")
	for _, forbidden := range []string{addDir, "linked.bin", "--overlay-src", "sandbox-cache"} {
		if strings.Contains(bJoined, forbidden) {
			t.Fatalf("bwrapArgs repo-less leaked %q: %s", forbidden, bJoined)
		}
	}
	for _, want := range []string{
		"--chdir " + files,
		filepath.Join(home, ".pi", "agent", "auth.json"),
		"--ro-bind " + filepath.Clean(realFG) + " " + fieldGuideMount,
	} {
		if !strings.Contains(bJoined, want) {
			t.Fatalf("bwrapArgs repo-less missing %q: %s", want, bJoined)
		}
	}

	// podman omits -v repo:/work, add_dirs, links, GIT_DIR; uses -w /sm and keeps auth.json:ro.
	pArgs, err := podmanArgs(p, "", files, false, ScratchMount{}, "img", "agent-sm-distill", []string{"-p", "@" + filepath.Join(files, "prompt.md")})
	if err != nil {
		t.Fatalf("podmanArgs repo-less: %v", err)
	}
	pJoined := strings.Join(pArgs, " ")
	for _, forbidden := range []string{":/work", "GIT_DIR=", "GIT_WORK_TREE=", addDir, "linked.bin"} {
		if strings.Contains(pJoined, forbidden) {
			t.Fatalf("podmanArgs repo-less leaked %q: %s", forbidden, pJoined)
		}
	}
	for _, want := range []string{
		"-w /sm",
		files + ":/sm:ro",
		filepath.Join(home, ".pi", "agent", "auth.json") + ":/root/.pi/agent/auth.json:ro",
		filepath.Clean(realFG) + ":" + fieldGuideMount + ":ro",
		"@/sm/prompt.md",
	} {
		if !strings.Contains(pJoined, want) {
			t.Fatalf("podmanArgs repo-less missing %q: %s", want, pJoined)
		}
	}
}

func TestSweepSandboxTmpPreservesLockedSession(t *testing.T) {
	t.Setenv("SM_SCRATCH_ROOT", t.TempDir())
	root := filepath.Join(scratchRoot(), "sandbox-tmp")
	active := filepath.Join(root, "active-session")
	stale := filepath.Join(root, "stale-session")
	for _, d := range []string{active, stale} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lockF, err := os.OpenFile(filepath.Join(active, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockFile(lockF); err != nil {
		lockF.Close()
		t.Fatalf("lockFile: %v", err)
	}
	defer func() {
		_ = unlockFile(lockF)
		_ = lockF.Close()
	}()

	sweepSandboxTmp()
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("active locked sandbox-tmp dir was removed: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale unlocked sandbox-tmp dir was not removed: %v", err)
	}
}

func TestSweepSandboxCacheRemovesDeletedRepoAndOldUnlocked(t *testing.T) {
	t.Setenv("SM_SCRATCH_ROOT", t.TempDir())
	jobsRoot := filepath.Join(scratchRoot(), "sandbox-cache", "jobs")
	existingRepo := t.TempDir()
	deletedRepo := filepath.Join(t.TempDir(), "gone")

	deletedJob := filepath.Join(jobsRoot, "deleted-repo")
	liveJob := filepath.Join(jobsRoot, "live-repo")
	oldJob := filepath.Join(jobsRoot, "old-job")
	lockedJob := filepath.Join(jobsRoot, "locked-deleted")
	for _, d := range []string{deletedJob, liveJob, oldJob, lockedJob} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(deletedJob, "repo.path"), deletedRepo, 0o600)
	writeFile(t, filepath.Join(liveJob, "repo.path"), existingRepo, 0o600)
	writeFile(t, filepath.Join(lockedJob, "repo.path"), deletedRepo, 0o600)
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(oldJob, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	lockF, err := os.OpenFile(filepath.Join(lockedJob, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockFile(lockF); err != nil {
		lockF.Close()
		t.Fatalf("lockFile: %v", err)
	}
	defer func() {
		_ = unlockFile(lockF)
		_ = lockF.Close()
	}()

	sweepSandboxCache()
	for _, removed := range []string{deletedJob, oldJob} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned, err=%v", removed, err)
		}
	}
	for _, kept := range []string{liveJob, lockedJob} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be preserved, err=%v", kept, err)
		}
	}
}
