package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestParseIssueRefAndCompatibility(t *testing.T) {
	cases := []struct {
		raw        string
		wantProv   string
		wantID     string
		wantDisp   string
		wantKey    string
		wantJKey   string
		wantSeg    string
		wantGHNum  int
		wantIsGH   bool
	}{
		{"42", "github", "42", "#42", "github:42", "42", "42", 42, true},
		{"#42", "github", "42", "#42", "github:42", "42", "42", 42, true},
		{"github:42", "github", "42", "#42", "github:42", "42", "42", 42, true},
		{"github:#42", "github", "42", "#42", "github:42", "42", "42", 42, true},
		{"linear:ENG-123", "linear", "ENG-123", "ENG-123", "linear:ENG-123", "linear:ENG-123", "linear-ENG-123", 0, false},
		{"JIRA:DEMO-9", "jira", "DEMO-9", "DEMO-9", "jira:DEMO-9", "jira:DEMO-9", "jira-DEMO-9", 0, false},
		{"voice:cap-abc", "voice", "cap-abc", "cap-abc", "voice:cap-abc", "voice:cap-abc", "voice-cap-abc", 0, false},
	}
	for _, tc := range cases {
		ref, err := ParseIssueRef(tc.raw)
		if err != nil {
			t.Fatalf("ParseIssueRef(%q): %v", tc.raw, err)
		}
		if ref.Provider != tc.wantProv || ref.ID != tc.wantID || ref.DisplayLabel() != tc.wantDisp {
			t.Errorf("ParseIssueRef(%q) = %+v, want (%s, %s, %s)", tc.raw, ref, tc.wantProv, tc.wantID, tc.wantDisp)
		}
		if ref.Key() != tc.wantKey {
			t.Errorf("ParseIssueRef(%q).Key() = %q, want %q", tc.raw, ref.Key(), tc.wantKey)
		}
		if ref.JournalKey() != tc.wantJKey {
			t.Errorf("ParseIssueRef(%q).JournalKey() = %q, want %q", tc.raw, ref.JournalKey(), tc.wantJKey)
		}
		if ref.ScratchSegment() != tc.wantSeg {
			t.Errorf("ParseIssueRef(%q).ScratchSegment() = %q, want %q", tc.raw, ref.ScratchSegment(), tc.wantSeg)
		}
		num, isGH := ref.GitHubNumber()
		if num != tc.wantGHNum || isGH != tc.wantIsGH {
			t.Errorf("ParseIssueRef(%q).GitHubNumber() = (%d, %v), want (%d, %v)", tc.raw, num, isGH, tc.wantGHNum, tc.wantIsGH)
		}
	}

	for _, bad := range []string{"", "0", "-1", "#0", "github:abc", "nocolon", "linear:../etc", "linear:a/b", "1bad:x"} {
		if _, err := ParseIssueRef(bad); err == nil {
			t.Errorf("ParseIssueRef(%q) succeeded, want error", bad)
		}
	}
}

func TestRunIDAndRunRecordWithIssueRef(t *testing.T) {
	// Legacy GitHub integer RunID preserves exact compatibility.
	ghID := RunID{Repo: "/work/repo", Issue: 7, Attempt: 1}
	tok := ghID.String()
	parsedGH, err := ParseRunID(tok)
	if err != nil {
		t.Fatalf("ParseRunID(gh): %v", err)
	}
	if !parsedGH.EffectiveIssueRef().Equal(GitHubIssueRef(7)) {
		t.Fatalf("EffectiveIssueRef = %+v, want github:7", parsedGH.EffectiveIssueRef())
	}

	// Non-GitHub IssueRef RunID round-trips cleanly and computes provider-neutral scratch path.
	linRef := IssueRef{Provider: "linear", ID: "ENG-42", Display: "ENG-42"}
	linID := RunID{Repo: "/work/repo", IssueRef: linRef, Attempt: 2}
	if err := linID.Validate(); err != nil {
		t.Fatalf("linID.Validate: %v", err)
	}
	parsedLin, err := ParseRunID(linID.String())
	if err != nil {
		t.Fatalf("ParseRunID(linear): %v", err)
	}
	if !parsedLin.EffectiveIssueRef().Equal(linRef) || parsedLin.Attempt != 2 {
		t.Fatalf("parsedLin = %+v, want linear:ENG-42 attempt 2", parsedLin)
	}

	root := t.TempDir()
	scratch := runScratchUnder(root, linID)
	wantSuffix := filepath.Join("linear-ENG-42", "attempt-2")
	if !strings.HasSuffix(scratch, wantSuffix) {
		t.Fatalf("runScratchUnder = %q, want suffix %q", scratch, wantSuffix)
	}

	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         linID.String(),
		Attempt:       2,
		Repo:          linID.Repo,
		IssueRef:      linRef,
	}
	if err := SaveRunRecord(scratch, rec); err != nil {
		t.Fatalf("SaveRunRecord: %v", err)
	}
	loaded, err := LoadRunRecord(scratch)
	if err != nil {
		t.Fatalf("LoadRunRecord: %v", err)
	}
	if !loaded.EffectiveIssueRef().Equal(linRef) {
		t.Fatalf("loaded.EffectiveIssueRef() = %+v, want %+v", loaded.EffectiveIssueRef(), linRef)
	}
}

func TestIssueRefBranchNamingAndAttempt(t *testing.T) {
	gh := GitHubIssueRef(42)
	if got := issueRefBranchName(gh, 0); got != "sm/issue-42" {
		t.Errorf("gh attempt 0 = %q, want sm/issue-42", got)
	}
	if got := issueRefBranchName(gh, 2); got != "sm/issue-42-2" {
		t.Errorf("gh attempt 2 = %q, want sm/issue-42-2", got)
	}

	lin := IssueRef{Provider: "linear", ID: "ENG-123", Display: "ENG-123"}
	if got := issueRefBranchName(lin, 0); got != "sm/issue-linear-ENG-123" {
		t.Errorf("linear attempt 0 = %q, want sm/issue-linear-ENG-123", got)
	}
	if got := issueRefBranchName(lin, 3); got != "sm/issue-linear-ENG-123-attempt-3" {
		t.Errorf("linear attempt 3 = %q, want sm/issue-linear-ENG-123-attempt-3", got)
	}

	if a, ok := issueBranchAttempt("sm/issue-linear-ENG-123"); !ok || a != 0 {
		t.Errorf("issueBranchAttempt(linear 0) = (%d, %v), want (0, true)", a, ok)
	}
	if a, ok := issueBranchAttempt("sm/issue-linear-ENG-123-attempt-3"); !ok || a != 3 {
		t.Errorf("issueBranchAttempt(linear 3) = (%d, %v), want (3, true)", a, ok)
	}
}

func TestCtxAndJobEffectiveIssueRef(t *testing.T) {
	c := &Ctx{Issue: 15}
	if !c.EffectiveIssueRef().Equal(GitHubIssueRef(15)) {
		t.Errorf("Ctx.EffectiveIssueRef = %+v, want github:15", c.EffectiveIssueRef())
	}
	lin := IssueRef{Provider: "linear", ID: "LIN-9"}
	c2 := &Ctx{IssueRef: &lin}
	if !c2.EffectiveIssueRef().Equal(lin) {
		t.Errorf("Ctx.EffectiveIssueRef = %+v, want linear:LIN-9", c2.EffectiveIssueRef())
	}
	j := Job{IssueRef: lin}
	if !j.EffectiveIssueRef().Equal(lin) {
		t.Errorf("Job.EffectiveIssueRef = %+v, want linear:LIN-9", j.EffectiveIssueRef())
	}
}
