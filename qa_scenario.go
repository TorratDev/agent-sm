package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	defaultQAScenarioImage  = "agent-sm-qa:pinned"
	defaultQATimeoutSeconds = 60
	maxQATimeoutSeconds     = 600
	defaultQAMaxArtifact    = 1 << 20  // 1 MiB
	maxQAMaxArtifact        = 16 << 20 // 16 MiB
	minQAMaxArtifact        = 1024
	maxQAActions            = 50
	maxQAAssertions         = 50
)

// QAAction is one ordered deterministic step in a QA scenario.
type QAAction struct {
	Type           string `json:"type"` // navigate | click | fill | wait | press | assert
	Selector       string `json:"selector,omitempty"`
	Value          string `json:"value,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// QAAssertion is one deterministic check evaluated after actions complete.
type QAAssertion struct {
	Kind     string `json:"kind"` // status | text_contains | text_equals | element_exists | json_field | exit_code
	Target   string `json:"target,omitempty"`
	Expected string `json:"expected"`
}

// QAScenario defines a bounded, opt-in QA scenario executed in a disposable container.
type QAScenario struct {
	Name             string        `json:"name"`
	Enabled          bool          `json:"enabled"`
	Image            string        `json:"image,omitempty"`
	NetworkMode      string        `json:"network_mode,omitempty"` // none | closed | proxy-allowlist
	Allowlist        []string      `json:"allowlist,omitempty"`
	ProxyURL         string        `json:"proxy_url,omitempty"`
	StartCmd         string        `json:"start_cmd,omitempty"`
	FixtureCmd       string        `json:"fixture_cmd,omitempty"`
	TargetURL        string        `json:"target_url"`
	Actions          []QAAction    `json:"actions,omitempty"`
	Assertions       []QAAssertion `json:"assertions"`
	TimeoutSeconds   int           `json:"timeout_seconds,omitempty"`
	MaxArtifactBytes int64         `json:"max_artifact_bytes,omitempty"`
	RedactPatterns   []string      `json:"redact_patterns,omitempty"`
}

// QAAssertionResult records the deterministic outcome of a single QAAssertion.
type QAAssertionResult struct {
	Assertion QAAssertion `json:"assertion"`
	Passed    bool        `json:"passed"`
	Actual    string      `json:"actual,omitempty"`
	Message   string      `json:"message,omitempty"`
}

// QAArtifact records a captured, size-capped, redacted screenshot or trace artifact.
type QAArtifact struct {
	Kind      string `json:"kind"` // screenshot | trace | log
	Name      string `json:"name"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	Truncated bool   `json:"truncated,omitempty"`
	Redacted  bool   `json:"redacted,omitempty"`
	SHA256    string `json:"sha256"`
}

// QAScenarioResult is the structured evidence produced by running a QAScenario.
// Visual artifacts are advisory-only; deterministic assertions determine Passed,
// and CanAutoMerge is always false.
type QAScenarioResult struct {
	Scenario           string              `json:"scenario"`
	Passed             bool                `json:"passed"`
	VisualAdvisoryOnly bool                `json:"visual_advisory_only"`
	NetworkMode        string              `json:"network_mode"`
	ContainerImage     string              `json:"container_image"`
	DurationMS         int64               `json:"duration_ms"`
	Assertions         []QAAssertionResult `json:"assertions"`
	Artifacts          []QAArtifact        `json:"artifacts,omitempty"`
	Summary            string              `json:"summary"`
	Err                string              `json:"err,omitempty"`
}

// CanAutoMerge always returns false: QA visual/scenario evidence feeds Check/Review
// and never authorizes auto-merging on visual judgment alone.
func (r QAScenarioResult) CanAutoMerge() bool {
	return false
}

func (s QAScenario) effectiveImage() string {
	if strings.TrimSpace(s.Image) != "" {
		return strings.TrimSpace(s.Image)
	}
	return defaultQAScenarioImage
}

func (s QAScenario) effectiveNetworkMode() string {
	if strings.TrimSpace(s.NetworkMode) == "" {
		return "none"
	}
	return strings.TrimSpace(s.NetworkMode)
}

func (s QAScenario) effectiveTimeout() time.Duration {
	if s.TimeoutSeconds <= 0 {
		return defaultQATimeoutSeconds * time.Second
	}
	return time.Duration(s.TimeoutSeconds) * time.Second
}

func (s QAScenario) effectiveMaxArtifactBytes() int64 {
	if s.MaxArtifactBytes <= 0 {
		return defaultQAMaxArtifact
	}
	return s.MaxArtifactBytes
}

// Validate enforces all bounds on a QAScenario contract.
func (s QAScenario) Validate() error {
	if !localID.MatchString(s.Name) {
		return fmt.Errorf("qa scenario name %q must match %s", s.Name, localID.String())
	}
	img := s.effectiveImage()
	if strings.ContainsAny(img, " \t\r\n") {
		return fmt.Errorf("qa scenario %q: invalid container image %q", s.Name, img)
	}
	netMode := s.effectiveNetworkMode()
	switch netMode {
	case "none", "closed":
		if len(s.Allowlist) > 0 {
			return fmt.Errorf("qa scenario %q: allowlist is forbidden when network_mode=%s", s.Name, netMode)
		}
		if strings.TrimSpace(s.ProxyURL) != "" {
			return fmt.Errorf("qa scenario %q: proxy_url is forbidden when network_mode=%s", s.Name, netMode)
		}
	case "proxy-allowlist":
		if len(s.Allowlist) == 0 {
			return fmt.Errorf("qa scenario %q: proxy-allowlist requires at least one allowlist entry", s.Name)
		}
	default:
		return fmt.Errorf("qa scenario %q: network_mode must be none, closed, or proxy-allowlist (got %q)", s.Name, s.NetworkMode)
	}
	u, err := url.Parse(s.TargetURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("qa scenario %q: target_url %q must be an http/https URL", s.Name, s.TargetURL)
	}
	if netMode == "none" || netMode == "closed" {
		host := strings.ToLower(u.Hostname())
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return fmt.Errorf("qa scenario %q: closed/none network requires loopback target_url, got %q", s.Name, host)
		}
	}
	if len(s.Actions) > maxQAActions {
		return fmt.Errorf("qa scenario %q: actions count %d exceeds max %d", s.Name, len(s.Actions), maxQAActions)
	}
	for i, a := range s.Actions {
		switch a.Type {
		case "navigate", "click", "fill", "wait", "press", "assert":
		default:
			return fmt.Errorf("qa scenario %q: actions[%d].type %q is invalid", s.Name, i, a.Type)
		}
		if a.TimeoutSeconds < 0 || a.TimeoutSeconds > maxQATimeoutSeconds {
			return fmt.Errorf("qa scenario %q: actions[%d].timeout_seconds out of range", s.Name, i)
		}
	}
	if len(s.Assertions) == 0 || len(s.Assertions) > maxQAAssertions {
		return fmt.Errorf("qa scenario %q: assertions count %d must be between 1 and %d", s.Name, len(s.Assertions), maxQAAssertions)
	}
	for i, a := range s.Assertions {
		switch a.Kind {
		case "status", "text_contains", "text_equals", "element_exists", "json_field", "exit_code":
		default:
			return fmt.Errorf("qa scenario %q: assertions[%d].kind %q is invalid", s.Name, i, a.Kind)
		}
	}
	if s.TimeoutSeconds < 0 || s.TimeoutSeconds > maxQATimeoutSeconds {
		return fmt.Errorf("qa scenario %q: timeout_seconds %d must be between 0 and %d", s.Name, s.TimeoutSeconds, maxQATimeoutSeconds)
	}
	if s.MaxArtifactBytes != 0 && (s.MaxArtifactBytes < minQAMaxArtifact || s.MaxArtifactBytes > maxQAMaxArtifact) {
		return fmt.Errorf("qa scenario %q: max_artifact_bytes %d must be between %d and %d", s.Name, s.MaxArtifactBytes, minQAMaxArtifact, maxQAMaxArtifact)
	}
	for i, pat := range s.RedactPatterns {
		if _, err := regexp.Compile(pat); err != nil {
			return fmt.Errorf("qa scenario %q: invalid redact_patterns[%d]: %w", s.Name, i, err)
		}
	}
	return nil
}

// qaSandboxEnv returns an allowlisted environment with zero host/tracker/provider credentials.
func qaSandboxEnv(p Profile) []string {
	var env []string
	for _, e := range sandboxEnv(p) {
		k, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(k, "SM_") {
			continue
		}
		env = append(env, e)
	}
	return env
}

// qaContainerArgs builds the podman run arguments for executing a QAScenario in a disposable
// pinned container with closed or proxy-allowlisted network and zero host/tracker credentials.
func qaContainerArgs(scenario QAScenario, repo, artifactDir, containerName string) ([]string, error) {
	if err := scenario.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(containerName) == "" {
		containerName = "agent-sm-qa-" + rand.Text()
	}
	netMode := scenario.effectiveNetworkMode()
	args := []string{
		"run", "--rm", "--init",
		"--name", containerName,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=256m",
	}
	if netMode == "none" || netMode == "closed" {
		args = append(args, "--network=none")
	}
	args = append(args,
		"-v", repo+":/work:ro",
		"-w", "/work",
		"-v", artifactDir+":/qa-artifacts:rw",
		"-e", "QA_SCENARIO_NAME="+scenario.Name,
		"-e", "QA_TARGET_URL="+scenario.TargetURL,
		"-e", "QA_ARTIFACT_DIR=/qa-artifacts",
	)
	if netMode == "proxy-allowlist" {
		if scenario.ProxyURL != "" {
			args = append(args, "-e", "HTTP_PROXY="+scenario.ProxyURL, "-e", "HTTPS_PROXY="+scenario.ProxyURL)
		}
		args = append(args, "-e", "QA_NETWORK_ALLOWLIST="+strings.Join(scenario.Allowlist, ","))
	}
	args = append(args, scenario.effectiveImage(), "sh", "-lc", buildQAContainerScript(scenario))
	return args, nil
}

func buildQAContainerScript(s QAScenario) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	if strings.TrimSpace(s.FixtureCmd) != "" {
		b.WriteString(s.FixtureCmd)
		b.WriteByte('\n')
	}
	if strings.TrimSpace(s.StartCmd) != "" {
		b.WriteString(s.StartCmd)
		b.WriteString(" &\nSERVER_PID=$!\ntrap 'kill $SERVER_PID 2>/dev/null || true' EXIT\n")
	}
	b.WriteString("if command -v agent-sm-qa-driver >/dev/null 2>&1; then\n  exec agent-sm-qa-driver\nelse\n  echo \"agent-sm-qa-driver not installed in QA image\" >&2\n  exit 127\nfi\n")
	return b.String()
}

type qaDriverResults struct {
	StatusCode int             `json:"status_code"`
	Body       string          `json:"body"`
	ExitCode   int             `json:"exit_code"`
	Elements   map[string]bool `json:"elements"`
}

func finalizeQAScenarioResult(scenario QAScenario, artifactDir string, output []byte, runErr error, durationMS int64) (QAScenarioResult, error) {
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	drv := qaDriverResults{
		Body:     string(output),
		ExitCode: exitCode,
	}
	if b, err := os.ReadFile(filepath.Join(artifactDir, "results.json")); err == nil {
		var parsed qaDriverResults
		if json.Unmarshal(b, &parsed) == nil {
			drv = parsed
		}
	}
	assertions, assertionsPassed := evaluateDeterministicAssertions(scenario.Assertions, drv.StatusCode, drv.Body, drv.ExitCode, drv.Elements)

	res := QAScenarioResult{
		Scenario:           scenario.Name,
		VisualAdvisoryOnly: true,
		NetworkMode:        scenario.effectiveNetworkMode(),
		ContainerImage:     scenario.effectiveImage(),
		DurationMS:         durationMS,
		Assertions:         assertions,
	}
	traceArt, traceErr := captureQAArtifact("trace", "container.log", filepath.Join(artifactDir, "container.log"), output, scenario.effectiveMaxArtifactBytes(), scenario.RedactPatterns)
	if traceErr == nil {
		res.Artifacts = append(res.Artifacts, traceArt)
	}
	if runErr != nil {
		res.Passed = false
		res.Err = runErr.Error()
		res.Summary = fmt.Sprintf("QA scenario %s failed in container: %v", scenario.Name, runErr)
		return res, runErr
	}
	res.Passed = assertionsPassed
	if assertionsPassed {
		res.Summary = fmt.Sprintf("QA scenario %s passed (%d assertions)", scenario.Name, len(scenario.Assertions))
	} else {
		res.Summary = fmt.Sprintf("QA scenario %s failed deterministic assertions (%d assertions)", scenario.Name, len(scenario.Assertions))
	}
	return res, nil
}

// QAContainerRunner executes a validated QAScenario inside an isolated container runtime.
type QAContainerRunner interface {
	RunScenario(ctx context.Context, profile Profile, repo, artifactDir string, scenario QAScenario) (QAScenarioResult, error)
}

type podmanQAContainerRunner struct{}

func (podmanQAContainerRunner) RunScenario(ctx context.Context, profile Profile, repo, artifactDir string, scenario QAScenario) (QAScenarioResult, error) {
	if err := scenario.Validate(); err != nil {
		return QAScenarioResult{}, err
	}
	if err := os.MkdirAll(artifactDir, privateDirMode); err != nil {
		return QAScenarioResult{}, err
	}
	start := time.Now()
	timeoutCtx, cancel := context.WithTimeout(ctx, scenario.effectiveTimeout())
	defer cancel()

	name := "agent-sm-qa-" + rand.Text()
	args, err := qaContainerArgs(scenario, repo, artifactDir, name)
	if err != nil {
		return QAScenarioResult{}, err
	}
	cmd := process(timeoutCtx, repo, "podman", args...)
	cmd.Env = qaSandboxEnv(profile)
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		_ = exec.Command("podman", "rm", "-f", name).Run()
		return kill()
	}
	var out boundedOutput
	out.limit = 1 << 20
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	return finalizeQAScenarioResult(scenario, artifactDir, out.Bytes(), err, time.Since(start).Milliseconds())
}

var defaultSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9_]{8,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{8,}`),
	regexp.MustCompile(`glpat-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`ATATT[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._-]{8,}`),
	regexp.MustCompile(`(?i)(api_key|apikey|token|secret|password)=[^\s&"']+`),
}

// redactQABytes replaces known secret patterns and custom redact patterns with [REDACTED].
func redactQABytes(data []byte, extraPatterns []string) ([]byte, bool, error) {
	redacted := false
	out := data
	for _, re := range defaultSecretPatterns {
		if re.Match(out) {
			redacted = true
			out = re.ReplaceAll(out, []byte("[REDACTED]"))
		}
	}
	for _, pat := range extraPatterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, false, err
		}
		if re.Match(out) {
			redacted = true
			out = re.ReplaceAll(out, []byte("[REDACTED]"))
		}
	}
	return out, redacted, nil
}

// captureQAArtifact redacts, size-caps, hashes, and writes a QA artifact to disk.
func captureQAArtifact(kind, name, path string, data []byte, maxBytes int64, extraPatterns []string) (QAArtifact, error) {
	if maxBytes <= 0 {
		maxBytes = defaultQAMaxArtifact
	}
	cleaned, redacted, err := redactQABytes(data, extraPatterns)
	if err != nil {
		return QAArtifact{}, err
	}
	truncated := false
	if int64(len(cleaned)) > maxBytes {
		marker := []byte("\n[TRUNCATED]")
		limit := maxBytes - int64(len(marker))
		if limit < 0 {
			limit = 0
		}
		cleaned = append(bytes.Clone(cleaned[:limit]), marker...)
		if int64(len(cleaned)) > maxBytes {
			cleaned = cleaned[:maxBytes]
		}
		truncated = true
	}
	if err := writeFileAtomic(path, cleaned, privateFileMode); err != nil {
		return QAArtifact{}, err
	}
	sum := sha256.Sum256(cleaned)
	return QAArtifact{
		Kind:      kind,
		Name:      name,
		Path:      path,
		Bytes:     int64(len(cleaned)),
		Truncated: truncated,
		Redacted:  redacted,
		SHA256:    hex.EncodeToString(sum[:]),
	}, nil
}

// runQAScenarios executes all enabled QA scenarios outside Runner.next(), using the given runner.
func runQAScenarios(ctx context.Context, profile Profile, repo, artifactRoot string, runner QAContainerRunner) ([]QAScenarioResult, bool) {
	if runner == nil {
		runner = podmanQAContainerRunner{}
	}
	var results []QAScenarioResult
	allPassed := true
	for _, sc := range profile.QAScenarios {
		if !sc.Enabled {
			continue
		}
		scDir := filepath.Join(artifactRoot, "qa", sc.Name)
		res, err := runner.RunScenario(ctx, profile, repo, scDir, sc)
		if err != nil && res.Err == "" {
			res.Err = err.Error()
		}
		if !res.Passed || err != nil {
			allPassed = false
		}
		results = append(results, res)
	}
	return results, allPassed
}

// FormatQAEvidenceForReview formats structured QA evidence for Check/Review consumption.
// It explicitly notes that visual artifacts are advisory only and never authorize auto-merge.
func FormatQAEvidenceForReview(results []QAScenarioResult) string {
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## QA Scenario Evidence (Visual Advisory Only; Deterministic Assertions Required)\n")
	for _, r := range results {
		status := "FAIL"
		if r.Passed {
			status = "PASS"
		}
		fmt.Fprintf(&b, "- Scenario %q [%s] image=%s net=%s duration=%dms auto_merge=%v\n",
			r.Scenario, status, r.ContainerImage, r.NetworkMode, r.DurationMS, r.CanAutoMerge())
		for _, a := range r.Assertions {
			as := "FAIL"
			if a.Passed {
				as = "PASS"
			}
			fmt.Fprintf(&b, "  - Assertion %s(%s): %s (expected=%q actual=%q)\n",
				a.Assertion.Kind, a.Assertion.Target, as, a.Assertion.Expected, a.Actual)
		}
		for _, art := range r.Artifacts {
			fmt.Fprintf(&b, "  - Artifact %s (%s): %d bytes sha256=%s redacted=%v truncated=%v\n",
				art.Name, art.Kind, art.Bytes, art.SHA256, art.Redacted, art.Truncated)
		}
		if r.Err != "" {
			fmt.Fprintf(&b, "  - Error: %s\n", r.Err)
		}
	}
	return b.String()
}

func containerCheckArgs(dir, image, name, command string, env ...string) []string {
	args := []string{
		"run", "--rm", "--init", "--name", name,
		"--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--network=none",
		"-v", dir + ":/work:rw",
		"-w", "/work",
	}
	for _, e := range env {
		k, v, ok := strings.Cut(e, "=")
		if !ok || strings.Contains(k, "TOKEN") || strings.Contains(k, "KEY") || strings.Contains(k, "SECRET") {
			continue
		}
		switch k {
		case "SM_CHECK_RESULTS":
			if v != "" {
				args = append(args, "-v", v+":/check-results:rw", "-e", "SM_CHECK_RESULTS=/check-results")
			}
		case "SM_SCRATCH":
			if v != "" {
				args = append(args, "-v", v+":/scratch:rw", "-e", "SM_SCRATCH=/scratch")
			}
		default:
			args = append(args, "-e", e)
		}
	}
	return append(args, image, "sh", "-lc", command)
}

// containerCheckCommand runs a host check command inside a disposable container with zero host/tracker credentials.
func containerCheckCommand(r *Run, dir, command string, env ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.Root, time.Duration(r.Profile.TimeoutMinutes*float64(time.Minute)))
	defer cancel()
	image := r.effectiveSandbox().imageName()
	name := "agent-sm-chk-" + rand.Text()
	args := containerCheckArgs(dir, image, name, command, env...)
	cmd := process(ctx, dir, "podman", args...)
	cmd.Env = qaSandboxEnv(r.Profile)
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		_ = exec.Command("podman", "rm", "-f", name).Run()
		return kill()
	}
	output := &boundedOutput{limit: 4 << 20}
	cmd.Stdout, cmd.Stderr = output, output
	err := cmd.Run()
	return output.String(), err
}

// evaluateDeterministicAssertions evaluates QAAssertions against a deterministic payload.
func evaluateDeterministicAssertions(assertions []QAAssertion, statusCode int, body string, exitCode int, elements map[string]bool) ([]QAAssertionResult, bool) {
	results := make([]QAAssertionResult, 0, len(assertions))
	allPassed := true
	var jsonDoc map[string]any
	_ = json.Unmarshal([]byte(body), &jsonDoc)

	for _, a := range assertions {
		res := QAAssertionResult{Assertion: a}
		switch a.Kind {
		case "status":
			res.Actual = fmt.Sprintf("%d", statusCode)
			res.Passed = res.Actual == a.Expected
		case "exit_code":
			res.Actual = fmt.Sprintf("%d", exitCode)
			res.Passed = res.Actual == a.Expected
		case "text_contains":
			res.Actual = fmt.Sprintf("len=%d", len(body))
			res.Passed = strings.Contains(body, a.Expected)
		case "text_equals":
			res.Actual = body
			res.Passed = body == a.Expected
		case "element_exists":
			exists := elements[a.Target]
			res.Actual = fmt.Sprintf("%v", exists)
			res.Passed = res.Actual == a.Expected
		case "json_field":
			val, ok := jsonDoc[a.Target]
			if ok {
				res.Actual = fmt.Sprintf("%v", val)
				res.Passed = res.Actual == a.Expected
			} else {
				res.Actual = "<missing>"
				res.Passed = false
			}
		default:
			res.Passed = false
			res.Message = errors.New("unsupported assertion kind").Error()
		}
		if !res.Passed {
			allPassed = false
		}
		results = append(results, res)
	}
	return results, allPassed
}
