package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type stubTrackerAPI struct {
	fn func(ctx context.Context, system, method, path string, input, output any) error
}

func (s *stubTrackerAPI) call(ctx context.Context, system, method, path string, input, output any) error {
	return s.fn(ctx, system, method, path, input, output)
}

func TestGitHubAndJiraTrackerAdapters(t *testing.T) {
	api := &stubTrackerAPI{
		fn: func(_ context.Context, system, method, path string, _ any, output any) error {
			switch system {
			case "github":
				if method == "GET" && path == "/repos/org/repo/issues/12" {
					return json.Unmarshal([]byte(`{"number":12,"title":"GH issue","body":"details","state":"open","html_url":"https://github.com/org/repo/issues/12","labels":[{"name":"bug"}]}`), output)
				}
				if method == "POST" && path == "/repos/org/repo/issues" {
					return json.Unmarshal([]byte(`{"number":13,"title":"Created","body":"body","state":"open","html_url":"https://github.com/org/repo/issues/13"}`), output)
				}
			case "jira":
				if method == "GET" && path == "/rest/api/3/issue/DEMO-5" {
					return json.Unmarshal([]byte(`{"key":"DEMO-5","fields":{"summary":"Jira issue","description":"desc","status":{"name":"To Do"},"labels":["ops"]}}`), output)
				}
				if method == "POST" && path == "/rest/api/3/issue" {
					return json.Unmarshal([]byte(`{"key":"DEMO-6"}`), output)
				}
			}
			t.Fatalf("unexpected call %s %s %s", system, method, path)
			return nil
		},
	}

	gh := newGitHubTrackerAdapter(api, "org/repo")
	if !gh.Capabilities().UpdateState || !gh.Capabilities().LinkIssues {
		t.Fatalf("github adapter should report full lifecycle capabilities")
	}
	iss, err := gh.GetIssue(context.Background(), GitHubIssueRef(12))
	if err != nil || iss.Title != "GH issue" || !iss.Ref.Equal(GitHubIssueRef(12)) {
		t.Fatalf("gh.GetIssue = (%+v, %v)", iss, err)
	}
	created, err := gh.CreateIssue(context.Background(), TrackerCreateInput{Title: "Created", Description: "body"})
	if err != nil || !created.Ref.Equal(GitHubIssueRef(13)) {
		t.Fatalf("gh.CreateIssue = (%+v, %v)", created, err)
	}

	jira := newJiraTrackerAdapter(api, JiraConfig{Site: "https://example.atlassian.net", Project: "DEMO", TaskType: "Task"})
	if !jira.Capabilities().UpdateState {
		t.Fatalf("jira adapter should report full lifecycle capabilities")
	}
	jiss, err := jira.GetIssue(context.Background(), IssueRef{Provider: "jira", ID: "DEMO-5"})
	if err != nil || jiss.Title != "Jira issue" || jiss.URL != "https://example.atlassian.net/browse/DEMO-5" {
		t.Fatalf("jira.GetIssue = (%+v, %v)", jiss, err)
	}
	jcreated, err := jira.CreateIssue(context.Background(), TrackerCreateInput{Title: "New Jira"})
	if err != nil || jcreated.Ref.ID != "DEMO-6" {
		t.Fatalf("jira.CreateIssue = (%+v, %v)", jcreated, err)
	}
}

func TestLinearTrackerAdapterCapabilitiesAndHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "lin_api_test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "issueCreate") {
			_, _ = w.Write([]byte(`{"data":{"issueCreate":{"success":true,"issue":{"id":"uuid-2","identifier":"ENG-99","title":"Draft from Linear","description":"hello","url":"https://linear.app/team/issue/ENG-99"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"issue":{"id":"uuid-1","identifier":"ENG-42","title":"Fix intake","description":"details","url":"https://linear.app/team/issue/ENG-42","state":{"name":"Triage"},"labels":{"nodes":[{"name":"intake"}]}}}}`))
	}))
	defer srv.Close()

	lin := newLinearTrackerAdapter(LinearConfig{Mode: "intake", APIBase: srv.URL, TeamID: "team-1"}, "lin_api_test", srv.Client())
	caps := lin.Capabilities()
	if !caps.ReadIssue || !caps.CreateIssue {
		t.Fatalf("linear adapter must support ReadIssue and CreateIssue: %+v", caps)
	}
	if caps.UpdateState || caps.LinkIssues || caps.AddComment {
		t.Fatalf("linear adapter must not claim full parity: %+v", caps)
	}

	iss, err := lin.GetIssue(context.Background(), IssueRef{Provider: "linear", ID: "ENG-42"})
	if err != nil {
		t.Fatalf("lin.GetIssue: %v", err)
	}
	if iss.Ref.Provider != "linear" || iss.Ref.ID != "ENG-42" || iss.State != "Triage" {
		t.Fatalf("unexpected linear issue: %+v", iss)
	}

	created, err := lin.CreateIssue(context.Background(), TrackerCreateInput{Title: "Draft from Linear", Description: "hello"})
	if err != nil {
		t.Fatalf("lin.CreateIssue: %v", err)
	}
	if created.Ref.Provider != "linear" || created.Ref.ID != "ENG-99" {
		t.Fatalf("unexpected created linear issue: %+v", created)
	}
}
