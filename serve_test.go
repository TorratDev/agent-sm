package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
	useProfile(t, defaultProfile("pi"))
	t.Setenv("SM_PROBE_PYTHON", "/custom/probe/python")
	if got := probePython(); got != defaultProbePython {
		t.Fatalf("non-legacy probePython = %q", got)
	}
	if text := rolePrompt(Execute); strings.Contains(text, "/custom/probe/python") {
		t.Fatal("non-legacy role prompt used SM_PROBE_PYTHON")
	}
	old := settings
	settings.Legacy = true
	t.Cleanup(func() { settings = old })
	if got := probePython(); got != "/custom/probe/python" {
		t.Fatalf("legacy probePython = %q", got)
	}
	if text := rolePrompt(Execute); !strings.Contains(text, "/custom/probe/python") {
		t.Fatal("legacy role prompt did not substitute SM_PROBE_PYTHON")
	}
}

func TestIndexHTMLHardening(t *testing.T) {
	page := string(indexHTML)
	for _, forbidden := range []string{"fonts.googleapis.com", "fonts.gstatic.com", "const TOKEN", "__TOKEN__", "javascript:"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("index.html still contains %q", forbidden)
		}
	}
	for _, want := range []string{"&#39;", "safeURL", "https:\\/\\/", "esc(b.out)", "esc(e.visit)"} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html missing hardening %q", want)
		}
	}
}
