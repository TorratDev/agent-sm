package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apiVersion           = "v1"
	maxAPIArtifactBytes  = 512 * 1024
	maxCheckPreviewBytes = 16 * 1024
	defaultLogTailLines  = 2000
	ssePollInterval      = 400 * time.Millisecond
)

type cachedRunEntry struct {
	dir     string
	mtime   int64
	summary runSummary
}

// runsCache caches summarized runs keyed by RunID and invalidated per-entry by runDirMtime.
type runsCache struct {
	mu      sync.Mutex
	entries map[RunID]cachedRunEntry
	hits    int
	misses  int
}

func newRunsCache() *runsCache {
	return &runsCache{entries: map[RunID]cachedRunEntry{}}
}

func (c *runsCache) list(root string, now time.Time) []runSummary {
	dirs := runDirs(root)
	c.mu.Lock()
	defer c.mu.Unlock()

	for id := range c.entries {
		if _, ok := dirs[id]; !ok {
			delete(c.entries, id)
		}
	}

	runs := make([]runSummary, 0, len(dirs))
	for id, dir := range dirs {
		mt := runDirMtime(dir)
		if ent, ok := c.entries[id]; ok && ent.dir == dir && ent.mtime == mt {
			c.hits++
			rs := ent.summary
			if rs.Exit == "" && mt > 0 {
				rs.Stalled = now.Sub(time.Unix(0, mt)) > stallAfter
			}
			runs = append(runs, rs)
			continue
		}
		c.misses++
		rs, ok := readRun(dir, now)
		if !ok {
			continue
		}
		if rs.RunID == "" {
			rs.RunID = id.String()
		}
		if rs.Repo == "" {
			rs.Repo = id.Repo
		}
		if ref := id.EffectiveIssueRef(); !ref.IsZero() {
			rs.IssueRef = &ref
			if ref.Provider != "github" {
				rs.Issue = ref.DisplayLabel()
			} else {
				rs.Issue = strconv.Itoa(id.Issue)
			}
		} else {
			rs.Issue = strconv.Itoa(id.Issue)
		}
		rs.Attempt = id.Attempt
		c.entries[id] = cachedRunEntry{dir: dir, mtime: mt, summary: rs}
		runs = append(runs, rs)
	}

	sort.Slice(runs, func(i, j int) bool {
		if runs[i].Started != runs[j].Started {
			return runs[i].Started > runs[j].Started
		}
		return runs[i].RunID < runs[j].RunID
	})
	return runs
}

func resolveRunID(root, rawID string) (RunID, string, error) {
	id, err := ParseRunID(rawID)
	if err != nil {
		return RunID{}, "", err
	}
	dir, ok := runDirs(root)[id]
	if !ok || dir == "" {
		return RunID{}, "", fs.ErrNotExist
	}
	cleanRoot := filepath.Clean(root)
	cleanDir := filepath.Clean(dir)
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return RunID{}, "", fs.ErrPermission
	}
	return id, cleanDir, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func isSingleSegment(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, `/\`)
}

func readAllJSONLines(path string) []json.RawMessage {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []json.RawMessage
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "{") && json.Valid([]byte(l)) {
			out = append(out, json.RawMessage(l))
		}
	}
	return out
}

func readCappedFile(path string, maxBytes int) (string, bool, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false, false
	}
	if maxBytes > 0 && len(b) > maxBytes {
		return string(b[len(b)-maxBytes:]), true, true
	}
	return string(b), false, true
}

func readLogTail(path string, tailLines, maxBytes int) (string, bool, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false, false
	}
	truncated := false
	if maxBytes > 0 && len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
		truncated = true
	}
	lines := strings.Split(string(b), "\n")
	if tailLines > 0 && len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
		truncated = true
	}
	return strings.Join(lines, "\n"), truncated, true
}

func readCtxFile(dir string) (*Ctx, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "ctx.json"))
	if err != nil {
		return nil, false
	}
	var c Ctx
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, false
	}
	return &c, true
}

func projectCtx(c *Ctx) map[string]any {
	if c == nil {
		return nil
	}
	repoName := ""
	if c.Repo != "" {
		repoName = filepath.Base(filepath.Clean(c.Repo))
	}
	return map[string]any{
		"repo":              repoName,
		"issue":             c.Issue,
		"title":             c.Title,
		"body":              c.Body,
		"evidence":          c.Evidence,
		"feedback":          c.Feedback,
		"last_revise":       c.LastRevise,
		"check_out":         c.CheckOut,
		"diff":              c.Diff,
		"summary":           c.Summary,
		"level":             c.Level,
		"verdict":           c.Verdict,
		"rounds":            c.Rounds,
		"objective":         c.Objective,
		"points":            c.Points,
		"points_derived":    c.PointsDerived,
		"files":             c.Files,
		"verification":      c.Verification,
		"merged":            c.Merged,
		"pr":                c.PR,
		"partial":           c.Partial,
		"units":             c.Units,
		"unit_idx":          c.UnitIdx,
		"handoff":           c.Handoff,
		"blocked_units":     c.BlockedUnits,
		"cost":               c.Cost,
		"cost_unknown":       c.CostUnknown,
		"prior_cost":         c.PriorCost,
		"prior_cost_unknown": c.PriorCostUnknown,
		"is_revision":        c.IsRevision,
		"allow_scope_change": c.AllowScopeChange,
		"base_ref_name":      c.BaseRefName,
		"run_budget":         c.RunBudget,
		"export":            c.Export,
		"base":              c.Base,
		"branch":            c.Branch,
		"issue_url":         c.IssueURL,
		"jira_key":          c.JiraKey,
		"management_error":  c.ManagementError,
		"comments":          c.Comments,
	}
}

func hasTranscriptSessions(dir string) bool {
	entries, err := os.ReadDir(filepath.Join(dir, "transcripts"))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			return true
		}
	}
	return false
}

func hasCheckArtifacts(dir string) bool {
	matches, _ := filepath.Glob(filepath.Join(dir, "checks-*"))
	return len(matches) > 0
}

func registerRunAPI(mux *http.ServeMux, root string, cache *runsCache, runnerFor func(string) (*Runner, error), authValid func(*http.Request) bool) {
	if cache == nil {
		cache = newRunsCache()
	}

	handleGraph := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		g := graph()
		writeJSON(w, http.StatusOK, struct {
			API string `json:"api"`
			Graph
		}{API: apiVersion, Graph: g})
	}
	mux.HandleFunc("/api/graph", handleGraph)
	mux.HandleFunc("/api/v1/graph", handleGraph)

	handleRunsList := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		runs := cache.list(root, time.Now())
		offset := 0
		if cs := r.URL.Query().Get("cursor"); cs != "" {
			n, err := strconv.Atoi(cs)
			if err != nil || n < 0 {
				http.Error(w, "invalid cursor", http.StatusBadRequest)
				return
			}
			offset = n
		}
		limit := 0
		if ls := r.URL.Query().Get("limit"); ls != "" {
			n, err := strconv.Atoi(ls)
			if err != nil || n <= 0 {
				http.Error(w, "invalid limit", http.StatusBadRequest)
				return
			}
			if n > 500 {
				n = 500
			}
			limit = n
		}
		if offset > len(runs) {
			offset = len(runs)
		}
		page := runs[offset:]
		nextCursor := ""
		if limit > 0 && len(page) > limit {
			page = page[:limit]
			nextCursor = strconv.Itoa(offset + limit)
		}
		resp := map[string]any{
			"api":      apiVersion,
			"runs":     page,
			"total":    len(runs),
			"stations": stateNames(),
			"limits":   map[string]int{"execute": maxExecute},
		}
		if nextCursor != "" {
			resp["next_cursor"] = nextCursor
		}
		writeJSON(w, http.StatusOK, resp)
	}
	mux.HandleFunc("/api/runs", handleRunsList)
	mux.HandleFunc("/api/v1/runs", handleRunsList)

	handleRunSubresource := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			rest := strings.TrimPrefix(r.URL.Path, prefix)
			rest = strings.Trim(rest, "/")
			if rest == "" {
				handleRunsList(w, r)
				return
			}
			parts := strings.Split(rest, "/")
			rawID := parts[0]
			id, dir, err := resolveRunID(root, rawID)
			if err != nil {
				switch {
				case errors.Is(err, fs.ErrNotExist):
					http.Error(w, "no such run", http.StatusNotFound)
				case errors.Is(err, fs.ErrPermission):
					http.Error(w, "forbidden", http.StatusForbidden)
				default:
					http.Error(w, err.Error(), http.StatusBadRequest)
				}
				return
			}
			sub := parts[1:]

			if len(sub) == 0 {
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				rs, ok := readRun(dir, time.Now())
				if !ok {
					http.Error(w, "no such run", http.StatusNotFound)
					return
				}
				if rs.RunID == "" {
					rs.RunID = id.String()
				}
				if rs.Repo == "" {
					rs.Repo = id.Repo
				}
				rs.Issue = strconv.Itoa(id.Issue)
				rs.Attempt = id.Attempt
				c, hasCtx := readCtxFile(dir)
				hasDiff := (hasCtx && strings.TrimSpace(c.Diff) != "") || fileExists(filepath.Join(dir, "diff.patch"))
				writeJSON(w, http.StatusOK, map[string]any{
					"api":    apiVersion,
					"run_id": id.String(),
					"run":    rs,
					"artifacts": map[string]bool{
						"has_diff":       hasDiff,
						"has_transcript": hasTranscriptSessions(dir),
						"has_log":        fileExists(filepath.Join(dir, "run.log")),
						"has_ctx":        hasCtx,
						"has_checks":     hasCheckArtifacts(dir),
					},
				})
				return
			}

			switch sub[0] {
			case "events":
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				serveRunEvents(w, r, id, dir)
			case "diff":
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				diff := ""
				if c, ok := readCtxFile(dir); ok && c.Diff != "" {
					diff = c.Diff
				} else if b, err := os.ReadFile(filepath.Join(dir, "diff.patch")); err == nil {
					diff = string(b)
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"api":       apiVersion,
					"run_id":    id.String(),
					"available": diff != "",
					"diff":      diff,
				})
			case "transcript":
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				if len(sub) == 1 {
					serveTranscriptList(w, id, dir)
					return
				}
				if len(sub) == 2 {
					serveTranscriptSession(w, id, dir, sub[1], r.URL.Query().Get("file"))
					return
				}
				http.NotFound(w, r)
			case "log":
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				tailLines := defaultLogTailLines
				if ts := r.URL.Query().Get("tail"); ts != "" {
					n, err := strconv.Atoi(ts)
					if err != nil || n < 0 {
						http.Error(w, "invalid tail", http.StatusBadRequest)
						return
					}
					tailLines = n
				}
				content, truncated, avail := readLogTail(filepath.Join(dir, "run.log"), tailLines, maxAPIArtifactBytes)
				writeJSON(w, http.StatusOK, map[string]any{
					"api":       apiVersion,
					"run_id":    id.String(),
					"available": avail,
					"truncated": truncated,
					"log":       content,
				})
			case "ctx":
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				c, ok := readCtxFile(dir)
				writeJSON(w, http.StatusOK, map[string]any{
					"api":       apiVersion,
					"run_id":    id.String(),
					"available": ok,
					"ctx":       projectCtx(c),
				})
			case "checks":
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				serveRunChecks(w, id, dir)
			case "cancel":
				if r.Method != http.MethodPost {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				if authValid == nil || !authValid(r) {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				if runnerFor == nil {
					http.Error(w, "runner unavailable", http.StatusServiceUnavailable)
					return
				}
				run, err := runnerFor(id.Repo)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if !run.CancelRun(id) {
					writeJSON(w, http.StatusConflict, map[string]any{
						"api":       apiVersion,
						"run_id":    id.String(),
						"cancelled": false,
						"error":     "run is not active",
					})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"api":       apiVersion,
					"run_id":    id.String(),
					"cancelled": true,
				})
			case "replay":
				handleRunReplay(w, r, id, dir, root, runnerFor, authValid)
			default:
				http.NotFound(w, r)
			}
		}
	}
	mux.HandleFunc("/api/runs/", handleRunSubresource("/api/runs/"))
	mux.HandleFunc("/api/v1/runs/", handleRunSubresource("/api/v1/runs/"))
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func serveRunEvents(w http.ResponseWriter, r *http.Request, id RunID, dir string) {
	after := 0
	if as := r.URL.Query().Get("after"); as != "" {
		n, err := strconv.Atoi(as)
		if err != nil || n < 0 {
			http.Error(w, "invalid after cursor", http.StatusBadRequest)
			return
		}
		after = n
	}
	limit := 0
	if ls := r.URL.Query().Get("limit"); ls != "" {
		n, err := strconv.Atoi(ls)
		if err != nil || n <= 0 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = n
	}

	evPath := filepath.Join(dir, "events.jsonl")
	stream := r.URL.Query().Get("stream") == "1" || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if !stream {
		all := readAllJSONLines(evPath)
		if after > len(all) {
			after = len(all)
		}
		slice := all[after:]
		if limit > 0 && len(slice) > limit {
			slice = slice[:limit]
		}
		if slice == nil {
			slice = []json.RawMessage{}
		}
		next := after + len(slice)
		rs, ok := readRun(dir, time.Now())
		ended := ok && rs.Exit != "" && next >= len(all)
		writeJSON(w, http.StatusOK, map[string]any{
			"api":    apiVersion,
			"run_id": id.String(),
			"events": slice,
			"next":   next,
			"end":    ended,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)

	cursor := after
	sendBatch := func() bool {
		all := readAllJSONLines(evPath)
		if cursor < len(all) {
			for i := cursor; i < len(all); i++ {
				_, _ = w.Write([]byte("id: " + strconv.Itoa(i+1) + "\ndata: "))
				_, _ = w.Write(all[i])
				_, _ = w.Write([]byte("\n\n"))
			}
			cursor = len(all)
			if flusher != nil {
				flusher.Flush()
			}
		}
		rs, ok := readRun(dir, time.Now())
		if ok && rs.Exit != "" && cursor >= len(all) {
			payload, _ := json.Marshal(map[string]string{"exit": rs.Exit})
			_, _ = w.Write([]byte("event: end\ndata: "))
			_, _ = w.Write(payload)
			_, _ = w.Write([]byte("\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return true
		}
		return false
	}

	if sendBatch() {
		return
	}
	ticker := time.NewTicker(ssePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if sendBatch() {
				return
			}
		}
	}
}

func serveTranscriptList(w http.ResponseWriter, id RunID, dir string) {
	tRoot := filepath.Join(dir, "transcripts")
	entries, err := os.ReadDir(tRoot)
	type sessionInfo struct {
		Session string   `json:"session"`
		Files   []string `json:"files"`
		Mtime   string   `json:"mtime,omitempty"`
	}
	sessions := []sessionInfo{}
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() || !isSingleSegment(e.Name()) {
				continue
			}
			sDir := filepath.Join(tRoot, e.Name())
			files := []string{}
			if sub, err := os.ReadDir(sDir); err == nil {
				for _, f := range sub {
					if !f.IsDir() {
						files = append(files, f.Name())
					}
				}
			}
			sort.Strings(files)
			mt := ""
			if fi, err := e.Info(); err == nil {
				mt = fi.ModTime().UTC().Format(time.RFC3339)
			}
			sessions = append(sessions, sessionInfo{Session: e.Name(), Files: files, Mtime: mt})
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].Session < sessions[j].Session })
	writeJSON(w, http.StatusOK, map[string]any{
		"api":      apiVersion,
		"run_id":   id.String(),
		"sessions": sessions,
	})
}

func serveTranscriptSession(w http.ResponseWriter, id RunID, dir, session, fileParam string) {
	if !isSingleSegment(session) {
		http.Error(w, "invalid session", http.StatusBadRequest)
		return
	}
	sDir := filepath.Join(dir, "transcripts", session)
	fi, err := os.Stat(sDir)
	if err != nil || !fi.IsDir() {
		http.Error(w, "no such transcript session", http.StatusNotFound)
		return
	}
	if fileParam != "" {
		if !isSingleSegment(fileParam) {
			http.Error(w, "invalid file", http.StatusBadRequest)
			return
		}
		content, truncated, avail := readCappedFile(filepath.Join(sDir, fileParam), maxAPIArtifactBytes)
		if !avail {
			http.Error(w, "no such transcript file", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"api":       apiVersion,
			"run_id":    id.String(),
			"session":   session,
			"file":      fileParam,
			"truncated": truncated,
			"content":   content,
		})
		return
	}

	files := map[string]string{}
	truncated := false
	for _, name := range []string{"request.json", "result.json", "stdout.log", "stderr.log"} {
		if content, trunc, ok := readCappedFile(filepath.Join(sDir, name), maxAPIArtifactBytes); ok {
			files[name] = content
			if trunc {
				truncated = true
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"api":       apiVersion,
		"run_id":    id.String(),
		"session":   session,
		"truncated": truncated,
		"files":     files,
	})
}

func serveRunChecks(w http.ResponseWriter, id RunID, dir string) {
	type checkFile struct {
		Name      string `json:"name"`
		Size      int64  `json:"size"`
		Preview   string `json:"preview,omitempty"`
		Truncated bool   `json:"truncated,omitempty"`
	}
	type checkDir struct {
		Name  string      `json:"name"`
		Mtime string      `json:"mtime,omitempty"`
		Files []checkFile `json:"files"`
	}

	matches, _ := filepath.Glob(filepath.Join(dir, "checks-*"))
	sort.Strings(matches)
	dirs := make([]checkDir, 0, len(matches))
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil || !fi.IsDir() {
			continue
		}
		cd := checkDir{
			Name:  filepath.Base(m),
			Mtime: fi.ModTime().UTC().Format(time.RFC3339),
			Files: []checkFile{},
		}
		if sub, err := os.ReadDir(m); err == nil {
			for _, f := range sub {
				if f.IsDir() {
					continue
				}
				var size int64
				if ffi, err := f.Info(); err == nil {
					size = ffi.Size()
				}
				preview, trunc, _ := readCappedFile(filepath.Join(m, f.Name()), maxCheckPreviewBytes)
				cd.Files = append(cd.Files, checkFile{
					Name:      f.Name(),
					Size:      size,
					Preview:   preview,
					Truncated: trunc,
				})
			}
		}
		dirs = append(dirs, cd)
	}

	feedback, checkOut := "", ""
	if c, ok := readCtxFile(dir); ok {
		feedback = c.Feedback
		checkOut = c.CheckOut
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"api":       apiVersion,
		"run_id":    id.String(),
		"checks":    dirs,
		"feedback":  feedback,
		"check_out": checkOut,
	})
}
