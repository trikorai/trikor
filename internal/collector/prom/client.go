// Package prom reads container usage from the Prometheus HTTP API (read-only).
package prom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client is a minimal Prometheus instant-query client built on net/http.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns a client for baseURL (e.g. http://localhost:9090). hc may be nil.
func NewClient(baseURL string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: hc}
}

// Sample is one series of an instant vector.
type Sample struct {
	Labels map[string]string
	Value  float64
}

type apiResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"` // [unix_ts float, "value" string]
		} `json:"result"`
	} `json:"data"`
}

// Query runs an instant query evaluated at ts and returns the vector result.
func (c *Client) Query(ctx context.Context, query string, ts time.Time) ([]Sample, error) {
	form := url.Values{"query": {query}, "time": {strconv.FormatInt(ts.Unix(), 10)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/query", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("prometheus query: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read prometheus response: %w", err)
	}
	return decode(body, resp.StatusCode)
}

func decode(body []byte, status int) ([]Sample, error) {
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode prometheus response (HTTP %d): %w", status, err)
	}
	if r.Status != "success" {
		where := fmt.Sprintf("HTTP %d", status)
		if r.ErrorType != "" {
			where += ", " + r.ErrorType
		}
		return nil, fmt.Errorf("prometheus error (%s): %s", where, r.Error)
	}
	if r.Data.ResultType != "vector" {
		return nil, fmt.Errorf("unexpected result type %q, want vector", r.Data.ResultType)
	}
	out := make([]Sample, 0, len(r.Data.Result))
	for _, res := range r.Data.Result {
		s, ok := res.Value[1].(string)
		if !ok {
			return nil, fmt.Errorf("unexpected sample value %v", res.Value[1])
		}
		v, err := strconv.ParseFloat(s, 64) // handles "NaN", "+Inf"
		if err != nil {
			return nil, fmt.Errorf("parse sample value %q: %w", s, err)
		}
		out = append(out, Sample{Labels: res.Metric, Value: v})
	}
	return out, nil
}
