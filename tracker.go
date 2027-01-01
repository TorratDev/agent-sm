package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultLinearAPIBase = "https://api.linear.app/graphql"

// ErrUnsupportedCapability is returned when a TrackerAdapter does not support an operation.
var ErrUnsupportedCapability = errors.New("tracker capability not supported")

// TrackerCapabilities declares which operations a tracker adapter supports.
// Adapters must not claim capabilities they do not implement.
type TrackerCapabilities struct {
	ReadIssue   bool `json:"read_issue"`
	CreateIssue bool `json:"create_issue"`
	UpdateState bool `json:"update_state"`
	LinkIssues  bool `json:"link_issues"`
	AddComment  bool `json:"add_comment"`
}

// TrackerIssue is the provider-neutral issue representation returned by TrackerAdapter.
type TrackerIssue struct {
	Ref         IssueRef          `json:"ref"`
	Title       string            `json:"title"`
	Description string            `json:"description,omitempty"`
	State       string            `json:"state,omitempty"`
	URL         string            `json:"url,omitempty"`
	Labels      []string          `json:"labels,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// TrackerCreateInput is the provider-neutral input for creating an issue or draft.
type TrackerCreateInput struct {
	Title       string            `json:"title"`
	Description string            `json:"description,omitempty"`
	Labels      []string          `json:"labels,omitempty"`
	TeamID      string            `json:"team_id,omitempty"`
	Project     string            `json:"project,omitempty"`
	IssueType   string            `json:"issue_type,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// TrackerAdapter defines the minimal capability interface above trackerAPI.call.
type TrackerAdapter interface {
	Provider() string
	Capabilities() TrackerCapabilities
	GetIssue(ctx context.Context, ref IssueRef) (TrackerIssue, error)
	CreateIssue(ctx context.Context, in TrackerCreateInput) (TrackerIssue, error)
}

// LinearConfig configures the intake-only Linear adapter.
type LinearConfig struct {
	Mode          string `json:"mode,omitempty"` // "" (off) or "intake"
	APIBase       string `json:"api_base,omitempty"`
	TeamID        string `json:"team_id,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
}

func (l LinearConfig) validate() error {
	if l.Mode == "" {
		return nil
	}
	if l.Mode != "intake" {
		return fmt.Errorf("linear.mode must be empty or intake (intake-only)")
	}
	if l.APIBase != "" {
		u, err := url.Parse(l.APIBase)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			return fmt.Errorf("linear.api_base must be a valid HTTP/HTTPS URL without credentials")
		}
	}
	return nil
}

// githubTrackerAdapter adapts trackerAPI.call for GitHub issues.
type githubTrackerAdapter struct {
	api  trackerAPI
	repo string // owner/name
}

func newGitHubTrackerAdapter(api trackerAPI, repo string) *githubTrackerAdapter {
	return &githubTrackerAdapter{api: api, repo: strings.Trim(strings.TrimSpace(repo), "/")}
}

func (g *githubTrackerAdapter) Provider() string { return "github" }

func (g *githubTrackerAdapter) Capabilities() TrackerCapabilities {
	return TrackerCapabilities{
		ReadIssue:   true,
		CreateIssue: true,
		UpdateState: true,
		LinkIssues:  true,
		AddComment:  true,
	}
}

func (g *githubTrackerAdapter) GetIssue(ctx context.Context, ref IssueRef) (TrackerIssue, error) {
	if g.api == nil {
		return TrackerIssue{}, fmt.Errorf("github tracker API is nil")
	}
	n, ok := ref.GitHubNumber()
	if !ok {
		return TrackerIssue{}, fmt.Errorf("github adapter requires positive integer issue ref, got %q", ref.String())
	}
	var out struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	path := "/repos/" + g.repo + "/issues/" + strconv.Itoa(n)
	if err := g.api.call(ctx, "github", "GET", path, nil, &out); err != nil {
		return TrackerIssue{}, err
	}
	labels := make([]string, 0, len(out.Labels))
	for _, l := range out.Labels {
		if l.Name != "" {
			labels = append(labels, l.Name)
		}
	}
	return TrackerIssue{
		Ref:         GitHubIssueRef(out.Number),
		Title:       out.Title,
		Description: out.Body,
		State:       out.State,
		URL:         out.HTMLURL,
		Labels:      labels,
	}, nil
}

func (g *githubTrackerAdapter) CreateIssue(ctx context.Context, in TrackerCreateInput) (TrackerIssue, error) {
	if g.api == nil {
		return TrackerIssue{}, fmt.Errorf("github tracker API is nil")
	}
	if strings.TrimSpace(in.Title) == "" {
		return TrackerIssue{}, fmt.Errorf("issue title is required")
	}
	payload := map[string]any{
		"title": strings.TrimSpace(in.Title),
		"body":  in.Description,
	}
	if len(in.Labels) > 0 {
		payload["labels"] = in.Labels
	}
	var out struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
	}
	path := "/repos/" + g.repo + "/issues"
	if err := g.api.call(ctx, "github", "POST", path, payload, &out); err != nil {
		return TrackerIssue{}, err
	}
	return TrackerIssue{
		Ref:         GitHubIssueRef(out.Number),
		Title:       out.Title,
		Description: out.Body,
		State:       out.State,
		URL:         out.HTMLURL,
		Labels:      in.Labels,
	}, nil
}

// jiraTrackerAdapter adapts trackerAPI.call for Jira issues.
type jiraTrackerAdapter struct {
	api  trackerAPI
	cfg  JiraConfig
	site string
}

func newJiraTrackerAdapter(api trackerAPI, cfg JiraConfig) *jiraTrackerAdapter {
	return &jiraTrackerAdapter{api: api, cfg: cfg, site: strings.TrimRight(cfg.Site, "/")}
}

func (j *jiraTrackerAdapter) Provider() string { return "jira" }

func (j *jiraTrackerAdapter) Capabilities() TrackerCapabilities {
	return TrackerCapabilities{
		ReadIssue:   true,
		CreateIssue: true,
		UpdateState: true,
		LinkIssues:  true,
		AddComment:  true,
	}
}

func (j *jiraTrackerAdapter) GetIssue(ctx context.Context, ref IssueRef) (TrackerIssue, error) {
	if j.api == nil {
		return TrackerIssue{}, fmt.Errorf("jira tracker API is nil")
	}
	n := ref.Normalized()
	if n.Provider != "jira" || n.ID == "" {
		return TrackerIssue{}, fmt.Errorf("jira adapter requires jira:<KEY> issue ref, got %q", ref.String())
	}
	var out struct {
		Key    string `json:"key"`
		Fields struct {
			Summary     string `json:"summary"`
			Description string `json:"description"`
			Status      struct {
				Name string `json:"name"`
			} `json:"status"`
			Labels []string `json:"labels"`
		} `json:"fields"`
	}
	path := "/rest/api/3/issue/" + url.PathEscape(n.ID)
	if err := j.api.call(ctx, "jira", "GET", path, nil, &out); err != nil {
		return TrackerIssue{}, err
	}
	key := out.Key
	if key == "" {
		key = n.ID
	}
	var issueURL string
	if j.site != "" {
		issueURL = j.site + "/browse/" + url.PathEscape(key)
	}
	return TrackerIssue{
		Ref:         IssueRef{Provider: "jira", ID: key, Display: key},
		Title:       out.Fields.Summary,
		Description: out.Fields.Description,
		State:       out.Fields.Status.Name,
		URL:         issueURL,
		Labels:      out.Fields.Labels,
	}, nil
}

func (j *jiraTrackerAdapter) CreateIssue(ctx context.Context, in TrackerCreateInput) (TrackerIssue, error) {
	if j.api == nil {
		return TrackerIssue{}, fmt.Errorf("jira tracker API is nil")
	}
	if strings.TrimSpace(in.Title) == "" {
		return TrackerIssue{}, fmt.Errorf("issue title is required")
	}
	proj := strings.TrimSpace(in.Project)
	if proj == "" {
		proj = j.cfg.Project
	}
	issueType := strings.TrimSpace(in.IssueType)
	if issueType == "" {
		issueType = j.cfg.TaskType
	}
	fields := map[string]any{
		"summary": strings.TrimSpace(in.Title),
	}
	if proj != "" {
		fields["project"] = map[string]string{"key": proj}
	}
	if issueType != "" {
		fields["issuetype"] = map[string]string{"name": issueType}
	}
	if in.Description != "" {
		fields["description"] = in.Description
	}
	var out struct {
		Key string `json:"key"`
	}
	if err := j.api.call(ctx, "jira", "POST", "/rest/api/3/issue", map[string]any{"fields": fields}, &out); err != nil {
		return TrackerIssue{}, err
	}
	var issueURL string
	if j.site != "" && out.Key != "" {
		issueURL = j.site + "/browse/" + url.PathEscape(out.Key)
	}
	return TrackerIssue{
		Ref:         IssueRef{Provider: "jira", ID: out.Key, Display: out.Key},
		Title:       strings.TrimSpace(in.Title),
		Description: in.Description,
		URL:         issueURL,
	}, nil
}

// linearTrackerAdapter provides read/create mapping for Linear without claiming
// full lifecycle parity (UpdateState, LinkIssues, AddComment are false).
type linearTrackerAdapter struct {
	cfg    LinearConfig
	apiKey string
	client *http.Client
}

func newLinearTrackerAdapter(cfg LinearConfig, apiKey string, client *http.Client) *linearTrackerAdapter {
	if strings.TrimSpace(cfg.APIBase) == "" {
		cfg.APIBase = defaultLinearAPIBase
	}
	if strings.TrimSpace(apiKey) == "" {
		apiKey = os.Getenv("LINEAR_API_KEY")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &linearTrackerAdapter{cfg: cfg, apiKey: strings.TrimSpace(apiKey), client: client}
}

func (l *linearTrackerAdapter) Provider() string { return "linear" }

func (l *linearTrackerAdapter) Capabilities() TrackerCapabilities {
	return TrackerCapabilities{
		ReadIssue:   true,
		CreateIssue: true,
		UpdateState: false,
		LinkIssues:  false,
		AddComment:  false,
	}
}

func (l *linearTrackerAdapter) graphql(ctx context.Context, query string, variables map[string]any, out any) error {
	if l.apiKey == "" {
		return fmt.Errorf("linear API key is required")
	}
	body, err := json.Marshal(map[string]any{
		"query":     query,
		"variables": variables,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.cfg.APIBase, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", l.apiKey)
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("linear API HTTP %d", resp.StatusCode)
	}
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("invalid linear response: %w", err)
	}
	if len(envelope.Errors) > 0 {
		return fmt.Errorf("linear graphql error: %s", envelope.Errors[0].Message)
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("decode linear data: %w", err)
		}
	}
	return nil
}

func (l *linearTrackerAdapter) GetIssue(ctx context.Context, ref IssueRef) (TrackerIssue, error) {
	n := ref.Normalized()
	if n.Provider != "linear" || n.ID == "" {
		return TrackerIssue{}, fmt.Errorf("linear adapter requires linear:<ID> issue ref, got %q", ref.String())
	}
	const q = `query($id: String!) { issue(id: $id) { id identifier title description url state { name } labels { nodes { name } } } }`
	var data struct {
		Issue *struct {
			ID          string `json:"id"`
			Identifier  string `json:"identifier"`
			Title       string `json:"title"`
			Description string `json:"description"`
			URL         string `json:"url"`
			State       *struct {
				Name string `json:"name"`
			} `json:"state"`
			Labels *struct {
				Nodes []struct {
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"labels"`
		} `json:"issue"`
	}
	if err := l.graphql(ctx, q, map[string]any{"id": n.ID}, &data); err != nil {
		return TrackerIssue{}, err
	}
	if data.Issue == nil {
		return TrackerIssue{}, fmt.Errorf("linear issue %q not found", n.ID)
	}
	ident := data.Issue.Identifier
	if ident == "" {
		ident = data.Issue.ID
	}
	if ident == "" {
		ident = n.ID
	}
	var stateName string
	if data.Issue.State != nil {
		stateName = data.Issue.State.Name
	}
	var labels []string
	if data.Issue.Labels != nil {
		for _, node := range data.Issue.Labels.Nodes {
			if node.Name != "" {
				labels = append(labels, node.Name)
			}
		}
	}
	return TrackerIssue{
		Ref:         IssueRef{Provider: "linear", ID: ident, Display: ident},
		Title:       data.Issue.Title,
		Description: data.Issue.Description,
		State:       stateName,
		URL:         data.Issue.URL,
		Labels:      labels,
	}, nil
}

func (l *linearTrackerAdapter) CreateIssue(ctx context.Context, in TrackerCreateInput) (TrackerIssue, error) {
	if strings.TrimSpace(in.Title) == "" {
		return TrackerIssue{}, fmt.Errorf("issue title is required")
	}
	teamID := strings.TrimSpace(in.TeamID)
	if teamID == "" {
		teamID = strings.TrimSpace(l.cfg.TeamID)
	}
	if teamID == "" {
		return TrackerIssue{}, fmt.Errorf("linear team_id is required")
	}
	const m = `mutation($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { id identifier title description url } } }`
	input := map[string]any{
		"teamId":      teamID,
		"title":       strings.TrimSpace(in.Title),
		"description": in.Description,
	}
	var data struct {
		IssueCreate struct {
			Success bool `json:"success"`
			Issue   *struct {
				ID          string `json:"id"`
				Identifier  string `json:"identifier"`
				Title       string `json:"title"`
				Description string `json:"description"`
				URL         string `json:"url"`
			} `json:"issue"`
		} `json:"issueCreate"`
	}
	if err := l.graphql(ctx, m, map[string]any{"input": input}, &data); err != nil {
		return TrackerIssue{}, err
	}
	if !data.IssueCreate.Success || data.IssueCreate.Issue == nil {
		return TrackerIssue{}, fmt.Errorf("linear issueCreate failed")
	}
	iss := data.IssueCreate.Issue
	ident := iss.Identifier
	if ident == "" {
		ident = iss.ID
	}
	return TrackerIssue{
		Ref:         IssueRef{Provider: "linear", ID: ident, Display: ident},
		Title:       iss.Title,
		Description: iss.Description,
		URL:         iss.URL,
	}, nil
}
