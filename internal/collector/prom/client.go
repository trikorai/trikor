// Package prom reads container usage from the Prometheus HTTP API (read-only).
package prom

import (
	"context"
	"encoding/json"
	"errors"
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
	opts    ClientOptions
}

// ClientOptions authenticate to a Prometheus-compatible API (Mimir, Thanos, Grafana Cloud, ...).
// The caller reads secrets from the environment; they are sent as headers, never logged.
type ClientOptions struct {
	Tenant             string // X-Scope-OrgID (Mimir, Cortex); "" = none
	BearerToken        string // Authorization: Bearer
	Username, Password string // HTTP basic auth (Grafana Cloud: instance ID and token)
}

// NewClient returns a client for baseURL (e.g. http://localhost:9090). hc may be nil.
func NewClient(baseURL string, hc *http.Client) *Client {
	return NewClientWith(baseURL, hc, ClientOptions{})
}

// NewClientWith is NewClient with authentication headers.
func NewClientWith(baseURL string, hc *http.Client, o ClientOptions) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: hc, opts: o}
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
	if c.opts.Tenant != "" {
		req.Header.Set("X-Scope-OrgID", c.opts.Tenant)
	}
	switch {
	case c.opts.BearerToken != "":
		req.Header.Set("Authorization", "Bearer "+c.opts.BearerToken)
	case c.opts.Username != "" || c.opts.Password != "":
		req.SetBasicAuth(c.opts.Username, c.opts.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("prometheus query: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read prometheus response: %w", err)
	}
	if len(body) > maxResponse {
		return nil, ErrResponseTooLarge
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// Auth errors are often not JSON; say what to set, never what was sent.
		return nil, fmt.Errorf("prometheus refused the query (HTTP %d): set TRIKOR_PROMETHEUS_TOKEN, or TRIKOR_PROMETHEUS_USERNAME and TRIKOR_PROMETHEUS_PASSWORD, and prometheus.tenant if it is multi-tenant", resp.StatusCode)
	}
	return decode(body, resp.StatusCode)
}

// maxResponse caps one response body; a namespace's batch is the largest trikor asks for.
const maxResponse = 32 << 20

// ErrResponseTooLarge is a response over maxResponse: a smaller query may fit.
var ErrResponseTooLarge = errors.New("prometheus response larger than 32 MiB")

// APIError is an error answer from the Prometheus HTTP API.
type APIError struct {
	Status int    // HTTP status
	Type   string // errorType: execution, timeout, bad_data, ... (may be empty)
	Msg    string
}

func (e *APIError) Error() string {
	where := fmt.Sprintf("HTTP %d", e.Status)
	if e.Type != "" {
		where += ", " + e.Type
	}
	return fmt.Sprintf("prometheus error (%s): %s", where, e.Msg)
}

// TooLarge reports whether err means a query asked too much of Prometheus, so a smaller one may
// succeed: an evaluation error (the sample limit; Thanos and Mimir limits answer the same way),
// Prometheus' own query timeout, or a response over the size cap. Transport failures, auth and
// other server errors are not: smaller queries would fail the same way.
func TooLarge(err error) bool {
	if errors.Is(err, ErrResponseTooLarge) {
		return true
	}
	var api *APIError
	return errors.As(err, &api) && (api.Type == "execution" || api.Type == "timeout")
}

func decode(body []byte, status int) ([]Sample, error) {
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode prometheus response (HTTP %d): %w", status, err)
	}
	if r.Status != "success" {
		return nil, &APIError{Status: status, Type: r.ErrorType, Msg: r.Error}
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
