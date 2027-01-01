package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const defaultLinearAPIBase = "https://api.linear.app/graphql"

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

// TrackerAdapter defines the minimal read interface for intake-only trackers.
type TrackerAdapter interface {
	Provider() string
	GetIssue(ctx context.Context, ref IssueRef) (TrackerIssue, error)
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

// linearTrackerAdapter provides read-only Linear issue lookup for intake.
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
