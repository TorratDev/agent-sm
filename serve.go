package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

//go:embed examples/go.json examples/dotnet.json examples/rust.json
var languageProfileFiles embed.FS

// autoSettings is true when `serve` started without a config, so each queued repo gets its own language profile.
var autoSettings bool

func languageProfile(name string) (Profile, error) {
	path := map[string]string{"go": "examples/go.json", "dotnet": "examples/dotnet.json", "rust": "examples/rust.json"}[name]
	if path == "" {
		return Profile{}, fmt.Errorf("unknown language profile %q", name)
	}
	data, err := languageProfileFiles.ReadFile(path)
	if err != nil {
		return Profile{}, err
	}
	p := defaultProfile("pi")
	if err := decodeStrict(data, &p); err != nil {
		return Profile{}, fmt.Errorf("language profile %q: %w", name, err)
	}
	if err := p.validate(); err != nil {
		return Profile{}, fmt.Errorf("language profile %q: %w", name, err)
	}
	return p, nil
}

// installedProviders says which agent CLIs are on PATH, for the page's agent switch.
func installedProviders() map[string]bool {
	m := map[string]bool{}
	_, err := exec.LookPath("pi")
	m["pi"] = err == nil
	return m
}

func autoLanguageProfile(repo string) (Profile, error) {
	root := repo
	if root == "" {
		root = "."
	}
	canonical, err := filepath.Abs(root)
	if err != nil {
		return Profile{}, err
	}
	if _, err := os.Stat(filepath.Join(canonical, "go.mod")); err == nil {
		return languageProfile("go")
	}
	if _, err := os.Stat(filepath.Join(canonical, "Cargo.toml")); err == nil {
		return languageProfile("rust")
	}
	for _, pattern := range []string{"*.sln", "*.slnx"} {
		if m, _ := filepath.Glob(filepath.Join(canonical, pattern)); len(m) > 0 {
			return languageProfile("dotnet")
		}
	}
	p := defaultProfile("pi")
	p.Checks = []string{"git diff --check"}
	return p, nil
}

func autoProfile(repo string) (Profile, error) {
	p, err := autoLanguageProfile(repo)
	if err != nil {
		return Profile{}, err
	}
	if v, ok := os.LookupEnv("SM_FIELD_GUIDE_DIR"); ok {
		if strings.TrimSpace(v) == "" {
			return p, fmt.Errorf("SM_FIELD_GUIDE_DIR must not be blank")
		}
		abs, err := filepath.Abs(v)
		if err != nil {
			return p, err
		}
		p.FieldGuideDir = abs
	}
	if err := p.applyLimitEnv(); err != nil {
		return p, err
	}
	if err := p.applyTranscriptEnv(); err != nil {
		return p, err
	}
	return p, p.validate()
}

func canonicalRepo(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("repository path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	out, err := shWithProfile(Profile{}, context.Background(), absolute, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not a Git working tree: %w: %s", err, tail(out, 300))
	}
	return filepath.Abs(strings.TrimSpace(out))
}

type folderEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type folderListing struct {
	Path        string        `json:"path"`
	Parent      string        `json:"parent"`
	Directories []folderEntry `json:"directories"`
	Repo        string        `json:"repo"`
	GitError    string        `json:"git_error,omitempty"`
}

// configuredRoots returns the directories the folder browser and repository picker may
// reach. SM_ALLOWED_ROOTS narrows them explicitly; otherwise the user's home directory is the
// default. Configured add_dirs and extra roots (for example the serve repo) are included.
func configuredRoots(p Profile, extra ...string) []string {
	var raw []string
	if v := os.Getenv("SM_ALLOWED_ROOTS"); v != "" {
		raw = append(raw, filepath.SplitList(v)...)
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		raw = append(raw, home)
	}
	raw = append(raw, p.AddDirs...)
	raw = append(raw, extra...)
	return normalizeRoots(raw)
}

// normalizeRoots canonicalizes roots through filepath.EvalSymlinks and removes duplicates.
func normalizeRoots(raw []string) []string {
	seen := map[string]bool{}
	var roots []string
	for _, r := range raw {
		if strings.TrimSpace(r) == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		key := filepath.Clean(abs)
		if seen[key] {
			continue
		}
		seen[key] = true
		roots = append(roots, abs)
	}
	return roots
}

func pathWithinAny(realPath string, roots []string) bool {
	for _, root := range roots {
		if within(root, realPath) {
			return true
		}
	}
	return false
}

// resolveAllowedPath resolves symlinks and requires the real path to stay inside an allowed root.
func resolveAllowedPath(path string, roots []string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if !pathWithinAny(real, roots) {
		return "", fmt.Errorf("path %q is outside the allowed directories", path)
	}
	return real, nil
}

// allowedRepo canonicalizes a selected repository and re-checks the result after symlink
// resolution, so a link inside an allowed root cannot select a repository outside it.
func allowedRepo(path string, roots []string) (string, error) {
	resolved, err := resolveAllowedPath(path, roots)
	if err != nil {
		return "", err
	}
	canonical, err := canonicalRepo(resolved)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(canonical)
	if err != nil {
		return "", err
	}
	if !pathWithinAny(real, roots) {
		return "", fmt.Errorf("repository %q is outside the allowed directories", path)
	}
	return canonical, nil
}

func folderRoutes(mux *http.ServeMux, authed func(http.ResponseWriter, *http.Request) bool, roots ...string) {
	allowed := normalizeRoots(roots)
	if len(allowed) == 0 {
		allowed = configuredRoots(Profile{})
	}
	mux.HandleFunc("/api/folders", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		var req *struct {
			Path string `json:"path"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&req) != nil || req == nil || decoder.Decode(new(any)) != io.EOF {
			http.Error(w, "bad folder request", http.StatusBadRequest)
			return
		}
		path := req.Path
		if path == "" {
			home, err := os.UserHomeDir()
			real, rerr := filepath.EvalSymlinks(home)
			if err == nil && rerr == nil && pathWithinAny(real, allowed) {
				path = home
			} else if len(allowed) > 0 {
				path = allowed[0]
			} else if err != nil {
				http.Error(w, "cannot locate home folder: "+err.Error(), http.StatusBadRequest)
				return
			} else {
				path = home
			}
		}
		path, err := resolveAllowedPath(path, allowed)
		if err != nil {
			http.Error(w, "cannot read folder: "+err.Error(), http.StatusBadRequest)
			return
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			http.Error(w, "cannot read folder: "+err.Error(), http.StatusBadRequest)
			return
		}
		listing := folderListing{Path: path, Parent: filepath.Dir(path), Directories: []folderEntry{}}
		for _, entry := range entries {
			if entry.IsDir() {
				child := filepath.Join(path, entry.Name())
				if _, err := resolveAllowedPath(child, allowed); err == nil {
					listing.Directories = append(listing.Directories, folderEntry{Name: entry.Name(), Path: child})
				}
			}
		}
		listing.Repo, err = canonicalRepo(path)
		if err != nil {
			listing.GitError = err.Error()
		} else if realRepo, rerr := filepath.EvalSymlinks(listing.Repo); rerr != nil || !pathWithinAny(realRepo, allowed) {
			listing.Repo = ""
			listing.GitError = "repository root is outside the allowed directories"
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, listing)
	})
}

const (
	sessionCookieName  = "sm_session"
	apiTokenHeader     = "X-SM-Token"
	serveTokenFileName = "serve-token"
)

// tokenEqual compares secrets in constant time.
func tokenEqual(want, got string) bool {
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

func newServeSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// writeServeToken persists the CLI/TUI API token with private permissions (0600).
func writeServeToken(root, token string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(root, serveTokenFileName)
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func readServeToken(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, serveTokenFileName))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

type serveAuth struct {
	token   string
	session string
}

func (a serveAuth) valid(r *http.Request) bool {
	if tokenEqual(a.token, r.Header.Get(apiTokenHeader)) {
		return true
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && tokenEqual(a.session, c.Value) {
		return true
	}
	return false
}

func isLoopbackHost(host string) bool {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return isLoopbackHost(host)
}

// validateServeAddr refuses to expose the unauthenticated-HTTP local API on a non-loopback
// interface unless TLS is configured explicitly.
func validateServeAddr(addr string, tlsEnabled bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid serve address %q: %w", addr, err)
	}
	if isLoopbackHost(host) {
		return nil
	}
	if !tlsEnabled {
		return fmt.Errorf("refusing non-loopback bind %q without TLS (set SM_SERVE_TLS_CERT and SM_SERVE_TLS_KEY)", addr)
	}
	return nil
}

func localHosts(addr string) map[string]bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	return map[string]bool{
		"127.0.0.1:" + port: true,
		"localhost:" + port: true,
		"[::1]:" + port:     true,
	}
}

func isWildcardHost(host string) bool {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	return h == "" || h == "0.0.0.0" || h == "::"
}

func hostPortWithDefault(entry, defaultPort string) (string, bool) {
	entry = strings.TrimSpace(entry)
	if entry == "" || strings.ContainsAny(entry, "/\\ \t\r\n@") {
		return "", false
	}
	if h, p, err := net.SplitHostPort(entry); err == nil {
		h = strings.Trim(h, "[]")
		if h == "" || p == "" {
			return "", false
		}
		return strings.ToLower(net.JoinHostPort(h, p)), true
	}
	h := strings.Trim(entry, "[]")
	if h == "" || defaultPort == "" {
		return "", false
	}
	return strings.ToLower(net.JoinHostPort(h, defaultPort)), true
}

func allowedServeHosts(addr string, allowRemote bool) (hosts map[string]bool, wildcardRemote bool, listenPort string) {
	hosts = localHosts(addr)
	if hosts == nil {
		hosts = map[string]bool{}
	}
	bindHost, port, err := net.SplitHostPort(addr)
	if err != nil {
		return hosts, false, ""
	}
	listenPort = port
	if !allowRemote {
		return hosts, false, listenPort
	}
	if !isWildcardHost(bindHost) {
		if hp, ok := hostPortWithDefault(addr, port); ok {
			hosts[hp] = true
		}
	}
	rawEnv := strings.TrimSpace(os.Getenv("SM_SERVE_ALLOWED_HOSTS"))
	if rawEnv != "" {
		for _, entry := range strings.Split(rawEnv, ",") {
			if hp, ok := hostPortWithDefault(entry, port); ok {
				hosts[hp] = true
			}
		}
	} else if isWildcardHost(bindHost) {
		wildcardRemote = true
	}
	return hosts, wildcardRemote, listenPort
}

func requestHostAllowed(rHost string, okHost map[string]bool, wildcardRemote bool, listenPort string) bool {
	if rHost == "" || strings.ContainsAny(rHost, "/\\ \t\r\n@") {
		return false
	}
	norm := strings.ToLower(rHost)
	if okHost[norm] {
		return true
	}
	if h, p, err := net.SplitHostPort(rHost); err == nil {
		h = strings.Trim(h, "[]")
		if h == "" || p == "" {
			return false
		}
		joined := strings.ToLower(net.JoinHostPort(h, p))
		if okHost[joined] {
			return true
		}
		if wildcardRemote && listenPort != "" && p == listenPort {
			return true
		}
	}
	return false
}

func originAllowed(origin string, hosts map[string]bool, scheme string) bool {
	if origin == "" {
		return true
	}
	prefix := scheme + "://"
	return strings.HasPrefix(origin, prefix) && hosts[strings.ToLower(strings.TrimPrefix(origin, prefix))]
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

// indexHandler serves the page and bootstraps a private browser session cookie. The API token
// itself is never embedded in the page.
func indexHandler(defaultRepo, provider, sessionToken string, tlsEnabled bool) http.HandlerFunc {
	repoJSON, _ := json.Marshal(defaultRepo)
	providerJSON, _ := json.Marshal(provider)
	page := strings.Replace(string(indexHTML), "__REPO__", string(repoJSON), 1)
	page = strings.Replace(page, "__AGENT__", string(providerJSON), 1)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: sessionToken, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: tlsEnabled})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	}
}

// serveHandler wraps the serve mux with host/origin/remote checks, auth for every /api/*
// route, and browser hardening headers.
func serveHandler(mux http.Handler, addr string, tlsEnabled bool, authorized func(*http.Request) bool) http.Handler {
	scheme := "http"
	if tlsEnabled {
		scheme = "https"
	}
	allowRemote := tlsEnabled && !isLoopbackAddr(addr)
	okHost, wildcardRemote, listenPort := allowedServeHosts(addr, allowRemote)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if !requestHostAllowed(r.Host, okHost, wildcardRemote, listenPort) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			if wildcardRemote {
				if !strings.EqualFold(o, scheme+"://"+r.Host) {
					http.Error(w, "forbidden origin", http.StatusForbidden)
					return
				}
			} else if !originAllowed(o, okHost, scheme) {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		if !allowRemote && !isLoopbackAddr(r.RemoteAddr) {
			http.Error(w, "forbidden remote address", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && !authorized(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func json_unmarshal(b []byte, v any) bool { return json.Unmarshal(b, v) == nil }

func scratchRoot() string {
	if r := os.Getenv("SM_SCRATCH_ROOT"); r != "" {
		return r
	}
	// Durable by default: run history must survive a reboot, which /tmp does not.
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return filepath.Join(os.TempDir(), "agent-sm")
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "agent-sm")
}

func readLines(path string, keep int) []json.RawMessage {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []json.RawMessage
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "{") && json.Valid([]byte(l)) {
			out = append(out, json.RawMessage(l))
		}
	}
	if len(out) > keep {
		out = out[len(out)-keep:]
	}
	return out
}

func resolveDirRunID(root, dir string) (RunID, bool) {
	if rec, err := LoadRunRecord(dir); err == nil {
		if id, perr := ParseRunID(rec.RunID); perr == nil {
			return id, true
		}
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return RunID{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	attempt := 0
	last := parts[len(parts)-1]
	if strings.HasPrefix(last, "attempt-") {
		a, err := strconv.Atoi(strings.TrimPrefix(last, "attempt-"))
		if err != nil || a <= 0 || len(parts) < 2 {
			return RunID{}, false
		}
		attempt = a
		parts = parts[:len(parts)-1]
	}
	issueStr := parts[len(parts)-1]
	issue, err := strconv.Atoi(issueStr)
	if err != nil || issue <= 0 {
		return RunID{}, false
	}
	repo := "legacy-cli"
	if len(parts) == 3 && parts[0] == "repos" {
		repo = "legacy-repo-" + parts[1]
	}
	if b, err := os.ReadFile(filepath.Join(dir, "ctx.json")); err == nil {
		var c struct {
			Repo string `json:"Repo"`
		}
		if json.Unmarshal(b, &c) == nil && strings.TrimSpace(c.Repo) != "" {
			repo = canonicalMainRepo(c.Repo)
		}
	}
	id := RunID{Repo: repo, Issue: issue, Attempt: attempt}
	if id.Validate() != nil {
		return RunID{}, false
	}
	return id, true
}

func runDirMtime(dir string) int64 {
	var best int64
	for _, name := range []string{"status.json", "events.jsonl", runRecordFile, "ctx.json", "diagnosis.json"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && fi.ModTime().UnixNano() > best {
			best = fi.ModTime().UnixNano()
		}
	}
	return best
}

// latestRun is the newest run directory under root (by the mtime of its status.json, events.jsonl, run.json, ctx.json, or diagnosis.json).
func latestRun(root string) (RunID, string) {
	var best int64
	var bestID RunID
	var bestDir string
	for id, dir := range runDirs(root) {
		if mt := runDirMtime(dir); mt > best {
			best, bestID, bestDir = mt, id, dir
		}
	}
	return bestID, bestDir
}

// runDirs maps each RunID to its newest run directory under root.
func runDirs(root string) map[RunID]string {
	dirs, newest := map[RunID]string{}, map[RunID]int64{}
	for _, pat := range []string{"*", "*/attempt-*", "repos/*/*", "repos/*/*/attempt-*"} {
		for _, marker := range []string{"events.jsonl", runRecordFile} {
			files, _ := filepath.Glob(filepath.Join(root, pat, marker))
			for _, f := range files {
				dir := filepath.Dir(f)
				id, ok := resolveDirRunID(root, dir)
				if !ok {
					continue
				}
				mt := runDirMtime(dir)
				if mt == 0 {
					if fi, err := os.Stat(f); err == nil {
						mt = fi.ModTime().UnixNano()
					}
				}
				if mt >= newest[id] {
					dirs[id], newest[id] = dir, mt
				}
			}
		}
	}
	return dirs
}

// dismissRun moves only the exact RunID's directory to root/archive/<time>/, where runDirs does not look.
func dismissRun(root string, id RunID) error {
	if err := id.Validate(); err != nil {
		return err
	}
	dir, ok := runDirs(root)[id]
	if !ok || dir == "" {
		return fs.ErrNotExist
	}
	dest := filepath.Join(root, "archive", time.Now().Format("20060102-150405.000"))
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return err
	}
	to := filepath.Join(dest, rel)
	if err := os.MkdirAll(filepath.Dir(to), privateDirMode); err != nil {
		return err
	}
	return os.Rename(dir, to)
}

// RunQuery identifies a run by opaque run_id, (repo, issue, attempt), or unambiguous issue.
type RunQuery struct {
	RunID   string
	Repo    string
	Issue   int
	Attempt *int
}

var errAmbiguousRun = errors.New("ambiguous run lookup")

func lookupRun(root string, q RunQuery) (RunID, string, error) {
	dirs := runDirs(root)
	if q.RunID != "" {
		id, err := ParseRunID(q.RunID)
		if err != nil {
			return RunID{}, "", err
		}
		dir, ok := dirs[id]
		if !ok {
			return RunID{}, "", fs.ErrNotExist
		}
		return id, dir, nil
	}
	if q.Issue <= 0 {
		return RunID{}, "", fmt.Errorf("run_id or positive issue is required")
	}
	canonRepo := ""
	if q.Repo != "" {
		canonRepo = canonicalMainRepo(q.Repo)
	}
	var matches []RunID
	for id := range dirs {
		if id.Issue != q.Issue {
			continue
		}
		if canonRepo != "" && id.Repo != canonRepo {
			continue
		}
		if q.Attempt != nil && id.Attempt != *q.Attempt {
			continue
		}
		matches = append(matches, id)
	}
	if len(matches) == 0 {
		return RunID{}, "", fs.ErrNotExist
	}
	if len(matches) > 1 {
		sort.Slice(matches, func(i, j int) bool {
			if matches[i].Repo != matches[j].Repo {
				return matches[i].Repo < matches[j].Repo
			}
			return matches[i].Attempt < matches[j].Attempt
		})
		var ids []string
		for _, m := range matches {
			ids = append(ids, m.String())
		}
		return RunID{}, "", fmt.Errorf("%w: issue #%d matches %d runs (%s); specify run_id", errAmbiguousRun, q.Issue, len(matches), strings.Join(ids, ", "))
	}
	return matches[0], dirs[matches[0]], nil
}

// stallAfter: a run with no exit and no file written for this long is shown as stalled
// (a long silent step, or a process that died without logging its exit).
const stallAfter = 10 * time.Minute

type runStep struct {
	State string `json:"state"`
	Out   string `json:"out"`
}

// runSummary is one card on the board, read from a run's scratch directory.
type runSummary struct {
	RunID         string          `json:"run_id,omitempty"`
	Repo          string          `json:"repo,omitempty"`
	Issue         string          `json:"issue"`
	IssueRef      *IssueRef       `json:"issue_ref,omitempty"`
	Attempt       int             `json:"attempt"`
	Title         string          `json:"title"`
	Steps         []runStep       `json:"steps"`
	Exit          string          `json:"exit,omitempty"`
	Live          string          `json:"live,omitempty"` // the state running now, from next() on the last step
	Stalled       bool            `json:"stalled,omitempty"`
	LastTool      string          `json:"last_tool,omitempty"`
	Cost          float64         `json:"cost_usd"`
	Started       string          `json:"started,omitempty"`
	Ended         string          `json:"ended,omitempty"`
	PR            string          `json:"pr,omitempty"`
	PRHead        string          `json:"pr_head,omitempty"`
	CandidateTree string          `json:"candidate_tree,omitempty"`
	ReviewedTree  string          `json:"reviewed_tree,omitempty"`
	DiffHash      string          `json:"diff_hash,omitempty"`
	Rounds        int             `json:"rounds,omitempty"`
	Feedback      string          `json:"feedback,omitempty"` // first line of the last check/review failure
	Verdict       string          `json:"verdict,omitempty"`  // first line of the reviewer's reasons
	ReviewVerdict string          `json:"review_verdict,omitempty"`
	Reviewers     []ReviewOutcome `json:"reviewers,omitempty"`
	ReviewNits    []ReviewFinding `json:"review_nits,omitempty"`
	Diagnosis     *Diagnosis      `json:"diagnosis,omitempty"` // the auditor's finding on a failed run
}

// firstLine keeps the first line of s, plus the next one when the first is only a heading
// ("review (REVISE):" is followed by the reasons).
func firstLine(s string) string {
	first, rest, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if strings.HasSuffix(strings.TrimSpace(first), ":") {
		next, _, _ := strings.Cut(rest, "\n")
		first += " " + strings.TrimLeft(strings.TrimSpace(next), "- ")
	}
	return oneLine(first, 200)
}

// readRun summarizes the run in dir. ok is false when the directory holds no run.
func readRun(dir string, now time.Time) (rs runSummary, ok bool) {
	evPath := filepath.Join(dir, "events.jsonl")
	fi, evErr := os.Stat(evPath)
	rec, recErr := LoadRunRecord(dir)
	if evErr != nil && recErr != nil {
		return rs, false
	}
	var updated time.Time
	if evErr == nil {
		updated = fi.ModTime()
	} else if rfi, err := os.Stat(filepath.Join(dir, runRecordFile)); err == nil {
		updated = rfi.ModTime()
	}
	issue := filepath.Base(dir)
	if strings.HasPrefix(issue, "attempt-") {
		issue = filepath.Base(filepath.Dir(dir))
	}
	rs = runSummary{Issue: issue, Steps: []runStep{}}
	if recErr == nil && rec != nil {
		rs.RunID = rec.RunID
		rs.Repo = rec.Repo
		if ref := rec.EffectiveIssueRef(); !ref.IsZero() {
			rs.IssueRef = &ref
			if ref.Provider != "github" {
				rs.Issue = ref.DisplayLabel()
			} else {
				rs.Issue = strconv.Itoa(rec.Issue)
			}
		} else {
			rs.Issue = strconv.Itoa(rec.Issue)
		}
		rs.Attempt = rec.Attempt
		rs.CandidateTree = rec.CandidateTree
		rs.ReviewedTree = rec.ReviewedTree
		rs.DiffHash = rec.DiffHash
		rs.PRHead = rec.PRHead
		rs.Rounds = rec.Rounds
		rs.ReviewVerdict = rec.ReviewVerdict
		rs.Reviewers = rec.Reviewers
		rs.ReviewNits = rec.ReviewNits
		if rec.PR != "" {
			rs.PR = rec.PR
		}
	}
	var evReviewers []ReviewOutcome
	var evReviewVerdict string
	var evNits []ReviewFinding
	for _, l := range readLines(evPath, 5000) {
		var e struct {
			State, Out, Exit, Event, URL, T string
			RunID                           string          `json:"run_id"`
			Repo                            string          `json:"repo"`
			Commit                          string          `json:"commit"`
			PRHead                          string          `json:"pr_head"`
			Cost                            float64         `json:"cost_usd"`
			Usage                           float64         `json:"usage"`
			Reviewer                        string          `json:"reviewer"`
			Lens                            string          `json:"lens"`
			Model                           string          `json:"model"`
			Verdict                         string          `json:"verdict"`
			Round                           int             `json:"round"`
			StatsID                         string          `json:"stats_id"`
			Nits                            []ReviewFinding `json:"nits"`
		}
		if json.Unmarshal(l, &e) != nil {
			continue
		}
		if e.T != "" && rs.Started == "" {
			rs.Started = e.T
		}
		if e.RunID != "" && rs.RunID == "" {
			rs.RunID = e.RunID
		}
		if e.Repo != "" && rs.Repo == "" {
			rs.Repo = e.Repo
		}
		cost := e.Cost
		if cost == 0 && e.Usage > 0 {
			cost = e.Usage
		}
		switch {
		case strings.HasPrefix(e.Event, "span_"):
			continue
		case e.Event == "resume":
			rs.Exit, rs.Ended = "", "" // a resumed run continues after its earlier exit
		case e.Event == "review-reviewer":
			evReviewers = append(evReviewers, ReviewOutcome{
				Reviewer: e.Reviewer,
				Lens:     e.Lens,
				Model:    e.Model,
				Verdict:  e.Verdict,
				CostUSD:  e.Cost,
				Round:    e.Round,
				Out:      e.Out,
				StatsID:  e.StatsID,
			})
		case e.Event == "review-nits":
			evNits = append(evNits, e.Nits...)
		case e.Event == "review-panel":
			if e.Verdict != "" {
				evReviewVerdict = e.Verdict
			}
		case e.State != "" && e.Out != "":
			rs.Steps = append(rs.Steps, runStep{e.State, e.Out})
			rs.Cost = cost
		case e.Exit != "":
			rs.Exit, rs.Ended, rs.Cost = e.Exit, e.T, cost
		case e.Event == "pr-opened":
			rs.PR = e.URL
			if e.Commit != "" && rs.PRHead == "" {
				rs.PRHead = e.Commit
			}
		case e.Event == "pushed" || e.Event == "commit" || e.Event == "merged":
			if e.PRHead != "" {
				rs.PRHead = e.PRHead
			} else if e.Commit != "" {
				rs.PRHead = e.Commit
			}
		}
	}
	if len(rs.Reviewers) == 0 && len(evReviewers) > 0 {
		rs.Reviewers = evReviewers
	}
	if rs.ReviewVerdict == "" && evReviewVerdict != "" {
		rs.ReviewVerdict = evReviewVerdict
	}
	if len(rs.ReviewNits) == 0 && len(evNits) > 0 {
		rs.ReviewNits = dedupeAndSortFindings(evNits)
	}
	var c struct {
		Title, Feedback, Verdict string
		Rounds                   int
		ReviewOutcomes           []ReviewOutcome `json:"review_outcomes"`
		ReviewNits               []ReviewFinding `json:"review_nits"`
		ReviewVerdict            string          `json:"review_verdict"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "ctx.json")); err == nil && json.Unmarshal(b, &c) == nil {
		rs.Title, rs.Feedback, rs.Verdict = c.Title, firstLine(c.Feedback), firstLine(c.Verdict)
		if rs.Rounds == 0 && c.Rounds > 0 {
			rs.Rounds = c.Rounds
		}
		if len(rs.Reviewers) == 0 && len(c.ReviewOutcomes) > 0 {
			rs.Reviewers = c.ReviewOutcomes
		}
		if len(rs.ReviewNits) == 0 && len(c.ReviewNits) > 0 {
			rs.ReviewNits = c.ReviewNits
		}
		if rs.ReviewVerdict == "" && c.ReviewVerdict != "" {
			rs.ReviewVerdict = c.ReviewVerdict
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "diagnosis.json")); err == nil {
		var d Diagnosis
		if json.Unmarshal(b, &d) == nil && validDiagnosis(d) {
			rs.Diagnosis = &d
		}
	}
	if rs.Exit != "" {
		return rs, true
	}
	rs.Live = liveState(rs.Steps)
	var st struct {
		LastTool string `json:"last_tool"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "status.json")); err == nil && json.Unmarshal(b, &st) == nil {
		rs.LastTool = st.LastTool
		if fi, err := os.Stat(filepath.Join(dir, "status.json")); err == nil && fi.ModTime().After(updated) {
			updated = fi.ModTime()
		}
	}
	rs.Stalled = now.Sub(updated) > stallAfter
	return rs, true
}

// liveState replays the logged steps through next() to find the state running now.
// status.json cannot say: it keeps the last agent step while check or publish run.
func liveState(steps []runStep) (live string) {
	if len(steps) == 0 {
		return Prepare.String()
	}
	defer func() { // a log from an older table can hold a pair next() no longer knows
		if recover() != nil {
			live = ""
		}
	}()
	byName := map[string]State{}
	for s := State(0); s < numStates; s++ {
		byName[s.String()] = s
	}
	outByName := map[string]Out{}
	for o := Out(0); o < numOuts; o++ {
		outByName[o.String()] = o
	}
	var visits [numStates]int
	var n Next
	for _, st := range steps {
		s, ok1 := byName[st.State]
		o, ok2 := outByName[st.Out]
		if !ok1 || !ok2 {
			return ""
		}
		visits[s]++
		n = next(s, o, visits)
		if o == More {
			visits[s] = 0 // as run() does
		}
	}
	if n.Exit != "" {
		return "" // the exit event is about to be written
	}
	return n.State.String()
}

type telemetrySummary struct {
	Phases        []phaseMetric         `json:"phases"`
	Bounces       bounceCounts          `json:"bounces"`
	FirstPassOK   int                   `json:"first_pass_ok"`
	FirstPassRuns int                   `json:"first_pass_runs"`
	Latency       map[string]latencyAgg `json:"latency,omitempty"`
}

func runTelemetry(eventsPath string) telemetrySummary {
	out := telemetrySummary{
		Phases:  []phaseMetric{},
		Latency: map[string]latencyAgg{},
	}
	if eventsPath == "" {
		return out
	}
	b, err := os.ReadFile(eventsPath)
	if err != nil {
		return out
	}
	ev := parseEventTelemetry(b)
	if len(ev.Phases) > 0 {
		out.Phases = ev.Phases
	}
	out.Bounces = ev.Bounces
	out.FirstPassOK = ev.FirstPassOK
	out.FirstPassRuns = ev.FirstPassRuns
	for k, durs := range ev.Latency {
		agg := computeLatencyAgg(durs)
		if agg.N > 0 {
			out.Latency[k.State+"|"+k.Model] = agg
		}
	}
	return out
}

const (
	maxDiagnosisTitleBytes = 512
	maxDiagnosisCauseBytes = 16 * 1024
	maxDiagnosisFixBytes   = 16 * 1024
	maxDiagnosisBodyBytes  = 64 * 1024
)

func validDiagnosis(d Diagnosis) bool {
	if d.Kind != "bug" && d.Kind != "follow-up" {
		return false
	}
	title := strings.TrimSpace(d.Title)
	if title == "" || len(d.Title) > maxDiagnosisTitleBytes {
		return false
	}
	if len(d.Cause) > maxDiagnosisCauseBytes || len(d.Fix) > maxDiagnosisFixBytes || len(d.Body) > maxDiagnosisBodyBytes {
		return false
	}
	return true
}

func readRunStats(statsPath, runIDStr, repo string, issue int) []Stats {
	out := []Stats{}
	if statsPath == "" {
		return out
	}
	if runIDStr != "" {
		if id, err := ParseRunID(runIDStr); err == nil {
			if repo == "" {
				repo = id.Repo
			}
			if issue == 0 {
				issue = id.Issue
			}
		}
	}
	b, err := os.ReadFile(statsPath)
	if err != nil {
		return out
	}
	canonRepo := ""
	cleanRepo := ""
	if repo != "" {
		canonRepo = canonicalMainRepo(repo)
		cleanRepo = filepath.Clean(repo)
	}
	for _, st := range parseStatsLines(b) {
		if runIDStr != "" && st.RunID != "" {
			if st.RunID == runIDStr {
				out = append(out, st)
			}
			continue
		}
		if st.RunID == "" && issue > 0 && st.Issue == issue {
			if canonRepo == "" || canonicalMainRepo(st.Repo) == canonRepo || filepath.Clean(st.Repo) == cleanRepo {
				out = append(out, st)
			}
		}
	}
	return out
}

func statePayloadWithStats(iss, scratch, events, runIDStr, statsPath, repo string, issue int) map[string]any {
	var status json.RawMessage
	if b, err := os.ReadFile(filepath.Join(scratch, "status.json")); err == nil && json.Valid(b) {
		status = b
	}
	if issue <= 0 && iss != "" {
		if n, err := strconv.Atoi(iss); err == nil && n > 0 {
			issue = n
		}
	}
	tel := runTelemetry(events)
	return map[string]any{
		"run_id":          runIDStr,
		"issue":           iss,
		"status":          status,
		"events":          readLines(events, 500),
		"stats":           readRunStats(statsPath, runIDStr, repo, issue),
		"phases":          tel.Phases,
		"bounces":         tel.Bounces,
		"first_pass_ok":   tel.FirstPassOK,
		"first_pass_runs": tel.FirstPassRuns,
		"latency":         tel.Latency,
	}
}

func statePayload(iss, scratch, events, runIDStr string) map[string]any {
	return statePayloadWithStats(iss, scratch, events, runIDStr, statsFile(), "", 0)
}

// serve shows a run live: GET / the page, /api/graph the transitions, /api/state the run so far.
// It reads files only (status.json, events, stats), so it can also replay a finished run.
// With no issue it follows the newest run under SM_SCRATCH_ROOT (default ~/.local/state/agent-sm).
// The page can list issues and start runs from any selected local Git repository (localhost,
// token-protected, up to `concurrency` runs at once, each in its own worktree).
func serve(rootCtx context.Context, baseProfile Profile, sb SandboxConfig, issue, addr, repo string) error {
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	root := scratchRoot()
	sweepSandboxTmp()
	tlsCert, tlsKey := os.Getenv("SM_SERVE_TLS_CERT"), os.Getenv("SM_SERVE_TLS_KEY")
	if (tlsCert == "") != (tlsKey == "") {
		return fmt.Errorf("both SM_SERVE_TLS_CERT and SM_SERVE_TLS_KEY are required")
	}
	tlsEnabled := tlsCert != "" && tlsKey != ""
	if err := validateServeAddr(addr, tlsEnabled); err != nil {
		return err
	}
	statsPath, _ := filepath.Abs(statsFile())
	token, err := newServeSecret()
	if err != nil {
		return err
	}
	sessionToken, err := newServeSecret()
	if err != nil {
		return err
	}
	auth := serveAuth{token: token, session: sessionToken}
	tokenPath, err := writeServeToken(root, token)
	if err != nil {
		return err
	}
	defer os.Remove(tokenPath)

	defaultRepo := ""
	if repo != "" {
		defaultRepo, _ = filepath.Abs(repo)
	}
	allowedRoots := configuredRoots(baseProfile, defaultRepo)
	if defaultRepo != "" {
		if canonical, err := canonicalRepo(defaultRepo); err == nil {
			allowedRoots = normalizeRoots(append(allowedRoots, canonical))
		}
	}
	self, _ := os.Executable()
	self = strings.TrimSuffix(self, " (deleted)") // a rebuild replaces the file under a running server; the path still points at the new binary
	if v := os.Getenv("SM_SELF"); v != "" {       // test hook: a stand-in for the agent-sm binary
		self = v
	}
	runners := map[string]*Runner{}
	var runnersMu sync.Mutex
	slots := newSlots(baseProfile.Concurrency) // jobs running at once, across all repositories
	runnerFor := func(path string) (*Runner, error) {
		if path == "" {
			path = defaultRepo
		}
		if path == "" {
			return nil, fmt.Errorf("repository path is required")
		}
		canonical, err := allowedRepo(path, allowedRoots)
		if err != nil {
			return nil, err
		}
		if baseProfile.Management.Mode == "service" && canonical != defaultRepo {
			return nil, fmt.Errorf("repository selection is unavailable with service management; use the configured repository")
		}
		runnersMu.Lock()
		defer runnersMu.Unlock()
		if r := runners[canonical]; r != nil {
			return r, nil
		}
		r := &Runner{repo: canonical, self: self, stats: statsPath, profile: baseProfile, sandbox: sb, root: rootCtx, slots: slots}
		runners[canonical] = r
		return r, nil
	}

	parseRunQuery := func(r *http.Request) RunQuery {
		q := RunQuery{
			RunID: r.URL.Query().Get("run_id"),
			Repo:  r.URL.Query().Get("repo"),
		}
		if n, err := strconv.Atoi(r.URL.Query().Get("issue")); err == nil && n > 0 {
			q.Issue = n
		}
		if aStr := r.URL.Query().Get("attempt"); aStr != "" {
			if a, err := strconv.Atoi(aStr); err == nil && a >= 0 {
				q.Attempt = &a
			}
		}
		return q
	}
	resolveHTTP := func(w http.ResponseWriter, r *http.Request) (RunID, string, bool) {
		id, dir, err := lookupRun(root, parseRunQuery(r))
		if err != nil {
			if errors.Is(err, errAmbiguousRun) {
				http.Error(w, err.Error(), http.StatusConflict)
			} else if errors.Is(err, fs.ErrNotExist) {
				http.Error(w, "no such run", http.StatusNotFound)
			} else {
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return RunID{}, "", false
		}
		return id, dir, true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", indexHandler(defaultRepo, baseProfile.Provider, sessionToken, tlsEnabled))
	registerRunAPI(mux, root, newRunsCache(), baseProfile, allowedRoots, runnerFor, auth.valid)
	registerPromptAPI(mux, root, baseProfile, auth.valid)
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		scratch, iss := os.Getenv("SM_SCRATCH"), issue
		events := os.Getenv("SM_EVENTS")
		var runIDStr, runRepo string
		var runIssue int
		if r.URL.Query().Get("run_id") != "" || r.URL.Query().Get("issue") != "" {
			id, dir, ok := resolveHTTP(w, r)
			if !ok {
				return
			}
			scratch, events = dir, ""
			iss = strconv.Itoa(id.Issue)
			runIDStr = id.String()
			runRepo = id.Repo
			runIssue = id.Issue
		}
		if scratch == "" && iss != "" {
			if n, err := strconv.Atoi(iss); err == nil && n > 0 {
				if id, dir, err := lookupRun(root, RunQuery{Issue: n}); err == nil {
					scratch = dir
					runIDStr = id.String()
					runRepo = id.Repo
					runIssue = id.Issue
				} else {
					scratch = filepath.Join(root, iss)
					runIssue = n
				}
			}
		}
		if scratch == "" {
			var id RunID
			id, scratch = latestRun(root)
			if id.Issue > 0 {
				iss = strconv.Itoa(id.Issue)
				runIDStr = id.String()
				runRepo = id.Repo
				runIssue = id.Issue
			}
		}
		if events == "" && scratch != "" {
			events = filepath.Join(scratch, "events.jsonl")
		}
		if runRepo == "" && scratch != "" {
			if rec, err := LoadRunRecord(scratch); err == nil && rec != nil {
				runRepo = rec.Repo
				if runIssue == 0 {
					runIssue = rec.Issue
				}
			}
		}
		writeJSON(w, http.StatusOK, statePayloadWithStats(iss, scratch, events, runIDStr, statsPath, runRepo, runIssue))
	})

	// Starting and stopping runs use a selected local repository and the page's token.
	var (
		issuesMu    sync.Mutex
		issuesCache = map[string]struct {
			data string
			at   time.Time
		}{}
	)
	mux.HandleFunc("/api/queue", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("repo")
		if path == "" && defaultRepo == "" {
			writeJSON(w, http.StatusOK, map[string]any{"can_run": false})
			return
		}
		run, err := runnerFor(path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		profile, err := queuedProfile(runRequest{Repo: run.repo, Language: r.URL.Query().Get("language"), Provider: r.URL.Query().Get("provider")}, baseProfile)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, queueSnapshot(run, profile))
	})
	mux.HandleFunc("/api/issues", func(w http.ResponseWriter, r *http.Request) {
		run, err := runnerFor(r.URL.Query().Get("repo"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		issuesMu.Lock()
		defer issuesMu.Unlock()
		cached := issuesCache[run.repo]
		if r.URL.Query().Get("refresh") != "" || time.Since(cached.at) > 30*time.Second {
			// The REST list, not `gh issue list`: it carries the sub-issue and blocked-by counts.
			out, err := shWithProfile(baseProfile, r.Context(), run.repo, "gh", "api", "repos/{owner}/{repo}/issues?state=open&per_page=100", "--jq",
				`[.[] | select(.pull_request | not) | {number, title, updatedAt: .updated_at, labels: [.labels[] | {name, color}], subs: (.sub_issues_summary.total // 0), subsDone: (.sub_issues_summary.completed // 0), blocked: (.issue_dependencies_summary.blocked_by // 0)}]`)
			if err != nil {
				http.Error(w, "listing issues failed: "+tail(out, 300), http.StatusBadGateway)
				return
			}
			var issues []map[string]any
			if json.Unmarshal([]byte(out), &issues) == nil {
				prs := issuePRs(r.Context(), baseProfile, run.repo)
				for _, i := range issues {
					if n, ok := i["number"].(float64); ok && prs[int(n)].URL != "" {
						i["pr"] = prs[int(n)]
					}
				}
				if b, err := json.Marshal(issues); err == nil {
					out = string(b)
				}
			}
			cached = struct {
				data string
				at   time.Time
			}{data: out, at: time.Now()}
			issuesCache[run.repo] = cached
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(cached.data))
	})
	authed := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !auth.valid(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return false
		}
		return true
	}
	folderRoutes(mux, authed, allowedRoots...)
	ctx, cancel := context.WithCancel(rootCtx)
	defer cancel()
	var management *manager
	if defaultRepo != "" && baseProfile.Management.Mode == "service" {
		var err error
		management, err = newManager(ctx, defaultRepo, baseProfile)
		if err != nil {
			return err
		}
		go management.watch(ctx)
	}
	managementRoutes(mux, management, authed, auth.valid)
	var linearAdapter TrackerAdapter
	if baseProfile.Linear.Mode == "intake" || baseProfile.Linear.APIBase != "" {
		linearAdapter = newLinearTrackerAdapter(baseProfile.Linear, os.Getenv("LINEAR_API_KEY"), nil)
	}
	intakeStore := newIntakeStore("", baseProfile, linearAdapter, nil)
	captureRoutes(mux, intakeStore, authed, auth.valid)
	mux.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		var req runRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		decoder.DisallowUnknownFields()
		totalIssues := 0
		if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		totalIssues = len(req.Issues) + len(req.IssueRefs)
		if totalIssues == 0 || totalIssues > 20 ||
			(req.Publish != "" && req.Publish != levelPR) || req.Concurrency < 0 || req.Concurrency > maxConcurrency || (req.Budget != "" && !budgetRe.MatchString(req.Budget)) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		issueNums := make([]int, 0, totalIssues)
		for _, n := range req.Issues {
			if n <= 0 {
				http.Error(w, "bad issue number", http.StatusBadRequest)
				return
			}
			issueNums = append(issueNums, n)
		}
		for _, raw := range req.IssueRefs {
			ref, rerr := ParseIssueRef(raw)
			if rerr != nil {
				http.Error(w, "bad issue_ref: "+rerr.Error(), http.StatusBadRequest)
				return
			}
			n, ok := ref.GitHubNumber()
			if !ok {
				http.Error(w, "only github issue_refs are supported on /api/run", http.StatusBadRequest)
				return
			}
			issueNums = append(issueNums, n)
		}
		run, err := runnerFor(req.Repo)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.Repo = run.repo
		profile, err := queuedProfile(req, baseProfile)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var jobs []Job
		notes := []string{}
		seen := map[int]bool{}
		for _, n := range issueNums {
			// An issue with sub-issues is replaced by the sub-issues that can run now.
			list, why := expand(r.Context(), profile, run.repo, n)
			notes = append(notes, why...)
			for _, i := range list {
				if !seen[i] {
					seen[i] = true
					jobs = append(jobs, Job{Issue: i, IssueRef: GitHubIssueRef(i), Repo: run.repo, Publish: req.Publish, Budget: req.Budget,
						Models: req.Models, Provider: profile.Provider, Profile: &profile})
				}
			}
		}
		if req.Concurrency > 0 && run.slots != nil { // the page's choice applies to the whole server
			run.slots.resize(req.Concurrency)
		}
		run.Enqueue(jobs)
		snap := queueSnapshot(run, profile)
		snap["notes"] = notes
		writeJSON(w, http.StatusOK, snap)
	})
	mux.HandleFunc("/api/revise", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			RunID            string            `json:"run_id,omitempty"`
			Repo             string            `json:"repo,omitempty"`
			Issue            int               `json:"issue,omitempty"`
			PR               string            `json:"pr,omitempty"`
			Worktree         string            `json:"worktree,omitempty"`
			Note             string            `json:"note"`
			AllowScopeChange bool              `json:"allow_scope_change,omitempty"`
			Publish          string            `json:"publish,omitempty"`
			Budget           string            `json:"budget,omitempty"`
			Models           map[string]string `json:"models,omitempty"`
			Provider         string            `json:"provider,omitempty"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF ||
			strings.TrimSpace(req.Note) == "" ||
			(req.Publish != "" && req.Publish != levelPR) ||
			(req.Budget != "" && !budgetRe.MatchString(req.Budget)) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		loc, err := locateRun(LocateRunQuery{
			ScratchRoot: root,
			RunID:       req.RunID,
			Repo:        req.Repo,
			Issue:       req.Issue,
			PR:          req.PR,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if rs, _ := readRun(loc.ScratchDir, time.Now()); rs.Exit == "" && !rs.Stalled {
			http.Error(w, "run is still going; stop it first", http.StatusConflict)
			return
		}
		repoPath := req.Repo
		if repoPath == "" {
			repoPath = loc.Record.Repo
		}
		run, err := runnerFor(repoPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		profile, err := queuedProfile(runRequest{
			Repo:     run.repo,
			Publish:  req.Publish,
			Budget:   req.Budget,
			Models:   req.Models,
			Provider: req.Provider,
		}, baseProfile)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		run.Enqueue([]Job{{
			RunID:            loc.ID,
			Attempt:          loc.ID.Attempt,
			Issue:            loc.ID.Issue,
			Repo:             run.repo,
			Publish:          req.Publish,
			Budget:           req.Budget,
			Models:           req.Models,
			Provider:         profile.Provider,
			Profile:          &profile,
			Worktree:         req.Worktree,
			Branch:           loc.Record.Branch,
			Base:             loc.Record.Base,
			IsRevision:       true,
			RevisionNote:     strings.TrimSpace(req.Note),
			AllowScopeChange: req.AllowScopeChange,
			PR:               req.PR,
		}})
		snap := queueSnapshot(run, profile)
		snap["run_id"] = loc.ID.String()
		writeJSON(w, http.StatusOK, snap)
	})
	mux.HandleFunc("/api/dismiss", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		id, d, ok := resolveHTTP(w, r)
		if !ok {
			return
		}
		if rs, _ := readRun(d, time.Now()); rs.Exit == "" && !rs.Stalled {
			http.Error(w, "run is still going; stop it first", http.StatusConflict)
			return
		}
		if err := dismissRun(root, id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	// diagnose runs the auditor on a finished, failed run; the request lasts as long as that session.
	mux.HandleFunc("/api/diagnose", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		id, d, ok := resolveHTTP(w, r)
		if !ok {
			return
		}
		rs, _ := readRun(d, time.Now())
		if rs.Exit == "" && !rs.Stalled || rs.Exit == string(Ready) || rs.Exit == string(SplitExit) {
			http.Error(w, "only a finished, failed run can be diagnosed", http.StatusConflict)
			return
		}
		repoPath := r.URL.Query().Get("repo")
		if repoPath == "" && id.Repo != "" {
			repoPath = id.Repo
		}
		run, err := runnerFor(repoPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		exit := rs.Exit
		if exit == "" {
			exit = "stalled"
		}
		// Inherit saved run profile when present, otherwise rebuild from runProvider.
		profile, perr := loadRunProfile(d)
		if perr != nil {
			profile, perr = queuedProfile(runRequest{Repo: run.repo, Provider: runProvider(d)}, baseProfile)
		}
		if perr != nil {
			http.Error(w, perr.Error(), http.StatusBadRequest)
			return
		}
		if err := sandboxPreflight(sb); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		diagCtx, cancel := context.WithCancel(rootCtx)
		stop := context.AfterFunc(r.Context(), cancel)
		defer func() { stop(); cancel() }()
		diag, err := diagnoseRun(diagCtx, d, run.repo, exit, profile)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, diag)
	})
	// diagnosis-issue files a run's diagnosis as a bug or follow-up issue, once.
	mux.HandleFunc("/api/diagnosis-issue", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		if baseProfile.Management.Mode == "service" { // service mode creates tracker issues only through its journal
			http.Error(w, "service management files issues itself", http.StatusConflict)
			return
		}
		id, d, ok := resolveHTTP(w, r)
		if !ok {
			return
		}
		repoPath := r.URL.Query().Get("repo")
		if repoPath == "" && id.Repo != "" {
			repoPath = id.Repo
		}
		run, err := runnerFor(repoPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		url, err := fileDiagnosis(r.Context(), baseProfile, d, run.repo, id.Issue)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"url": url})
	})
	mux.HandleFunc("/api/stop", func(w http.ResponseWriter, r *http.Request) {
		if authed(w, r) {
			run, err := runnerFor(r.URL.Query().Get("repo"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			run.Stop()
			profile, err := queuedProfile(runRequest{Repo: run.repo, Language: r.URL.Query().Get("language"), Provider: r.URL.Query().Get("provider")}, baseProfile)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, queueSnapshot(run, profile))
		}
	})

	// Only the page on this exact host may use the API: a foreign Host header (DNS rebinding),
	// a cross-site or non-http Origin, a non-loopback peer in local mode and any unauthenticated
	// /api/* request are refused.
	guard := serveHandler(mux, addr, tlsEnabled, auth.valid)

	what := "issue " + issue
	if issue == "" {
		what = "the newest run under " + root
	}
	mode := "can select local repos and start runs from the page"
	scheme := "http"
	if tlsEnabled {
		scheme = "https"
	}
	fmt.Fprintf(os.Stderr, "agent-sm: %s://%s  (showing %s; %s; stats %s; api token file %s)\n", scheme, addr, what, mode, statsPath, tokenPath)
	server := &http.Server{Addr: addr, Handler: guard, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		runnersMu.Lock()
		for _, r := range runners { // SIGINT: children run in their own process groups, so end them here
			r.Stop()
		}
		runnersMu.Unlock()
		stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		server.Shutdown(stopCtx)
	}()
	defer cancel()
	if tlsEnabled {
		return server.ListenAndServeTLS(tlsCert, tlsKey)
	}
	return server.ListenAndServe()
}

type runRequest struct {
	Issues      []int             `json:"issues"`
	IssueRefs   []string          `json:"issue_refs,omitempty"`
	Repo        string            `json:"repo,omitempty"`
	Language    string            `json:"language,omitempty"`
	Publish     string            `json:"publish"`
	Transcripts *bool             `json:"transcripts,omitempty"`
	Budget      string            `json:"budget"`
	Models      map[string]string `json:"models"`
	Provider    string            `json:"provider"`
	Concurrency int               `json:"concurrency,omitempty"`
}

func queueSnapshot(r *Runner, p Profile) map[string]any {
	snap := r.Snapshot()
	snap["provider"], snap["models"] = p.Provider, agentModelsFor(p)
	snap["model_options"], snap["providers"] = modelOptions(), installedProviders()
	snap["transcripts"] = p.Transcripts
	snap["session_limit"], snap["usage_unit"] = p.SessionLimit, p.unit()
	snap["run_limit"], snap["min_session_limit"] = p.RunLimit, 0.01
	return snap
}

func queuedProfile(req runRequest, base Profile) (Profile, error) {
	p := base
	if req.Language == "" && autoSettings {
		req.Language = "auto" // the server's own profile was detected from its cwd, not from this repo
	}
	if req.Language == "auto" || (req.Language != "" && req.Language != "server") {
		var language Profile
		var err error
		if req.Language == "auto" {
			language, err = autoLanguageProfile(req.Repo)
		} else {
			language, err = languageProfile(req.Language)
		}
		if err != nil {
			return Profile{}, err
		}
		p.Checks, p.TestReports, p.Format, p.Commands = language.Checks, language.TestReports, language.Format, language.Commands
		p.Legacy = language.Legacy
	}
	if req.Provider != "" && req.Provider != "pi" {
		return Profile{}, fmt.Errorf("provider must be pi")
	}
	b, err := json.Marshal(p)
	if err != nil {
		return Profile{}, err
	}
	var resolved Profile
	if err := json.Unmarshal(b, &resolved); err != nil {
		return resolved, err
	}
	if resolved.Models == nil {
		resolved.Models = map[string]string{}
	}
	if req.Transcripts != nil {
		resolved.Transcripts = *req.Transcripts
	}
	if req.Budget != "" {
		resolved.SessionLimit, err = strconv.ParseFloat(req.Budget, 64)
		if err != nil {
			return resolved, fmt.Errorf("invalid session limit")
		}
	}
	for state, model := range req.Models {
		resolved.Models[state] = model
	}
	return resolved, resolved.validate()
}
