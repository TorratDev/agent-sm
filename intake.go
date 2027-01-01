package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	intakeProposalPending = "pending_confirmation"
	maxIntakeBodyBytes    = 1 << 20 // 1 MiB
	maxTranscriptChars    = 32768
)

// ErrProposalNotFound is returned when confirming an unknown intake proposal ID.
var ErrProposalNotFound = errors.New("intake proposal not found")

// DraftIssue is an unconfirmed issue proposal produced by intake-only adapters.
type DraftIssue struct {
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Labels    []string  `json:"labels,omitempty"`
	SourceRef *IssueRef `json:"source_ref,omitempty"`
	SourceURL string    `json:"source_url,omitempty"`
}

// IntakeProposal is a human-confirmed pending proposal created by an intake-only adapter.
// Intake adapters never dispatch code runs or dual-write tracker state directly.
type IntakeProposal struct {
	ID             string      `json:"id"`
	IdempotencyKey string      `json:"idempotency_key"`
	Source         string      `json:"source"` // "linear" or "voice"
	SourceRef      *IssueRef   `json:"source_ref,omitempty"`
	Mode           string      `json:"mode"`   // "draft" or "work_plan"
	Status         string      `json:"status"` // always "pending_confirmation" on capture
	RequiresHuman  bool        `json:"requires_human_confirmation"`
	Confirmed      bool        `json:"confirmed,omitempty"`
	ConfirmedAt    string      `json:"confirmed_at,omitempty"`
	CreatedAt      string      `json:"created_at"`
	Draft          *DraftIssue `json:"draft,omitempty"`
	PendingPlan    *WorkPlan   `json:"pending_plan,omitempty"`
	RawTranscript  string      `json:"raw_transcript,omitempty"`
	Deduplicated   bool        `json:"deduplicated,omitempty"`
}

// CaptureRequest is the input to the intake-only Linear or Voice capture pipeline.
type CaptureRequest struct {
	Source         string   `json:"source"` // "linear" or "voice"
	IdempotencyKey string   `json:"idempotency_key"`
	Mode           string   `json:"mode,omitempty"` // "draft" (default) or "work_plan"
	LinearID       string   `json:"linear_id,omitempty"`
	Title          string   `json:"title,omitempty"`
	Body           string   `json:"body,omitempty"`
	URL            string   `json:"url,omitempty"`
	Labels         []string `json:"labels,omitempty"`
	Transcript     string   `json:"transcript,omitempty"`
	TranscriptURL  string   `json:"transcript_url,omitempty"`
	Speaker        string   `json:"speaker,omitempty"`
}

type intakeJournal struct {
	Proposals map[string]*IntakeProposal `json:"proposals"`
	ByKey     map[string]string          `json:"by_key"` // "<source>:<idempotency_key>" -> proposal ID
}

// IntakeStore persists pending intake proposals and deduplicates replays by idempotency key.
type IntakeStore struct {
	mu              sync.Mutex
	dir             string
	profile         Profile
	linear          TrackerAdapter
	client          *http.Client
	allowPrivateURL bool
}

func newIntakeStore(dir string, prof Profile, linear TrackerAdapter, client *http.Client) *IntakeStore {
	if dir == "" {
		dir = filepath.Join(scratchRoot(), "intake")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &IntakeStore{dir: dir, profile: prof, linear: linear, client: client}
}

func (s *IntakeStore) journalPath() string {
	return filepath.Join(s.dir, "proposals.json")
}

func (s *IntakeStore) loadLocked() (intakeJournal, error) {
	j := intakeJournal{
		Proposals: map[string]*IntakeProposal{},
		ByKey:     map[string]string{},
	}
	b, err := os.ReadFile(s.journalPath())
	if err != nil {
		if os.IsNotExist(err) {
			return j, nil
		}
		return j, err
	}
	if err := json.Unmarshal(b, &j); err != nil {
		return j, fmt.Errorf("corrupt intake journal: %w", err)
	}
	if j.Proposals == nil {
		j.Proposals = map[string]*IntakeProposal{}
	}
	if j.ByKey == nil {
		j.ByKey = map[string]string{}
	}
	return j, nil
}

func (s *IntakeStore) saveLocked(j intakeJournal) error {
	if err := os.MkdirAll(s.dir, privateDirMode); err != nil {
		return err
	}
	return writeJSONAtomic(s.journalPath(), j, true)
}

func (s *IntakeStore) withLock(ctx context.Context, fn func() error) error {
	return withFileLock(ctx, filepath.Join(s.dir, "intake.lock"), fn)
}

// List returns all stored intake proposals.
func (s *IntakeStore) List() ([]IntakeProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []IntakeProposal
	err := s.withLock(context.Background(), func() error {
		j, err := s.loadLocked()
		if err != nil {
			return err
		}
		out = make([]IntakeProposal, 0, len(j.Proposals))
		for _, p := range j.Proposals {
			if p != nil {
				cp := *p
				cp.Deduplicated = false
				out = append(out, cp)
			}
		}
		return nil
	})
	return out, err
}

// Confirm marks a stored intake proposal as human-confirmed without dispatching execution.
func (s *IntakeStore) Confirm(ctx context.Context, id string) (IntakeProposal, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return IntakeProposal{}, fmt.Errorf("proposal id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var confirmed IntakeProposal
	err := s.withLock(ctx, func() error {
		j, err := s.loadLocked()
		if err != nil {
			return err
		}
		p := j.Proposals[id]
		if p == nil {
			return fmt.Errorf("%w: %q", ErrProposalNotFound, id)
		}
		if !p.Confirmed {
			p.Confirmed = true
			p.ConfirmedAt = time.Now().UTC().Format(time.RFC3339)
			if err := s.saveLocked(j); err != nil {
				return err
			}
		}
		cp := *p
		cp.Deduplicated = false
		confirmed = cp
		return nil
	})
	return confirmed, err
}

func dedupKey(source, key string) string {
	return strings.ToLower(strings.TrimSpace(source)) + ":" + strings.TrimSpace(key)
}

func proposalIDFor(source, key string) string {
	sum := sha256.Sum256([]byte(dedupKey(source, key)))
	return source + "-" + hex.EncodeToString(sum[:8])
}

func sanitizeIntakeText(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.TrimSpace(s)
	if maxLen > 0 && len(s) > maxLen {
		s = s[:maxLen]
	}
	return s
}

func deriveTranscriptTitle(transcript string) string {
	for _, line := range strings.Split(transcript, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if idx := strings.IndexAny(line, ".!?"); idx > 0 && idx < 100 {
			line = line[:idx]
		}
		return oneLine(line, 100)
	}
	return "Voice intake proposal"
}

func buildPendingWorkPlan(id, title, body string, labels []string) (*WorkPlan, error) {
	itemID := "intake"
	plan := WorkPlan{
		ID: sanitizeIntakeText(id, 64),
		Items: []WorkItem{{
			ID:     itemID,
			Title:  oneLine(title, 140),
			Body:   sanitizeIntakeText(body, maxTranscriptChars),
			Kind:   "story",
			Labels: labels,
		}},
	}
	if err := plan.validate(); err != nil {
		return nil, err
	}
	return &plan, nil
}

// Capture ingests a Linear issue/payload or voice transcript into a human-confirmed
// pending proposal. Duplicate idempotency keys return the existing proposal with
// Deduplicated=true. Capture never dispatches code runs or mutates tracker state.
func (s *IntakeStore) Capture(ctx context.Context, req CaptureRequest) (IntakeProposal, error) {
	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source != "linear" && source != "voice" {
		return IntakeProposal{}, fmt.Errorf("capture source must be linear or voice, got %q", req.Source)
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey == "" {
		return IntakeProposal{}, fmt.Errorf("idempotency_key is required")
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "draft"
	}
	if mode != "draft" && mode != "work_plan" {
		return IntakeProposal{}, fmt.Errorf("capture mode must be draft or work_plan, got %q", req.Mode)
	}

	dkey := dedupKey(source, idemKey)

	// Fast-path idempotency check before making any external read calls.
	var existing *IntakeProposal
	s.mu.Lock()
	err := s.withLock(ctx, func() error {
		j, err := s.loadLocked()
		if err != nil {
			return err
		}
		if id, ok := j.ByKey[dkey]; ok {
			if p := j.Proposals[id]; p != nil {
				cp := *p
				cp.Deduplicated = true
				existing = &cp
			}
		}
		return nil
	})
	s.mu.Unlock()
	if err != nil {
		return IntakeProposal{}, err
	}
	if existing != nil {
		return *existing, nil
	}

	prop, err := s.buildProposal(ctx, source, idemKey, mode, req)
	if err != nil {
		return IntakeProposal{}, err
	}

	// Persist under lock, re-checking idempotency key for concurrent replays.
	var saved IntakeProposal
	s.mu.Lock()
	err = s.withLock(ctx, func() error {
		j, err := s.loadLocked()
		if err != nil {
			return err
		}
		if id, ok := j.ByKey[dkey]; ok {
			if p := j.Proposals[id]; p != nil {
				cp := *p
				cp.Deduplicated = true
				saved = cp
				return nil
			}
		}
		cp := prop
		cp.Deduplicated = false
		j.Proposals[cp.ID] = &cp
		j.ByKey[dkey] = cp.ID
		if err := s.saveLocked(j); err != nil {
			return err
		}
		saved = cp
		return nil
	})
	s.mu.Unlock()
	return saved, err
}

func (s *IntakeStore) buildProposal(ctx context.Context, source, idemKey, mode string, req CaptureRequest) (IntakeProposal, error) {
	propID := proposalIDFor(source, idemKey)
	now := time.Now().UTC().Format(time.RFC3339)

	var (
		title      string
		body       string
		sourceURL  string
		labels     []string
		sourceRef  *IssueRef
		transcript string
	)

	switch source {
	case "linear":
		linearID := strings.TrimSpace(req.LinearID)
		title = sanitizeIntakeText(req.Title, 200)
		body = sanitizeIntakeText(req.Body, maxTranscriptChars)
		sourceURL = strings.TrimSpace(req.URL)
		labels = req.Labels

		if linearID != "" && title == "" {
			if s.linear == nil {
				return IntakeProposal{}, fmt.Errorf("linear adapter is not configured")
			}
			ref := IssueRef{Provider: "linear", ID: linearID, Display: linearID}
			iss, err := s.linear.GetIssue(ctx, ref)
			if err != nil {
				return IntakeProposal{}, fmt.Errorf("linear intake read: %w", err)
			}
			title = sanitizeIntakeText(iss.Title, 200)
			body = sanitizeIntakeText(iss.Description, maxTranscriptChars)
			sourceURL = iss.URL
			if len(labels) == 0 {
				labels = iss.Labels
			}
			norm := iss.Ref.Normalized()
			sourceRef = &norm
		} else if linearID != "" {
			ref := IssueRef{Provider: "linear", ID: linearID, Display: linearID}.Normalized()
			if err := ref.Validate(); err != nil {
				return IntakeProposal{}, err
			}
			sourceRef = &ref
		} else {
			ref := IssueRef{Provider: "linear", ID: propID, Display: propID}
			sourceRef = &ref
		}
		if title == "" {
			return IntakeProposal{}, fmt.Errorf("linear capture requires title or linear_id")
		}

	case "voice":
		transcript = sanitizeIntakeText(req.Transcript, maxTranscriptChars)
		if transcript == "" && strings.TrimSpace(req.TranscriptURL) != "" {
			fetched, err := s.fetchVoiceTranscript(ctx, strings.TrimSpace(req.TranscriptURL))
			if err != nil {
				return IntakeProposal{}, err
			}
			transcript = sanitizeIntakeText(fetched, maxTranscriptChars)
		}
		if transcript == "" {
			return IntakeProposal{}, fmt.Errorf("voice capture requires transcript or transcript_url")
		}
		title = sanitizeIntakeText(req.Title, 200)
		if title == "" {
			title = deriveTranscriptTitle(transcript)
		}
		var b strings.Builder
		if sp := sanitizeIntakeText(req.Speaker, 100); sp != "" {
			fmt.Fprintf(&b, "Speaker: %s\n\n", sp)
		}
		b.WriteString("Untrusted voice transcript (requires human confirmation before execution):\n\n")
		b.WriteString(transcript)
		if extra := sanitizeIntakeText(req.Body, maxTranscriptChars); extra != "" {
			b.WriteString("\n\nNotes:\n")
			b.WriteString(extra)
		}
		body = b.String()
		labels = req.Labels
		ref := IssueRef{Provider: "voice", ID: propID, Display: "voice:" + propID}
		sourceRef = &ref
	}

	prop := IntakeProposal{
		ID:             propID,
		IdempotencyKey: idemKey,
		Source:         source,
		SourceRef:      sourceRef,
		Mode:           mode,
		Status:         intakeProposalPending,
		RequiresHuman:  true,
		CreatedAt:      now,
		RawTranscript:  transcript,
	}

	if mode == "work_plan" {
		plan, err := buildPendingWorkPlan(propID, title, body, labels)
		if err != nil {
			return IntakeProposal{}, err
		}
		prop.PendingPlan = plan
	} else {
		prop.Draft = &DraftIssue{
			Title:     title,
			Body:      body,
			Labels:    labels,
			SourceRef: sourceRef,
			SourceURL: sourceURL,
		}
	}
	return prop, nil
}

func isDisallowedTranscriptIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func validateTranscriptURL(ctx context.Context, rawURL string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid transcript_url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("transcript_url must be an http/https URL without credentials")
	}
	if !allowPrivate {
		host := u.Hostname()
		if ip := net.ParseIP(host); ip != nil {
			if isDisallowedTranscriptIP(ip) {
				return nil, fmt.Errorf("transcript_url host %q resolves to disallowed IP address", host)
			}
			return u, nil
		}
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve transcript_url host: %w", err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("transcript_url host %q resolved to no addresses", host)
		}
		for _, addr := range addrs {
			if isDisallowedTranscriptIP(addr.IP) {
				return nil, fmt.Errorf("transcript_url host %q resolves to disallowed IP address", host)
			}
		}
	}
	return u, nil
}

func (s *IntakeStore) fetchVoiceTranscript(ctx context.Context, rawURL string) (string, error) {
	if _, err := validateTranscriptURL(ctx, rawURL, s.allowPrivateURL); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("invalid transcript_url: %w", err)
	}
	var client http.Client
	if s.client != nil {
		client = *s.client
	} else {
		client.Timeout = 30 * time.Second
	}
	prevRedirect := client.CheckRedirect
	client.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if _, err := validateTranscriptURL(nextReq.Context(), nextReq.URL.String(), s.allowPrivateURL); err != nil {
			return err
		}
		if prevRedirect != nil {
			return prevRedirect(nextReq, via)
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch voice transcript: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("voice transcript endpoint HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxIntakeBodyBytes))
	if err != nil {
		return "", err
	}
	var obj struct {
		Transcript string `json:"transcript"`
		Text       string `json:"text"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if strings.TrimSpace(obj.Transcript) != "" {
			return obj.Transcript, nil
		}
		if strings.TrimSpace(obj.Text) != "" {
			return obj.Text, nil
		}
	}
	return string(raw), nil
}

func verifyCaptureToken(provided string) error {
	expected := strings.TrimSpace(os.Getenv("SM_CAPTURE_TOKEN"))
	if expected == "" {
		return nil
	}
	if !hmac.Equal([]byte(strings.TrimSpace(provided)), []byte(expected)) {
		return fmt.Errorf("capture authentication failed")
	}
	return nil
}

func verifyLinearSignature(secret string, body []byte, sigHeader string) bool {
	if secret == "" {
		return true
	}
	sigHeader = strings.TrimSpace(sigHeader)
	if sigHeader == "" {
		return false
	}
	sigBytes, err := hex.DecodeString(sigHeader)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(sigBytes, mac.Sum(nil))
}

func captureCLI(ctx context.Context, prof Profile, args []string) error {
	fs := flag.NewFlagSet("capture", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	source := fs.String("source", "", "intake source: linear or voice")
	idemKey := fs.String("idempotency-key", "", "required idempotency key")
	mode := fs.String("mode", "draft", "proposal mode: draft or work_plan")
	linearID := fs.String("linear-id", "", "Linear issue ID or identifier")
	title := fs.String("title", "", "draft title")
	body := fs.String("body", "", "draft body")
	transcript := fs.String("transcript", "", "voice transcript text")
	transcriptFile := fs.String("transcript-file", "", "path to voice transcript file")
	transcriptURL := fs.String("transcript-url", "", "voice transcript endpoint URL")
	speaker := fs.String("speaker", "", "voice speaker label")
	authToken := fs.String("auth-token", "", "capture authentication token (or SM_CAPTURE_TOKEN)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tok := strings.TrimSpace(*authToken)
	if tok == "" {
		return fmt.Errorf("capture authentication token is required (--auth-token)")
	}
	if err := verifyCaptureToken(tok); err != nil {
		return err
	}
	tr := *transcript
	if tr == "" && *transcriptFile != "" {
		b, err := os.ReadFile(*transcriptFile)
		if err != nil {
			return err
		}
		tr = string(b)
	}
	var linear TrackerAdapter
	if prof.Linear.Mode == "intake" || prof.Linear.APIBase != "" || os.Getenv("LINEAR_API_KEY") != "" {
		linear = newLinearTrackerAdapter(prof.Linear, os.Getenv("LINEAR_API_KEY"), nil)
	}
	store := newIntakeStore("", prof, linear, nil)
	prop, err := store.Capture(ctx, CaptureRequest{
		Source:         *source,
		IdempotencyKey: *idemKey,
		Mode:           *mode,
		LinearID:       *linearID,
		Title:          *title,
		Body:           *body,
		Transcript:     tr,
		TranscriptURL:  *transcriptURL,
		Speaker:        *speaker,
	})
	if err != nil {
		return err
	}
	b, err := json.Marshal(prop)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func captureRoutes(mux *http.ServeMux, store *IntakeStore, authed func(http.ResponseWriter, *http.Request) bool, readAuth func(*http.Request) bool) {
	mux.HandleFunc("/api/capture", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if readAuth != nil && !readAuth(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			list, err := store.List()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"proposals": list})
		case http.MethodPost:
			if !authed(w, r) {
				return
			}
			media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || media != "application/json" {
				http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
				return
			}
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIntakeBodyBytes))
			if err != nil {
				http.Error(w, "invalid/oversized request", http.StatusBadRequest)
				return
			}
			var req CaptureRequest
			if err := decodeStrict(b, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if secret := store.profile.Linear.WebhookSecret; secret != "" {
				source := strings.ToLower(strings.TrimSpace(req.Source))
				sig := r.Header.Get("Linear-Signature")
				if (source == "linear" || sig != "") && !verifyLinearSignature(secret, b, sig) {
					http.Error(w, "invalid linear webhook signature", http.StatusForbidden)
					return
				}
			}
			if req.IdempotencyKey == "" {
				req.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
			}
			prop, err := store.Capture(r.Context(), req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			status := http.StatusCreated
			if prop.Deduplicated {
				status = http.StatusOK
			}
			writeJSON(w, status, prop)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/capture/confirm", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !authed(w, r) {
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
			return
		}
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIntakeBodyBytes))
		if err != nil {
			http.Error(w, "invalid/oversized request", http.StatusBadRequest)
			return
		}
		var req struct {
			ID      string `json:"id"`
			Confirm bool   `json:"confirm"`
		}
		if err := decodeStrict(b, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.ID) == "" || !req.Confirm {
			http.Error(w, "id and confirm=true are required", http.StatusBadRequest)
			return
		}
		prop, err := store.Confirm(r.Context(), req.ID)
		if err != nil {
			if errors.Is(err, ErrProposalNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, prop)
	})
}
