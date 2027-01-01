package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	issueProviderRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	issueIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	slugUnsafeRe    = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// IssueRef is the canonical provider-neutral identity of an issue or work item.
type IssueRef struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Display  string `json:"display,omitempty"`
}

// GitHubIssueRef constructs a canonical IssueRef for a GitHub integer issue.
func GitHubIssueRef(n int) IssueRef {
	if n <= 0 {
		return IssueRef{}
	}
	id := strconv.Itoa(n)
	return IssueRef{
		Provider: "github",
		ID:       id,
		Display:  "#" + id,
	}
}

// ParseIssueRef parses a string issue reference into a canonical IssueRef.
// Accepted forms:
//   - "42" or "#42" -> github:42 (#42)
//   - "github:42" or "github:#42" -> github:42 (#42)
//   - "<provider>:<id>" (e.g. "linear:ENG-123", "jira:DEMO-42", "voice:cap-1")
func ParseIssueRef(raw string) (IssueRef, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return IssueRef{}, fmt.Errorf("issue ref is required")
	}
	if strings.HasPrefix(s, "#") {
		numStr := strings.TrimPrefix(s, "#")
		n, err := strconv.Atoi(numStr)
		if err != nil || n <= 0 {
			return IssueRef{}, fmt.Errorf("invalid github issue ref %q", raw)
		}
		return GitHubIssueRef(n), nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 {
			return IssueRef{}, fmt.Errorf("github issue number must be positive, got %d", n)
		}
		return GitHubIssueRef(n), nil
	}
	prov, id, ok := strings.Cut(s, ":")
	if !ok {
		return IssueRef{}, fmt.Errorf("issue ref %q must be an integer or <provider>:<id>", raw)
	}
	prov = strings.ToLower(strings.TrimSpace(prov))
	id = strings.TrimSpace(id)
	if prov == "github" {
		id = strings.TrimPrefix(id, "#")
	}
	ref := IssueRef{Provider: prov, ID: id}.Normalized()
	if err := ref.Validate(); err != nil {
		return IssueRef{}, err
	}
	return ref, nil
}

// IsZero reports whether r has no provider and no ID.
func (r IssueRef) IsZero() bool {
	return strings.TrimSpace(r.Provider) == "" && strings.TrimSpace(r.ID) == ""
}

// Normalized returns a copy of r with canonical Provider, trimmed ID, and default Display.
func (r IssueRef) Normalized() IssueRef {
	prov := strings.ToLower(strings.TrimSpace(r.Provider))
	id := strings.TrimSpace(r.ID)
	if prov == "" && id != "" {
		if n, err := strconv.Atoi(strings.TrimPrefix(id, "#")); err == nil && n > 0 {
			prov = "github"
			id = strconv.Itoa(n)
		}
	}
	if prov == "github" {
		id = strings.TrimPrefix(id, "#")
	}
	display := strings.TrimSpace(r.Display)
	if display == "" && id != "" {
		if prov == "github" {
			display = "#" + id
		} else {
			display = id
		}
	}
	return IssueRef{
		Provider: prov,
		ID:       id,
		Display:  display,
	}
}

// Validate checks that r has a valid provider and safe, non-empty ID.
func (r IssueRef) Validate() error {
	n := r.Normalized()
	if !issueProviderRe.MatchString(n.Provider) {
		return fmt.Errorf("invalid issue provider %q", r.Provider)
	}
	if n.ID == "" || strings.Contains(n.ID, "..") || !issueIDRe.MatchString(n.ID) {
		return fmt.Errorf("invalid issue id %q", r.ID)
	}
	if n.Provider == "github" {
		num, err := strconv.Atoi(n.ID)
		if err != nil || num <= 0 {
			return fmt.Errorf("github issue id must be a positive integer, got %q", r.ID)
		}
	}
	return nil
}

// GitHubNumber returns the positive integer issue number when r is a GitHub issue.
func (r IssueRef) GitHubNumber() (int, bool) {
	n := r.Normalized()
	if n.Provider != "github" {
		return 0, false
	}
	num, err := strconv.Atoi(n.ID)
	if err != nil || num <= 0 {
		return 0, false
	}
	return num, true
}

// Key returns the canonical "<provider>:<id>" key for UI and lookup maps.
func (r IssueRef) Key() string {
	n := r.Normalized()
	if n.Provider == "" || n.ID == "" {
		return ""
	}
	return n.Provider + ":" + n.ID
}

// String returns the canonical "<provider>:<id>" representation.
func (r IssueRef) String() string {
	return r.Key()
}

// DisplayLabel returns the human-facing label (e.g. "#42" or "ENG-123").
func (r IssueRef) DisplayLabel() string {
	n := r.Normalized()
	if n.Display != "" {
		return n.Display
	}
	return n.ID
}

// JournalKey returns the management journal key: bare integer string ("42") for
// GitHub integer issues (preserving existing journal compatibility) and
// "<provider>:<id>" for all other providers.
func (r IssueRef) JournalKey() string {
	if num, ok := r.GitHubNumber(); ok {
		return strconv.Itoa(num)
	}
	return r.Key()
}

// ScratchSegment returns the single-segment directory name under repos/<hash>/
// for this issue. GitHub integers use "<N>" for backwards compatibility.
func (r IssueRef) ScratchSegment() string {
	if num, ok := r.GitHubNumber(); ok {
		return strconv.Itoa(num)
	}
	n := r.Normalized()
	raw := slugUnsafeRe.ReplaceAllString(n.Provider+"-"+n.ID, "-")
	raw = strings.Trim(raw, ".-")
	if raw == "" || raw == "." || raw == ".." {
		return "issue"
	}
	return filepath.Base(raw)
}

// BranchSlug returns the safe git branch suffix for this issue.
// GitHub integers use "<N>" (producing "sm/issue-N").
func (r IssueRef) BranchSlug() string {
	return r.ScratchSegment()
}

// Equal reports whether two IssueRefs refer to the same canonical provider and ID.
func (r IssueRef) Equal(other IssueRef) bool {
	a, b := r.Normalized(), other.Normalized()
	return a.Provider == b.Provider && a.ID == b.ID
}
