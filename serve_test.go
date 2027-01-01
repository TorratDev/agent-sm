package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func loopbackRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = "127.0.0.1:45678"
	return req
}

func TestServeAuthTokenFileAndSessionCookie(t *testing.T) {
	if !tokenEqual("same-token", "same-token") || tokenEqual("same-token", "other-token") || tokenEqual("", "") || tokenEqual("token", "") {
		t.Fatal("constant-time token comparison has wrong semantics")
	}
	root := realTempDir(t)
	token, err := newServeSecret()
	if err != nil || len(token) != 64 {
		t.Fatalf("newServeSecret = %q, %v", token, err)
	}
	path, err := writeServeToken(root, token)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != serveTokenFileName {
		t.Fatalf("token file path = %s", path)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %v, %v; want 0600", st, err)
		}
	}
	if got, err := readServeToken(root); err != nil || got != token {
		t.Fatalf("readServeToken = %q, %v", got, err)
	}

	auth := serveAuth{token: token, session: "browser-session"}
	ok := func(r *http.Request) bool { return auth.valid(r) }
	mux := http.NewServeMux()
	mux.HandleFunc("/", indexHandler("/repo", "pi", auth.session, false))
	mux.HandleFunc("/api/graph", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("graph")) })
	mux.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ran")) })
	h := serveHandler(mux, "127.0.0.1:8787", false, ok)

	page := httptest.NewRecorder()
	h.ServeHTTP(page, loopbackRequest("GET", "http://127.0.0.1:8787/", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("page = %d %s", page.Code, page.Body)
	}
	if bytes.Contains(page.Body.Bytes(), []byte(token)) || bytes.Contains(page.Body.Bytes(), []byte("__TOKEN__")) {
		t.Fatal("page embedded the API token")
	}
	cookies := page.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName || cookies[0].Value != auth.session || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("browser session cookie = %+v", cookies)
	}
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
	} {
		if got := page.Header().Get(name); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// Every /api/* read and write requires either the CLI token or the browser session.
	for _, tc := range []struct {
		name, method, path, token, cookie string
		want                              int
	}{
		{"read without auth", "GET", "/api/graph", "", "", http.StatusForbidden},
		{"read with header", "GET", "/api/graph", token, "", http.StatusOK},
		{"read with cookie", "GET", "/api/graph", "", auth.session, http.StatusOK},
		{"read with wrong token", "GET", "/api/graph", "wrong", "", http.StatusForbidden},
		{"write without auth", "POST", "/api/run", "", "", http.StatusForbidden},
		{"write with header", "POST", "/api/run", token, "", http.StatusOK},
		{"write with cookie", "POST", "/api/run", "", auth.session, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := loopbackRequest(tc.method, "http://127.0.0.1:8787"+tc.path, strings.NewReader(`{}`))
			if tc.token != "" {
				req.Header.Set(apiTokenHeader, tc.token)
			}
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tc.cookie})
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.want, w.Body)
			}
		})
	}
}

func TestServeLoopbackOriginAndBindPolicy(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8787": true, "localhost:8787": true, "[::1]:8787": true,
		":8787": false, "0.0.0.0:8787": false, "192.168.1.20:8787": false,
	} {
		if got := validateServeAddr(addr, false) == nil; got != want {
			t.Errorf("validateServeAddr(%q, false) allowed = %v, want %v", addr, got, want)
		}
	}
	if err := validateServeAddr("192.168.1.20:8787", true); err != nil {
		t.Errorf("TLS non-loopback bind rejected: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", indexHandler("", "pi", "sess", false))
	mux.HandleFunc("/api/graph", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	auth := serveAuth{token: "tok", session: "sess"}
	h := serveHandler(mux, "127.0.0.1:8787", false, auth.valid)

	do := func(method, target, remote, host, origin, token string) int {
		req := httptest.NewRequest(method, target, nil)
		req.RemoteAddr = remote
		if host != "" {
			req.Host = host
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.Header.Set(apiTokenHeader, token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if code := do("GET", "http://127.0.0.1:8787/api/graph", "192.168.1.5:9999", "127.0.0.1:8787", "", "tok"); code != http.StatusForbidden {
		t.Errorf("non-loopback RemoteAddr accepted: %d", code)
	}
	if code := do("GET", "http://127.0.0.1:8787/api/graph", "[::1]:9999", "", "", "tok"); code != http.StatusOK {
		t.Errorf("loopback IPv6 RemoteAddr rejected: %d", code)
	}
	if code := do("GET", "http://127.0.0.1:8787/api/graph", "127.0.0.1:9999", "evil.test", "", "tok"); code != http.StatusForbidden {
		t.Errorf("foreign Host accepted: %d", code)
	}
	for origin, want := range map[string]int{
		"http://127.0.0.1:8787":  http.StatusOK,
		"http://localhost:8787":  http.StatusOK,
		"https://127.0.0.1:8787": http.StatusForbidden,
		"http://evil.test:8787":  http.StatusForbidden,
		"http://127.0.0.1:9999":  http.StatusForbidden,
		"null":                   http.StatusForbidden,
	} {
		if code := do("GET", "http://127.0.0.1:8787/api/graph", "127.0.0.1:9999", "", origin, "tok"); code != want {
			t.Errorf("Origin %q status = %d, want %d", origin, code, want)
		}
	}
}

func TestManagementReadRouteRequiresAuth(t *testing.T) {
	mux := http.NewServeMux()
	auth := serveAuth{token: "tok", session: "sess"}
	writeAuth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !auth.valid(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return false
		}
		return true
	}
	managementRoutes(mux, nil, writeAuth, auth.valid)
	for _, tc := range []struct {
		token string
		want  int
	}{{"", http.StatusForbidden}, {"wrong", http.StatusForbidden}, {"tok", http.StatusOK}} {
		req := httptest.NewRequest("GET", "/api/management", nil)
		if tc.token != "" {
			req.Header.Set(apiTokenHeader, tc.token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("GET /api/management token=%q status = %d, want %d", tc.token, w.Code, tc.want)
		}
	}
	req := httptest.NewRequest("GET", "/api/management", nil)
	req.Header.Set(apiTokenHeader, "tok")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var body map[string]bool
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["enabled"] {
		t.Fatalf("management read body = %s", w.Body)
	}
}

func TestFolderRoutesConfineAllowedRootsAndSymlinks(t *testing.T) {
	root, outside := realTempDir(t), realTempDir(t)
	t.Setenv("SM_ALLOWED_ROOTS", root)
	inside := filepath.Join(root, "inside")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	secretDir := filepath.Join(outside, "secret-dir")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	folderRoutes(mux, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.Header.Get(apiTokenHeader) != "secret" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return false
		}
		return true
	})
	request := func(path string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"path": path})
		req := httptest.NewRequest("POST", "/api/folders", strings.NewReader(string(body)))
		req.Header.Set(apiTokenHeader, "secret")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	if w := request(root); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "inside") {
		t.Fatalf("allowed root rejected: %d %s", w.Code, w.Body)
	}
	if w := request(outside); w.Code == http.StatusOK || strings.Contains(w.Body.String(), "secret-dir") {
		t.Fatalf("outside root listed: %d %s", w.Code, w.Body)
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err == nil {
		if w := request(link); w.Code == http.StatusOK || strings.Contains(w.Body.String(), "secret-dir") {
			t.Fatalf("symlink escape listed: %d %s", w.Code, w.Body)
		}
	} else {
		t.Logf("symlink escape test skipped: %v", err)
	}
}

func TestAllowedRepoRejectsOutsideAndSymlinkEscape(t *testing.T) {
	root, outside := realTempDir(t), realTempDir(t)
	insideRepo := filepath.Join(root, "repo")
	outsideRepo := filepath.Join(outside, "repo")
	testGit(t, root, "init", "-q", "-b", "main", insideRepo)
	testGit(t, outside, "init", "-q", "-b", "main", outsideRepo)
	roots := normalizeRoots([]string{root})
	if got, err := allowedRepo(insideRepo, roots); err != nil || got != insideRepo {
		t.Fatalf("allowed repo = %q, %v", got, err)
	}
	if _, err := allowedRepo(outsideRepo, roots); err == nil {
		t.Fatal("outside repository accepted")
	}
	link := filepath.Join(root, "escape-repo")
	if err := os.Symlink(outsideRepo, link); err == nil {
		if _, err := allowedRepo(link, roots); err == nil {
			t.Fatal("symlink to outside repository accepted")
		}
	} else {
		t.Logf("symlink repository test skipped: %v", err)
	}
}

func TestRolePromptProbePythonRequiresLegacy(t *testing.T) {
	p := defaultProfile("pi")
	t.Setenv("SM_PROBE_PYTHON", "/custom/probe/python")
	if got := probePython(p); got != defaultProbePython {
		t.Fatalf("non-legacy probePython = %q", got)
	}
	if tree, err := compilePrompt(PromptInput{State: Execute, Step: steps[Execute], Profile: p}); err != nil || strings.Contains(tree.System, "/custom/probe/python") {
		t.Fatalf("non-legacy role prompt used SM_PROBE_PYTHON or errored: %v", err)
	}
	p.Legacy = true
	if got := probePython(p); got != "/custom/probe/python" {
		t.Fatalf("legacy probePython = %q", got)
	}
	if tree, err := compilePrompt(PromptInput{State: Execute, Step: steps[Execute], Profile: p}); err != nil || !strings.Contains(tree.System, "/custom/probe/python") {
		t.Fatalf("legacy role prompt did not substitute SM_PROBE_PYTHON or errored: %v", err)
	}
}

func TestIndexHTMLHardening(t *testing.T) {
	page := string(indexHTML)
	for _, forbidden := range []string{"fonts.googleapis.com", "fonts.gstatic.com", "const TOKEN", "__TOKEN__", "javascript:", "STATE?.", "AUTH ?"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("index.html still contains %q", forbidden)
		}
	}
	for _, want := range []string{"&#39;", "safeURL", "https:\\/\\/", "esc(b.out)", "esc(e.visit)", "data-run-id", "distill:", "distilled:", "SSE_HEALTHY", "If-Match", `data-art="prompt"`, `data-art="replay"`, `data-art="session"`} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html missing hardening/feature %q", want)
		}
	}
}

func TestServeRemoteTLSHostAndOriginPolicy(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/graph", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	auth := serveAuth{token: "tok", session: "sess"}
	do := func(h http.Handler, host, origin string) int {
		req := httptest.NewRequest(http.MethodGet, "https://example.invalid/api/graph", nil)
		req.RemoteAddr = "203.0.113.5:5555"
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set(apiTokenHeader, "tok")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	// Explicit non-loopback bind host + TLS.
	t.Setenv("SM_SERVE_ALLOWED_HOSTS", "")
	h := serveHandler(mux, "192.168.1.20:8443", true, auth.valid)
	if code := do(h, "192.168.1.20:8443", "https://192.168.1.20:8443"); code != http.StatusOK {
		t.Errorf("explicit bind TLS host rejected: %d", code)
	}
	if code := do(h, "evil.test:8443", ""); code != http.StatusForbidden {
		t.Errorf("foreign host accepted on explicit bind: %d", code)
	}

	// SM_SERVE_ALLOWED_HOSTS with and without explicit port.
	t.Setenv("SM_SERVE_ALLOWED_HOSTS", "sm.example.com, 10.0.0.2:9443")
	h = serveHandler(mux, "0.0.0.0:8443", true, auth.valid)
	if code := do(h, "sm.example.com:8443", "https://sm.example.com:8443"); code != http.StatusOK {
		t.Errorf("allowed host without port rejected: %d", code)
	}
	if code := do(h, "10.0.0.2:9443", "https://10.0.0.2:9443"); code != http.StatusOK {
		t.Errorf("allowed host with port rejected: %d", code)
	}
	if code := do(h, "other.example.com:8443", ""); code != http.StatusForbidden {
		t.Errorf("unlisted host accepted with SM_SERVE_ALLOWED_HOSTS: %d", code)
	}

	// Wildcard bind + TLS + no SM_SERVE_ALLOWED_HOSTS enforces listen port and same-origin.
	t.Setenv("SM_SERVE_ALLOWED_HOSTS", "")
	h = serveHandler(mux, "0.0.0.0:8443", true, auth.valid)
	if code := do(h, "remote.local:8443", "https://remote.local:8443"); code != http.StatusOK {
		t.Errorf("wildcard TLS matching port & same-origin rejected: %d", code)
	}
	if code := do(h, "remote.local:8443", "https://other.local:8443"); code != http.StatusForbidden {
		t.Errorf("wildcard TLS cross-origin accepted: %d", code)
	}
	if code := do(h, "remote.local:8443", "http://remote.local:8443"); code != http.StatusForbidden {
		t.Errorf("wildcard TLS http origin accepted: %d", code)
	}
	if code := do(h, "remote.local:9999", ""); code != http.StatusForbidden {
		t.Errorf("wildcard TLS wrong port accepted: %d", code)
	}
}

func TestAutoProfileFieldGuideEnv(t *testing.T) {
	dir := t.TempDir()
	fg := t.TempDir()
	t.Setenv("SM_FIELD_GUIDE_DIR", fg)
	p, err := autoProfile(dir)
	if err != nil {
		t.Fatalf("autoProfile failed: %v", err)
	}
	if p.FieldGuideDir != fg {
		t.Fatalf("autoProfile FieldGuideDir = %q, want %q", p.FieldGuideDir, fg)
	}
	t.Setenv("SM_FIELD_GUIDE_DIR", "   ")
	if _, err := autoProfile(dir); err == nil {
		t.Fatal("expected error for blank SM_FIELD_GUIDE_DIR")
	}
}

func TestReadRunValidatesDiagnosisAndMtime(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(`{"exit":"gave-up","t":"2026-01-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Invalid kind rejected.
	if err := os.WriteFile(filepath.Join(dir, "diagnosis.json"), []byte(`{"kind":"other","title":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if rs, ok := readRun(dir, time.Now()); !ok || rs.Diagnosis != nil {
		t.Fatalf("invalid kind diagnosis accepted: %+v", rs.Diagnosis)
	}
	// Oversized title rejected.
	bigTitle := strings.Repeat("a", maxDiagnosisTitleBytes+1)
	b, _ := json.Marshal(Diagnosis{Kind: "bug", Title: bigTitle})
	if err := os.WriteFile(filepath.Join(dir, "diagnosis.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if rs, ok := readRun(dir, time.Now()); !ok || rs.Diagnosis != nil {
		t.Fatalf("oversized title diagnosis accepted: %+v", rs.Diagnosis)
	}
	// Valid diagnosis accepted and reflected in runDirMtime.
	validBytes, _ := json.Marshal(Diagnosis{Kind: "bug", Title: "Nil pointer", Cause: "missing check", Fix: "guard nil", Body: "details"})
	diagPath := filepath.Join(dir, "diagnosis.json")
	if err := os.WriteFile(diagPath, validBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(diagPath, future, future); err != nil {
		t.Fatal(err)
	}
	if mt := runDirMtime(dir); mt != future.UnixNano() {
		t.Fatalf("runDirMtime ignored diagnosis.json: got %d want %d", mt, future.UnixNano())
	}
	if rs, ok := readRun(dir, time.Now()); !ok || rs.Diagnosis == nil || rs.Diagnosis.Title != "Nil pointer" {
		t.Fatalf("valid diagnosis missing: %+v", rs.Diagnosis)
	}
}

func TestStatePayloadIncludesFilteredStats(t *testing.T) {
	root := t.TempDir()
	statsPath := filepath.Join(root, "stats.jsonl")
	id := RunID{Repo: "/work/repo-s", Issue: 12, Attempt: 1}
	other := RunID{Repo: "/work/repo-s", Issue: 12, Attempt: 2}
	lines := strings.Join([]string{
		`{"run_id":"` + id.String() + `","repo":"/work/repo-s","issue":12,"state":"plan","cost_usd":0.1}`,
		`{"run_id":"` + other.String() + `","repo":"/work/repo-s","issue":12,"state":"execute","cost_usd":0.9}`,
		`{"repo":"/work/repo-s","issue":12,"state":"review","cost_usd":0.2}`,
		`{"repo":"/work/repo-other","issue":12,"state":"review","cost_usd":0.3}`,
	}, "\n") + "\n"
	if err := os.WriteFile(statsPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := statePayloadWithStats("12", root, "", id.String(), statsPath, id.Repo, id.Issue)
	got, ok := payload["stats"].([]Stats)
	if !ok {
		t.Fatalf("stats missing or wrong type: %#v", payload["stats"])
	}
	if len(got) != 2 || got[0].State != "plan" || got[1].State != "review" {
		t.Fatalf("unexpected filtered stats: %+v", got)
	}
}

func TestRunDirsMultiRepoSameIssue(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	idA := RunID{Repo: "/work/repo-a", Issue: 5, Attempt: 0}
	idB := RunID{Repo: "/work/repo-b", Issue: 5, Attempt: 0}
	idB1 := RunID{Repo: "/work/repo-b", Issue: 5, Attempt: 1}
	for _, id := range []RunID{idA, idB, idB1} {
		dir := runScratchUnder(root, id)
		if err := os.MkdirAll(dir, privateDirMode); err != nil {
			t.Fatal(err)
		}
		if err := SaveRunRecord(dir, &RunRecord{
			SchemaVersion: RunRecordSchemaVersion,
			RunID:         id.String(),
			Repo:          filepath.Clean(id.Repo),
			Issue:         id.Issue,
			Attempt:       id.Attempt,
		}); err != nil {
			t.Fatal(err)
		}
	}
	dirs := runDirs(root)
	if len(dirs) != 3 {
		t.Fatalf("runDirs collapsed multi-repo/attempt runs: got %d (%v)", len(dirs), dirs)
	}
	for _, id := range []RunID{idA, idB, idB1} {
		norm := RunID{Repo: filepath.Clean(id.Repo), Issue: id.Issue, Attempt: id.Attempt}
		if dirs[norm] == "" {
			t.Errorf("missing RunID %+v in runDirs", norm)
		}
	}
}

func TestAPILookupByRunID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	idA := RunID{Repo: filepath.Clean("/work/repo-alpha"), Issue: 5, Attempt: 0}
	idB := RunID{Repo: filepath.Clean("/work/repo-beta"), Issue: 5, Attempt: 0}
	for _, id := range []RunID{idA, idB} {
		dir := runScratchUnder(root, id)
		if err := os.MkdirAll(dir, privateDirMode); err != nil {
			t.Fatal(err)
		}
		if err := SaveRunRecord(dir, &RunRecord{
			SchemaVersion: RunRecordSchemaVersion,
			RunID:         id.String(),
			Repo:          id.Repo,
			Issue:         id.Issue,
			Attempt:       id.Attempt,
			CandidateTree: "tree-" + filepath.Base(id.Repo),
			ReviewedTree:  "tree-" + filepath.Base(id.Repo),
		}); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(`{"exit":"ready","t":"2026-11-20T10:00:00Z"}`+"\n"), 0o600)
	}

	// Ambiguous issue-only lookup must fail instead of picking one repo silently.
	if _, _, err := lookupRun(root, RunQuery{Issue: 5}); !errors.Is(err, errAmbiguousRun) {
		t.Fatalf("ambiguous issue lookup = %v, want errAmbiguousRun", err)
	}

	// Exact RunID lookup returns the exact directory and readRun populates RunID/trees.
	gotID, gotDir, err := lookupRun(root, RunQuery{RunID: idB.String()})
	if err != nil || gotID != idB {
		t.Fatalf("lookupRun by RunID = (%+v, %q, %v)", gotID, gotDir, err)
	}
	rs, ok := readRun(gotDir, time.Now())
	if !ok || rs.RunID != idB.String() || rs.Repo != idB.Repo || rs.CandidateTree != "tree-repo-beta" || rs.ReviewedTree != "tree-repo-beta" {
		t.Fatalf("readRun = %+v, ok=%v", rs, ok)
	}

	// dismissRun removes only idA and leaves idB untouched.
	if err := dismissRun(root, idA); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lookupRun(root, RunQuery{RunID: idA.String()}); err == nil {
		t.Fatal("dismissed run idA still found")
	}
	if _, _, err := lookupRun(root, RunQuery{RunID: idB.String()}); err != nil {
		t.Fatalf("dismissing idA affected idB: %v", err)
	}
	if runtime.GOOS != "windows" {
		archEntries, err := os.ReadDir(filepath.Join(root, "archive"))
		if err != nil || len(archEntries) == 0 {
			t.Fatalf("archive dir missing: %v", err)
		}
		if fi, err := os.Stat(filepath.Join(root, "archive", archEntries[0].Name())); err != nil || fi.Mode().Perm() != privateDirMode {
			t.Fatalf("archive dir mode = %v, err=%v; want %o", fi, err, privateDirMode)
		}
	}
}

func TestRunnerJobUsesRunID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	id0 := RunID{Repo: filepath.Clean("/work/proj"), Issue: 7, Attempt: 0}
	id1 := RunID{Repo: filepath.Clean("/work/proj"), Issue: 7, Attempt: 1}
	j0 := Job{RunID: id0, Issue: 7, Repo: id0.Repo, Branch: "sm/issue-7"}
	j1 := Job{RunID: id1, Issue: 7, Attempt: 1, Repo: id1.Repo, Branch: "sm/issue-7-1"}
	if j0.scratch() == j1.scratch() {
		t.Fatalf("attempt 0 and 1 share scratch dir: %s", j0.scratch())
	}
	env := childEnv(&j1, filepath.Join(root, "stats.jsonl"), defaultProfile("pi"))
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"SM_RUN_REPO=" + id1.Repo,
		"SM_RUN_ATTEMPT=1",
		"SM_RUN_ID=" + id1.String(),
		"SM_SCRATCH=" + j1.scratch(),
		"SM_EVENTS=" + filepath.Join(j1.scratch(), "events.jsonl"),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("childEnv missing %q", want)
		}
	}
}

func TestStatsRunIDFields(t *testing.T) {
	id := RunID{Repo: "/work/repo", Issue: 3, Attempt: 2}
	st := Stats{RunID: id.String(), Attempt: id.Attempt, Repo: id.Repo, Issue: id.Issue, State: "execute"}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["run_id"] != id.String() || obj["attempt"] != float64(2) {
		t.Fatalf("Stats JSON missing run_id/attempt: %s", b)
	}
}
