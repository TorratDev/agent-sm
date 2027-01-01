package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const (
	// RunRecordSchemaVersion is the current on-disk schema version for run.json.
	RunRecordSchemaVersion = 1
	runRecordFile          = "run.json"
)

// HumanAnnotation records an append-only human directive supplied during a revision.
type HumanAnnotation struct {
	ID               string `json:"id"`
	Text             string `json:"text"`
	Source           string `json:"source,omitempty"`
	CreatedAt        string `json:"created_at"`
	AllowScopeChange bool   `json:"allow_scope_change,omitempty"`
}

// RunRecord is the versioned, atomic metadata persisted beside a run in run.json.
type RunRecord struct {
	SchemaVersion     int               `json:"schema_version"`
	RunID             string            `json:"run_id"`
	ReplayOf          string            `json:"replay_of,omitempty"`
	Attempt           int               `json:"attempt"`
	Repo              string            `json:"repo"`
	Issue             int               `json:"issue,omitempty"`
	IssueRef          IssueRef          `json:"issue_ref,omitzero"`
	Branch            string            `json:"branch,omitempty"`
	Base              string            `json:"base,omitempty"`
	BaseRefName       string            `json:"base_ref_name,omitempty"`
	BaseSHA           string            `json:"base_sha,omitempty"`
	CandidateTree     string            `json:"candidate_tree,omitempty"`
	ReviewedTree      string            `json:"reviewed_tree,omitempty"`
	DiffArtifact      string            `json:"diff_artifact,omitempty"`
	DiffHash          string            `json:"diff_hash,omitempty"`
	PR                string            `json:"pr,omitempty"`
	PRHead            string            `json:"pr_head,omitempty"`
	CommitSHA         string            `json:"commit_sha,omitempty"`
	FollowUps         []string          `json:"follow_ups,omitempty"`
	Visits            map[string]int    `json:"visits,omitempty"`
	Rounds            int               `json:"rounds"`
	RevisionCount     int               `json:"revision_count,omitempty"`
	HistoricalCost    float64           `json:"historical_cost,omitempty"`
	HistoricalUnknown int               `json:"historical_unknown,omitempty"`
	Reviewers         []ReviewOutcome   `json:"reviewers,omitempty"`
	ReviewVerdict     string            `json:"review_verdict,omitempty"`
	ReviewQuorum      int               `json:"review_quorum,omitempty"`
	ReviewNits        []ReviewFinding   `json:"review_nits,omitempty"`
	Reconcile         *ReviewOutcome    `json:"reconcile,omitempty"`
	HumanAnnotations  []HumanAnnotation `json:"human_annotations,omitempty"`
	Annotations       map[string]any    `json:"annotations,omitempty"`
}

// EffectiveIssueRef returns the canonical IssueRef for rec, falling back to GitHub integer Issue.
func (rec *RunRecord) EffectiveIssueRef() IssueRef {
	if rec == nil {
		return IssueRef{}
	}
	if !rec.IssueRef.IsZero() {
		return rec.IssueRef.Normalized()
	}
	if rec.Issue > 0 {
		return GitHubIssueRef(rec.Issue)
	}
	return IssueRef{}
}

func (rec *RunRecord) validate() (RunID, error) {
	if rec == nil {
		return RunID{}, fmt.Errorf("nil RunRecord")
	}
	if rec.SchemaVersion > RunRecordSchemaVersion {
		return RunID{}, fmt.Errorf("unsupported run.json schema_version %d (max %d)", rec.SchemaVersion, RunRecordSchemaVersion)
	}
	id, err := ParseRunID(rec.RunID)
	if err != nil {
		return RunID{}, fmt.Errorf("invalid run_id in run.json: %w", err)
	}
	if filepath.Clean(rec.Repo) != id.Repo || !rec.EffectiveIssueRef().Equal(id.EffectiveIssueRef()) || rec.Attempt != id.Attempt {
		return RunID{}, fmt.Errorf("run.json run_id (%s, %s, %d) mismatches fields (%s, %s, %d)",
			id.Repo, id.EffectiveIssueRef().String(), id.Attempt, rec.Repo, rec.EffectiveIssueRef().String(), rec.Attempt)
	}
	return id, nil
}

// LoadRunRecord reads run.json from dir, migrating from legacy ctx.json if run.json is absent.
func LoadRunRecord(dir string) (*RunRecord, error) {
	path := filepath.Join(dir, runRecordFile)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if rec, merr := migrateLegacyCtxRecord(dir); merr == nil {
				return rec, nil
			}
		}
		return nil, err
	}
	var hdr struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(b, &hdr); err != nil {
		return nil, fmt.Errorf("run.json: %w", err)
	}
	if hdr.SchemaVersion > RunRecordSchemaVersion {
		return nil, fmt.Errorf("unsupported run.json schema_version %d (max %d)", hdr.SchemaVersion, RunRecordSchemaVersion)
	}
	var rec RunRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("run.json: %w", err)
	}
	if rec.SchemaVersion == 0 {
		rec.SchemaVersion = RunRecordSchemaVersion
	}
	if _, err := rec.validate(); err != nil {
		return nil, err
	}
	return &rec, nil
}

func migrateLegacyCtxRecord(dir string) (*RunRecord, error) {
	b, err := os.ReadFile(filepath.Join(dir, "ctx.json"))
	if err != nil {
		return nil, err
	}
	var c Ctx
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	ref := c.EffectiveIssueRef()
	if ref.IsZero() || c.Repo == "" {
		return nil, fmt.Errorf("legacy ctx.json missing repo or issue")
	}
	repo := canonicalMainRepo(c.Repo)
	attempt, _ := issueBranchAttempt(c.Branch)
	id := RunID{Repo: repo, Issue: c.Issue, Attempt: attempt}
	if c.IssueRef != nil && !c.IssueRef.IsZero() {
		id.IssueRef = c.IssueRef.Normalized()
	}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Attempt:       id.Attempt,
		Repo:          id.Repo,
		Issue:         id.Issue,
		IssueRef:      id.IssueRef,
		Branch:        c.Branch,
		Base:          c.Base,
		PR:            c.PR,
		Rounds:        c.Rounds,
	}, nil
}

// SaveRunRecord atomically writes rec to <dir>/run.json with 0600 permissions.
func SaveRunRecord(dir string, rec *RunRecord) error {
	if rec == nil {
		return fmt.Errorf("nil RunRecord")
	}
	if rec.SchemaVersion == 0 {
		rec.SchemaVersion = RunRecordSchemaVersion
	}
	if _, err := rec.validate(); err != nil {
		return err
	}
	return writeJSONAtomic(filepath.Join(dir, runRecordFile), rec, true)
}

func saveCtxAtomic(dir string, c *Ctx) error {
	if dir == "" || c == nil {
		return nil
	}
	return writeJSONAtomic(filepath.Join(dir, "ctx.json"), c, true)
}
