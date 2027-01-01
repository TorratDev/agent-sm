package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// piModels is every model agent-sm accepts, as pi's provider/model IDs. Claude and OpenCode Go
// are pi's own providers; the OpenCode CLI and Copilot CLI catalogs keep their IDs under their
// own prefixes. Only providers configured in pi's models.json can actually run a model.
var piModels = []string{
	"anthropic/claude-fable-5", "anthropic/claude-fable-5-1", "anthropic/claude-fable-5-2",
	"anthropic/claude-haiku-4-5", "anthropic/claude-haiku-4-5-20251001", "anthropic/claude-haiku-5-5",
	"anthropic/claude-opus-4-5", "anthropic/claude-opus-4-5-20251101", "anthropic/claude-opus-4-6",
	"anthropic/claude-opus-4-7", "anthropic/claude-opus-4-8", "anthropic/claude-opus-5", "anthropic/claude-opus-5-5",
	"anthropic/claude-sonnet-4-5", "anthropic/claude-sonnet-4-5-20250929", "anthropic/claude-sonnet-4-6",
	"anthropic/claude-sonnet-5", "anthropic/claude-sonnet-5-5",
	"opencode-go/beam-free", "opencode-go/claude-haiku-5-5", "opencode-go/deepseek-v4-pro",
	"opencode-go/deepseek-v4.1-flash", "opencode-go/gemini-4-argon", "opencode-go/glm-5.2", "opencode-go/glm-5.3",
	"opencode-go/glm-5.3-flash", "opencode-go/gpt-5.6-luna", "opencode-go/gpt-6-luna", "opencode-go/grok-4.7",
	"opencode-go/hy3", "opencode-go/hy4", "opencode-go/hy4-flash-free", "opencode-go/hy4-preview",
	"opencode-go/iceman-contributor-free", "opencode-go/kimi-k2.7-code", "opencode-go/kimi-k3",
	"opencode-go/kimi-k3.1-pro", "opencode-go/longcat-2.0", "opencode-go/longcat-2.5-free", "opencode-go/mimo-v2.5",
	"opencode-go/mimo-v2.5-pro", "opencode-go/mimo-v2.6-flash", "opencode-go/mimo-v2.6-pro", "opencode-go/minimax-m3",
	"opencode-go/minimax-m3.1-flash", "opencode-go/muse-spark-1.2-contributor", "opencode-go/muse-spark-1.3-contributor",
	"opencode-go/qwen3.7-plus", "opencode-go/qwen3.8-flash", "opencode-go/qwen3.8-max", "opencode-go/qwen4-max",
	"opencode-go/step-5-preview",
	"opencode/beam-free", "opencode/big-pickle", "opencode/deepseek-v4.1-flash-free", "opencode/flint-40b-free",
	"opencode/hy4-flash-free", "opencode/iceman-free", "opencode/mimo-v2.6-flash-free",
	"opencode/nemotron-3.5-lightning-free", "opencode/nemotron-3.5-super-vl-free", "opencode/tidepool-alpha-free",
	"nvidia/deepseek-ai/deepseek-v4.1-flash", "nvidia/google/diffusiongemma-26b-a4b-it", "nvidia/google/gemma-4-31b-it",
	"nvidia/google/google-paligemma", "nvidia/meta/llama-3.2-11b-vision-instruct", "nvidia/meta/llama-3.2-90b-vision-instruct",
	"nvidia/meta/llama-guard-4-12b", "nvidia/meta/muse-glimmer-30b", "nvidia/minimaxai/minimax-m3.1-flash",
	"nvidia/nvidia/llama-3.1-nemotron-safety-guard-8b-v3", "nvidia/nvidia/nemotron-3.5-content-safety",
	"nvidia/nvidia/nemotron-3.5-lightning-30b-a3b", "nvidia/nvidia/nemotron-3.5-super-vl-120b-a12b",
	"nvidia/nvidia/nemotron-3-nano-omni-30b-a3b-reasoning", "nvidia/nvidia/nemotron-3-ultra-550b-a55b",
	"nvidia/nvidia/nemotron-voicechat", "nvidia/openai/gpt-oss-20b", "nvidia/poolside/laguna-xs-2.1",
	"nvidia/stepfun-ai/step-5-preview", "nvidia/z-ai/glm-5.3-flash",
	"github-copilot/claude-sonnet-5", "github-copilot/claude-fable-5.1", "github-copilot/claude-fable-5",
	"github-copilot/claude-opus-5", "github-copilot/claude-opus-4.8", "github-copilot/claude-opus-4.8-fast",
	"github-copilot/claude-opus-4.7", "github-copilot/claude-sonnet-4.6", "github-copilot/claude-haiku-4.5",
	"github-copilot/gpt-6-astra", "github-copilot/gpt-5.6-sol", "github-copilot/gpt-5.6-terra", "github-copilot/gpt-5.6-luna",
	"github-copilot/gpt-5.5", "github-copilot/gpt-5.4", "github-copilot/gpt-5.4-mini", "github-copilot/gpt-5.3-codex",
	"github-copilot/gpt-5-mini", "github-copilot/mai-code-1.1-flash", "github-copilot/gemini-3.8-flash",
	"github-copilot/gemini-3.7-flash", "github-copilot/gemini-3.6-flash", "github-copilot/gemini-3.5-flash",
	"github-copilot/grok-4.5", "github-copilot/kimi-k3", "github-copilot/kimi-k2.7-code",
}

// Default models: OpenCode Go's working model for the steps that write or read code, and its
// GLM Flash for the steps that decide (plan, review, the failed-run audit).
const (
	piWorkModel     = "opencode-go/deepseek-v4.1-flash"
	piDecisionModel = "opencode-go/glm-5.3-flash"
)

func piAgentSpec(r *Run, spec agentSpec, tree PromptTree, transcript *agentTranscript) (res agentResult, unreachable bool) {
	state := spec.State
	sessionStart := time.Now()
	step := r.Step(state)
	statsID := r.nextStatsID(spec.Name)
	res = agentResult{ID: spec.Name, StatsID: statsID}

	var repo, scratch, unit string
	var issue, rounds int
	if r != nil {
		repo = r.ID.Repo
		issue = r.ID.Issue
		scratch = r.scratchDir
		rounds = r.Rounds
		if r.Ctx != nil {
			if r.Ctx.Repo != "" {
				repo = r.Ctx.Repo
			}
			if r.Ctx.Issue > 0 {
				issue = r.Ctx.Issue
			}
			if r.Ctx.Scratch != "" {
				scratch = r.Ctx.Scratch
			}
			if state == Investigate {
				if spec.UnitID != "" {
					unit = spec.UnitID
				} else if r.Ctx.UnitIdx >= 0 && r.Ctx.UnitIdx < len(r.Ctx.Units) {
					unit = r.Ctx.Units[r.Ctx.UnitIdx].ID
				}
			}
			if rounds == 0 {
				rounds = r.Ctx.Rounds
			}
		}
	}

	rootCtx := context.Background()
	if r != nil && r.Root != nil {
		rootCtx = r.Root
	}
	if rootCtx.Err() != nil {
		res.Out, res.Err = Cancelled, rootCtx.Err()
		return res, false
	}
	limitReq := spec.LimitUSD
	if limitReq <= 0 {
		limitReq = r.Profile.SessionLimit
	}
	resv, ok := r.Budget.Reserve(limitReq)
	if !ok { // reject before spawning: no budget left or tainted means no session at all
		res.Out, res.Err = OverBudget, fmt.Errorf("run budget exhausted or tainted")
		return res, false
	}
	committed := false
	defer func() {
		if !committed {
			r.Budget.Commit(resv, 0, true)
		}
	}()
	limit := resv.Limit
	ctx, cancel := context.WithTimeout(rootCtx, time.Duration(r.Profile.TimeoutMinutes*float64(time.Minute)))
	defer cancel()
	var dir string
	var err error
	if transcript != nil {
		dir = transcript.dir
	} else {
		dir, err = os.MkdirTemp(scratch, "pi-")
		if err != nil {
			r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
			res.Out, res.Err = Invalid, err
			return res, false
		}
		defer os.RemoveAll(dir)
	}
	schema := spec.Schema
	if schema == "" {
		schema = tree.Schema
	}
	if schema == "" {
		schema = step.Schema
	}
	// pi reads its system prompt and the user message from files: argv has a size limit on Windows.
	promptDir := dir
	if state == Distill && r.distillBundle != "" {
		promptDir = r.distillBundle
	}
	systemPath, messagePath := filepath.Join(promptDir, "system.md"), filepath.Join(promptDir, "prompt.md")
	message := tree.User + "\n\nReturn exactly one JSON object, without markdown or other text. Required schema:\n" + schema
	pHash := promptHash(tree.System, message)
	if r.Telemetry != nil {
		r.Telemetry.enrichActivePromptHash(pHash)
	}
	if err := os.WriteFile(systemPath, []byte(tree.System), 0o600); err != nil {
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
		res.Out, res.Err = Invalid, err
		return res, false
	}
	if err := os.WriteFile(messagePath, []byte(message), 0o600); err != nil {
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
		res.Out, res.Err = Invalid, err
		return res, false
	}
	model := spec.Model
	if model == "" {
		model = stepModel(r.Profile, step)
	}
	if spec.Tools == "" && step.Tools != "" {
		spec.Tools = step.Tools
	}
	args := piArgsFor(spec, systemPath, messagePath)
	if transcript != nil {
		if err := transcript.request(args, state, cancel); err != nil {
			r.Event(map[string]any{"event": "transcript-error", "worker": spec.Name, "err": err.Error()})
		}
	}
	sbCfg := r.effectiveSandbox()
	if !sbCfg.Off {
		if err := runPiAuth(r, ctx, model, r.Profile.TimeoutMinutes, pHash); err != nil {
			r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
			res.Out, res.Err = Invalid, err
			return res, false
		}
	}
	files := dir
	if state == Diagnose {
		files = scratch // the auditor reads the run's run.log, events.jsonl, ctx.json and transcripts there
	} else if state == Distill && r.distillBundle != "" {
		files = r.distillBundle
	}
	scratchMount, err := r.scratchSpecFor(state, spec.UnitID)
	if err != nil {
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
		res.Out, res.Err = Invalid, err
		return res, false
	}
	sbRepo := repo
	if state == Distill {
		sbRepo = ""
	}
	sbSpan := r.startSubphase("sandbox", spanMeta{Model: model, PromptHash: pHash})
	cmd, err := sandboxed(ctx, sbCfg, r.Profile, sbRepo, files, spec.Edit, scratchMount, args)
	sbExtra := map[string]any{"ok": err == nil}
	if err != nil {
		sbExtra["err"] = err.Error()
	}
	sbSpan.end(sbExtra)
	if err != nil {
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
		res.Out, res.Err = Invalid, err
		return res, false
	}
	diagnostics := &boundedOutput{limit: 64 << 10}
	cmd.Stderr = diagnostics
	if transcript != nil {
		cmd.Stderr = io.MultiWriter(transcript.stderr, diagnostics)
	}
	piSpan := r.startSubphase("pi", spanMeta{Model: model, PromptHash: pHash})
	piEnded := false
	endPi := func(ok bool, err error, sessionID string) {
		if piEnded {
			return
		}
		piEnded = true
		extra := map[string]any{"ok": ok}
		if err != nil {
			extra["err"] = err.Error()
		}
		if sessionID != "" {
			extra["session_id"] = sessionID
		}
		piSpan.end(extra)
	}
	defer func() {
		if !piEnded {
			endPi(false, nil, "")
		}
	}()
	stdout, perr := cmd.StdoutPipe()
	if perr == nil {
		perr = cmd.Start()
	}
	if perr != nil {
		endPi(false, perr, "")
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": perr.Error()})
		res.Out, res.Err = Invalid, perr
		return res, false
	}

	visit := 0
	if state >= 0 && int(state) < len(r.Visits) {
		visit = r.Visits[state]
	}
	st := &Stats{
		ID:         statsID,
		Provider:   "pi",
		RunID:      r.ID.String(),
		Attempt:    r.ID.Attempt,
		Worker:     workerLabel(),
		Lens:       spec.Lens,
		Round:      rounds,
		PromptHash: pHash,
		Visit:      visit,
		Repo:       repo,
		Issue:      issue,
		State:      step.Name,
		Model:      model,
		ToolCalls:  map[string]int{},
		BashCmds:   map[string]int{},
		Unit:       unit,
	}
	if state == Review || spec.Lens != "" || (spec.Name != "" && spec.Name != step.Name) {
		st.Reviewer = spec.Name
	}
	prog := newProgress(r, spec, unit, spec.Parallel)
	var reader io.Reader = stdout
	if transcript != nil {
		reader = io.TeeReader(stdout, transcript.stdout)
	}
	sc := bufio.NewScanner(reader)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var result []byte
	var agentErr error
	usageUnknown := false
	for sc.Scan() {
		var ev struct {
			Type     string `json:"type"`
			ID       string `json:"id"`
			ToolName string `json:"toolName"`
			Args     struct {
				Command string `json:"command"`
				Path    string `json:"path"`
				Pattern string `json:"pattern"`
			} `json:"args"`
			Message struct {
				Role         string `json:"role"`
				StopReason   string `json:"stopReason"`
				ErrorMessage string `json:"errorMessage"`
				Content      []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Usage json.RawMessage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "session":
			st.SessionID = ev.ID
		case "tool_execution_start":
			st.ToolCalls[ev.ToolName]++
			in := toolInput{Command: ev.Args.Command, Path: ev.Args.Path, Pattern: ev.Args.Pattern}
			if in.Command != "" {
				for _, w := range cmdWords(in.Command) {
					st.BashCmds[w]++
				}
			}
			prog.tool(ev.ToolName, in)
		case "turn_end":
			if ev.Message.Role != "assistant" {
				continue
			}
			st.Turns++
			if inTok, outTok, cacheCreate, cacheRead, turnCost, ok := parsePiTurnUsage(ev.Message.Usage); ok {
				st.InputTokens += inTok
				st.OutputTokens += outTok
				st.CacheCreation += cacheCreate
				st.CacheRead += cacheRead
				st.CostUSD += turnCost
			} else {
				usageUnknown = true
			}
			if ev.Message.StopReason == "error" {
				agentErr = fmt.Errorf("pi reported an error: %s", ev.Message.ErrorMessage)
			}
			if ev.Message.StopReason == "stop" {
				var b strings.Builder
				for _, part := range ev.Message.Content {
					if part.Type == "text" {
						b.WriteString(part.Text)
					}
				}
				result = []byte(strings.TrimSpace(b.String()))
			}
		}
	}
	if sc.Err() != nil {
		cancel()
	}
	runErr := cmd.Wait()
	if err := sc.Err(); err != nil {
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": err.Error()})
		runErr = err
	}
	endPi(runErr == nil && agentErr == nil, firstNonNilErr(agentErr, runErr), st.SessionID)
	st.DurationMs = int(time.Since(sessionStart).Milliseconds())
	st.Killed = ctx.Err() != nil && len(result) == 0
	prog.flush(true)
	isUnreachable := agentErr != nil && providerUnreachable.MatchString(agentErr.Error())
	allKnown := !usageUnknown && st.Turns > 0
	st.UsageUnknown = !allKnown
	if isUnreachable && st.CostUSD == 0 && len(result) == 0 {
		// Transient unreachable-provider failure must not taint r.Budget and block runAgentTree retries.
		r.Budget.Commit(resv, 0, true)
	} else {
		r.Budget.Commit(resv, st.CostUSD, allKnown)
	}
	committed = true
	if transcript != nil {
		transcript.sessionID = st.SessionID
		if st.Model != "" {
			transcript.model = st.Model
		}
		transcript.durationMs = st.DurationMs
		transcript.inputTokens = st.InputTokens
		transcript.outputTokens = st.OutputTokens
		transcript.cacheReadTokens = st.CacheRead
		transcript.cacheCreationTokens = st.CacheCreation
		transcript.costUSD = st.CostUSD
		transcript.usageUnknown = st.UsageUnknown
	}
	res.Cost = st.CostUSD
	res.Unknown = st.UsageUnknown
	defer func() {
		st.Outcome, st.OK = res.Out.String(), res.Out == Ok
		if err := r.Stats.Write(st); err != nil {
			r.Event(map[string]any{"event": "stats-error", "worker": spec.Name, "err": err.Error()})
		}
		r.Event(map[string]any{"event": "agent", "stats": st})
	}()
	if rootCtx.Err() != nil { // SIGINT/SIGTERM, not an invalid answer or a timeout
		res.Out, res.Err = Cancelled, rootCtx.Err()
		return res, false
	}
	if limit > 0 && st.CostUSD >= limit {
		res.Out, res.Err = OverBudget, fmt.Errorf("session cost %.4f reached limit %.4f", st.CostUSD, limit)
		return res, false
	}
	if ctx.Err() == context.DeadlineExceeded && len(result) == 0 {
		res.Out, res.Err = Timeout, ctx.Err()
		return res, false
	}
	if runErr != nil || agentErr != nil || len(result) == 0 {
		detail := ""
		if agentErr != nil {
			detail = agentErr.Error()
		} else if runErr != nil {
			detail = runErr.Error()
		} else {
			detail = "empty response from pi"
		}
		r.Event(map[string]any{"event": "agent-error", "worker": spec.Name, "err": detail, "stderr": tail(diagnostics.String(), 1500)})
		res.Out, res.Err = Invalid, fmt.Errorf("%s", detail)
		return res, isUnreachable
	}
	result = answerJSON(result)
	var raw json.RawMessage
	if err := validateResult(result, schema, &raw); err != nil {
		r.Event(map[string]any{"event": "invalid-result", "worker": spec.Name, "err": err.Error()})
		res.Out, res.Err = Invalid, err
		return res, false
	}
	if state == Review {
		var hdr struct {
			Verdict string `json:"verdict"`
		}
		if json.Unmarshal(result, &hdr) == nil && hdr.Verdict != "" {
			st.Verdict = hdr.Verdict
		}
	}
	st.Result = tail(string(result), 1500)
	res.Out = Ok
	res.Value = append(json.RawMessage(nil), result...)
	res.Err = nil
	return res, false
}

// providerUnreachable matches pi's errors for a provider connection that failed before any answer
// came back (undici and Node network codes): a network blip, not a problem with the session.
var providerUnreachable = regexp.MustCompile(`UND_ERR_CONNECT_TIMEOUT|UND_ERR_SOCKET|Connect Timeout Error|ECONNRESET|ECONNREFUSED|ETIMEDOUT|ENOTFOUND|EAI_AGAIN|fetch failed`)

// answerJSON digs the JSON out of an answer: pi has no structured-output tool, and some models
// (glm-5.3-flash) wrap their JSON although the prompt asks for bare JSON: prose before it, a
// markdown fence around it, a remark or a stray closing brace after it. The answer starts at the
// first line opening with { or ```, and ends with the first complete JSON value.
func answerJSON(b []byte) []byte {
	s := string(b)
	if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "```") {
		i := strings.Index(s, "\n{")
		if j := strings.Index(s, "\n```"); j >= 0 && (i < 0 || j < i) {
			i = j
		}
		if i < 0 {
			return b
		}
		s = s[i+1:]
	}
	if strings.HasPrefix(s, "```") {
		_, body, ok := strings.Cut(s, "\n") // drop the opening line, language tag included
		if !ok {
			return b
		}
		s = body
	}
	s = escapeControlChars(s)
	d := json.NewDecoder(strings.NewReader(s))
	if d.Decode(new(json.RawMessage)) != nil {
		// Not JSON: cut at the closing fence so the validator reports the answer's own error.
		body, _, _ := strings.Cut("\n"+s, "\n```")
		return []byte(strings.TrimSpace(body))
	}
	return []byte(strings.TrimSpace(s[:d.InputOffset()]))
}

// escapeControlChars escapes raw control characters inside JSON strings. Models often put a raw
// newline in a string value, which encoding/json rejects. Valid JSON has none, so it is a no-op there.
func escapeControlChars(s string) string {
	var b strings.Builder
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case c == '"':
			inStr = !inStr
		case inStr && c < 0x20:
			fmt.Fprintf(&b, `\u%04x`, c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// piArgsFor builds the pi command line from an immutable agentSpec.
// The message is passed as an @file so long prompts never reach argv. Every step gets a shell:
// the sandbox, not a command list, limits what it reaches, and steps that do not edit see the worktree read-only.
func piArgsFor(spec agentSpec, systemPath, messagePath string) []string {
	tools := spec.Tools
	if tools == "" {
		tools = "read,grep,find,ls,bash"
		if spec.Edit {
			tools += ",edit,write"
		}
	}
	return []string{"-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
		"--no-prompt-templates", "--no-themes", "--no-mcp", "--tools", tools,
		"--model", spec.Model, "--append-system-prompt", systemPath, "@" + messagePath}
}

// modelOptions is the model list the page offers for each step.
func modelOptions() []string {
	return piModels
}

const piAuthCacheTTL = 5 * time.Minute

type piAuthCacheKey struct {
	piPath          string
	piModTimeNano   int64
	piSize          int64
	authModTimeNano int64
	model           string
}

type piAuthCacheEntry struct {
	ttlUntil     time.Time
	tokenValidTo time.Time
	isOAuth      bool
}

// piAuthMu serializes credential checks, cache access, and OAuth refreshes across concurrent runs:
// one refresh rotates the shared auth.json token, so overlapping refreshes could burn it.
var (
	piAuthMu    sync.Mutex
	piAuthCache = map[piAuthCacheKey]piAuthCacheEntry{}
)

func resetPiAuthCache() {
	piAuthMu.Lock()
	piAuthCache = map[piAuthCacheKey]piAuthCacheEntry{}
	piAuthMu.Unlock()
}

func piAuthFilePath() string {
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return filepath.Join(dir, "auth.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".pi", "agent", "auth.json")
	}
	return ""
}

func currentPiAuthCacheKey(model string) piAuthCacheKey {
	key := piAuthCacheKey{model: model}
	if p, err := exec.LookPath("pi"); err == nil {
		key.piPath = p
		if fi, serr := os.Stat(p); serr == nil {
			key.piModTimeNano = fi.ModTime().UnixNano()
			key.piSize = fi.Size()
		}
	}
	if authPath := piAuthFilePath(); authPath != "" {
		if fi, serr := os.Stat(authPath); serr == nil {
			key.authModTimeNano = fi.ModTime().UnixNano()
		}
	}
	return key
}

func parsePiAuthExpiry(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, true
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, true
		}
		return time.Time{}, false
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0 {
		if n >= 1e12 {
			return time.UnixMilli(int64(n)), true
		}
		return time.Unix(int64(n), 0), true
	}
	return time.Time{}, false
}

// piAuth checks on the host that model's credentials work, so a dead login fails with the fix
// named instead of as an empty session. The sandbox mounts auth.json read-only, so pi there cannot
// save a rotated OAuth refresh token; refreshing here, to outlast the session, keeps that from
// happening and burning the refresh token.
func piAuth(ctx context.Context, model string, minutes float64) error {
	piAuthMu.Lock()
	defer piAuthMu.Unlock()
	expiryMin := int(minutes) + 5
	if expiryMin < 0 {
		expiryMin = 0
	}
	expiryReq := time.Duration(expiryMin) * time.Minute
	key := currentPiAuthCacheKey(model)
	now := time.Now()
	if key.piPath != "" {
		if entry, ok := piAuthCache[key]; ok && now.Before(entry.ttlUntil) && (!entry.isOAuth || !now.Add(expiryReq).After(entry.tokenValidTo)) {
			return nil
		}
	}
	var r struct {
		Status    string
		Provider  string
		AuthType  string
		ExpiresAt json.RawMessage `json:"expiresAt"`
	}
	out, _ := exec.CommandContext(ctx, "pi", "auth", "check", "--model", model, "--json").Output()
	if json.Unmarshal(out, &r) != nil || r.Status != "ready" {
		if r.Status == "" {
			r.Status = "unknown (" + strings.TrimSpace(string(out)) + ")"
		}
		return fmt.Errorf("pi credentials for %s are %s; run `pi auth login %s`", model, r.Status, r.Provider)
	}
	if r.AuthType != "oauth" {
		if key.piPath != "" {
			piAuthCache[key] = piAuthCacheEntry{ttlUntil: time.Now().Add(piAuthCacheTTL)}
		}
		return nil
	}
	// Output is discarded: it is the bearer token.
	expiry := fmt.Sprintf("%dm", expiryMin)
	if err := exec.CommandContext(ctx, "pi", "auth", "print-bearer-token", "--model", model, "--min-expiry", expiry).Run(); err != nil {
		return fmt.Errorf("pi could not refresh the %s login for %s: %v; run `pi auth login %s`", r.Provider, model, err, r.Provider)
	}
	key = currentPiAuthCacheKey(model)
	if key.piPath != "" {
		checkedAt := time.Now()
		tokenValidTo := checkedAt.Add(expiryReq)
		ttlUntil := checkedAt.Add(piAuthCacheTTL)
		if exp, ok := parsePiAuthExpiry(r.ExpiresAt); ok {
			if exp.After(tokenValidTo) {
				tokenValidTo = exp
			}
			if margin := exp.Sub(checkedAt) - expiryReq; margin > 0 && margin < piAuthCacheTTL {
				ttlUntil = checkedAt.Add(margin)
			}
		}
		piAuthCache[key] = piAuthCacheEntry{
			ttlUntil:     ttlUntil,
			tokenValidTo: tokenValidTo,
			isOAuth:      true,
		}
	}
	return nil
}

func runPiAuth(r *Run, ctx context.Context, model string, minutes float64, pHash string) error {
	sp := r.startSubphase("piAuth", spanMeta{Model: model, PromptHash: pHash})
	err := piAuth(ctx, model, minutes)
	extra := map[string]any{"ok": err == nil}
	if err != nil {
		extra["err"] = err.Error()
	}
	sp.end(extra)
	return err
}

func parsePiTurnUsage(raw json.RawMessage) (in, out, cacheCreate, cacheRead int, cost float64, ok bool) {
	if len(raw) == 0 {
		return 0, 0, 0, 0, 0, false
	}
	var u struct {
		InputTokens         *float64 `json:"input_tokens"`
		OutputTokens        *float64 `json:"output_tokens"`
		CacheCreationTokens *float64 `json:"cache_creation_tokens"`
		CacheReadTokens     *float64 `json:"cache_read_tokens"`
		Cost                struct {
			Total *float64 `json:"total"`
		} `json:"cost"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return 0, 0, 0, 0, 0, false
	}
	in, okIn := validIntToken(u.InputTokens)
	out, okOut := validIntToken(u.OutputTokens)
	cacheCreate, okCC := validIntToken(u.CacheCreationTokens)
	cacheRead, okCR := validIntToken(u.CacheReadTokens)
	if !okIn || !okOut || !okCC || !okCR || u.Cost.Total == nil || !finiteNonnegative(*u.Cost.Total) {
		return 0, 0, 0, 0, 0, false
	}
	return in, out, cacheCreate, cacheRead, *u.Cost.Total, true
}

func validIntToken(p *float64) (int, bool) {
	if p == nil {
		return 0, false
	}
	v := *p
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Trunc(v) != v || v > float64(math.MaxInt) {
		return 0, false
	}
	return int(v), true
}

func firstNonNilErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
