// Package github opens or updates pull requests through the GitHub REST API (net/http only).
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Client talks to api.github.com (or a GitHub Enterprise API URL).
type Client struct {
	BaseURL string // default https://api.github.com
	Token   string // fine-grained PAT: contents:write + pull_requests:write
	HTTP    *http.Client
}

// PR is the subset of a pull request gitsize needs.
type PR struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	Body   string `json:"body"`
	Head   struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"` // null when the fork was deleted
	} `json:"head"`
}

// Request describes the PR to open or update.
type Request struct {
	Owner, Repo string
	Head, Base  string
	Title, Body string
	Marker      string // hidden id in the body; an open PR containing it is updated instead
	Labels      []string
}

// FindOpen returns the open PR from branch head of owner/repo whose body contains marker, or nil.
// The marker alone is not enough: anyone can paste it into a PR from a fork.
func (c *Client) FindOpen(ctx context.Context, owner, repo, head, marker string) (*PR, error) {
	for page := 1; page <= 10; page++ {
		var prs []PR
		path := fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100&page=%d", owner, repo, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &prs); err != nil {
			return nil, err
		}
		for i := range prs {
			h := prs[i].Head
			if h.Ref == head && h.Repo != nil && strings.EqualFold(h.Repo.FullName, owner+"/"+repo) &&
				strings.Contains(prs[i].Body, marker) {
				return &prs[i], nil
			}
		}
		if len(prs) < 100 {
			return nil, nil
		}
	}
	return nil, nil
}

// OpenOrUpdate updates the open PR carrying req.Marker, or opens a new one; then applies labels.
func (c *Client) OpenOrUpdate(ctx context.Context, req Request) (*PR, error) {
	existing, err := c.FindOpen(ctx, req.Owner, req.Repo, req.Head, req.Marker)
	if err != nil {
		return nil, err
	}
	var pr PR
	if existing != nil {
		path := fmt.Sprintf("/repos/%s/%s/pulls/%d", req.Owner, req.Repo, existing.Number)
		err = c.do(ctx, http.MethodPatch, path, map[string]string{"title": req.Title, "body": req.Body}, &pr)
	} else {
		path := fmt.Sprintf("/repos/%s/%s/pulls", req.Owner, req.Repo)
		err = c.do(ctx, http.MethodPost, path, map[string]string{"title": req.Title, "body": req.Body, "head": req.Head, "base": req.Base}, &pr)
	}
	if err != nil {
		return nil, err
	}
	if len(req.Labels) > 0 {
		path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", req.Owner, req.Repo, pr.Number)
		if err := c.do(ctx, http.MethodPost, path, map[string][]string{"labels": req.Labels}, nil); err != nil {
			return &pr, fmt.Errorf("PR #%d opened but labels failed: %w", pr.Number, err)
		}
	}
	return &pr, nil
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
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gitsize")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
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
		return fmt.Errorf("github %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read github response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("github %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode github response: %w", err)
		}
	}
	return nil
}

var repoRE = regexp.MustCompile(`github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)

// ParseRepo extracts owner/repo from a GitHub remote URL (https or ssh).
func ParseRepo(remote string) (owner, repo string, err error) {
	m := repoRE.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return "", "", fmt.Errorf("not a github.com repository URL: %q", remote)
	}
	return m[1], m[2], nil
}
