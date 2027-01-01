package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLinearConfigValidateTracker(t *testing.T) {
	cases := []struct {
		name    string
		cfg     LinearConfig
		wantErr bool
	}{
		{name: "disabled", cfg: LinearConfig{}},
		{name: "valid intake default base", cfg: LinearConfig{Mode: "intake"}},
		{name: "valid intake explicit base", cfg: LinearConfig{Mode: "intake", APIBase: "https://api.linear.app/graphql"}},
		{name: "reject service mode", cfg: LinearConfig{Mode: "service"}, wantErr: true},
		{name: "reject non-http scheme", cfg: LinearConfig{Mode: "intake", APIBase: "ftp://api.linear.app/graphql"}, wantErr: true},
		{name: "reject embedded credentials", cfg: LinearConfig{Mode: "intake", APIBase: "https://user:pass@api.linear.app/graphql"}, wantErr: true},
		{name: "reject missing host", cfg: LinearConfig{Mode: "intake", APIBase: "https:///graphql"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestLinearTrackerAdapterGetIssue(t *testing.T) {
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
		if req.Variables["id"] == "MISSING-1" {
			_, _ = w.Write([]byte(`{"data":{"issue":null}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"issue":{"id":"uuid-1","identifier":"ENG-42","title":"Fix intake","description":"details","url":"https://linear.app/team/issue/ENG-42","state":{"name":"Triage"},"labels":{"nodes":[{"name":"intake"}]}}}}`))
	}))
	defer srv.Close()

	lin := newLinearTrackerAdapter(LinearConfig{Mode: "intake", APIBase: srv.URL, TeamID: "team-1"}, "lin_api_test", srv.Client())
	if lin.Provider() != "linear" {
		t.Fatalf("Provider() = %q, want linear", lin.Provider())
	}

	iss, err := lin.GetIssue(context.Background(), IssueRef{Provider: "linear", ID: "ENG-42"})
	if err != nil {
		t.Fatalf("lin.GetIssue: %v", err)
	}
	if iss.Ref.Provider != "linear" || iss.Ref.ID != "ENG-42" || iss.State != "Triage" || len(iss.Labels) != 1 || iss.Labels[0] != "intake" {
		t.Fatalf("unexpected linear issue: %+v", iss)
	}

	if _, err := lin.GetIssue(context.Background(), GitHubIssueRef(42)); err == nil {
		t.Fatalf("expected error for non-linear issue ref")
	}
	if _, err := lin.GetIssue(context.Background(), IssueRef{Provider: "linear", ID: "MISSING-1"}); err == nil {
		t.Fatalf("expected error for missing linear issue")
	}
}
