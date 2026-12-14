// Package gitlab opens or updates merge requests through the GitLab REST API v4 (net/http only).
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Client talks to gitlab.com (or a self-managed GitLab via BaseURL).
type Client struct {
	BaseURL string // default https://gitlab.com
	Token   string // personal/project access token with api scope, sent as PRIVATE-TOKEN
	HTTP    *http.Client
}

// MR is the subset of a merge request gitsize needs.
type MR struct {
	IID             int    `json:"iid"`
	URL             string `json:"web_url"`
	Description     string `json:"description"`
	SourceBranch    string `json:"source_branch"`
	SourceProjectID int    `json:"source_project_id"`
	ProjectID       int    `json:"project_id"` // the target project
}

// Request describes the merge request to open or update.
type Request struct {
	Namespace, Repo string // project path "namespace/repo"; namespace may hold subgroups ("acme/platform")
	Head, Base      string // source and target branch
	Title, Body     string
	Marker          string // hidden id in the description; an open MR containing it is updated instead
	Labels          []string
}

// FindOpen returns the open merge request from branch head of the same project whose
// description contains marker, or nil. The marker alone is not enough: anyone can paste it
// into an MR from a fork.
func (c *Client) FindOpen(ctx context.Context, namespace, repo, head, marker string) (*MR, error) {
	for page := 1; page <= 10; page++ {
		var mrs []MR
		path := fmt.Sprintf("%s/merge_requests?state=opened&per_page=100&page=%d", projectPath(namespace, repo), page)
		if err := c.do(ctx, http.MethodGet, path, nil, &mrs); err != nil {
			return nil, err
		}
		for i := range mrs {
			m := mrs[i]
			if m.SourceBranch == head && m.SourceProjectID != 0 && m.SourceProjectID == m.ProjectID &&
				strings.Contains(m.Description, marker) {
				return &mrs[i], nil
			}
		}
		if len(mrs) < 100 {
			return nil, nil
		}
	}
	return nil, nil
}

// OpenOrUpdate updates the open MR carrying req.Marker, or opens a new one. Labels are set
// in the same call (create) or added (update), so there is no partial-failure window.
func (c *Client) OpenOrUpdate(ctx context.Context, req Request) (*MR, error) {
	existing, err := c.FindOpen(ctx, req.Namespace, req.Repo, req.Head, req.Marker)
	if err != nil {
		return nil, err
	}
	labels := strings.Join(req.Labels, ",")
	var mr MR
	if existing != nil {
		body := map[string]any{"title": req.Title, "description": req.Body}
		if labels != "" {
			body["add_labels"] = labels
		}
		path := fmt.Sprintf("%s/merge_requests/%d", projectPath(req.Namespace, req.Repo), existing.IID)
		err = c.do(ctx, http.MethodPut, path, body, &mr)
	} else {
		body := map[string]any{
			"source_branch": req.Head, "target_branch": req.Base,
			"title": req.Title, "description": req.Body,
			"remove_source_branch": true,
		}
		if labels != "" {
			body["labels"] = labels
		}
		err = c.do(ctx, http.MethodPost, projectPath(req.Namespace, req.Repo)+"/merge_requests", body, &mr)
	}
	if err != nil {
		return nil, err
	}
	return &mr, nil
}

// projectPath is /api/v4/projects/<url-encoded "namespace/repo">.
func projectPath(namespace, repo string) string {
	return "/api/v4/projects/" + url.PathEscape(namespace+"/"+repo)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	base := c.BaseURL
	if base == "" {
		base = "https://gitlab.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "gitsize")
	if c.Token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.Token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read gitlab response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("gitlab %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode gitlab response: %w", err)
		}
	}
	return nil
}

// The "gitlab.com" host marker skips any "user:token@" prefix; the project is everything after it.
var repoRE = regexp.MustCompile(`gitlab\.com[:/]([^?#]+?)(?:\.git)?/?$`)

// ParseRepo splits a gitlab.com remote URL (https or ssh) into namespace and repo.
// Subgroups stay in the namespace: ".../acme/platform/gitops" → ("acme/platform", "gitops").
func ParseRepo(remote string) (namespace, repo string, err error) {
	m := repoRE.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return "", "", fmt.Errorf("not a gitlab.com repository URL: %q", remote)
	}
	i := strings.LastIndex(m[1], "/")
	if i <= 0 || i == len(m[1])-1 {
		return "", "", fmt.Errorf("gitlab URL needs namespace/repo: %q", remote)
	}
	return m[1][:i], m[1][i+1:], nil
}
