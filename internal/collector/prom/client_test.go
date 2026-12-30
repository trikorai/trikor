package prom

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "test", "fixtures", "prom", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClientQuery(t *testing.T) {
	var gotQuery, gotTime, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotPath, gotQuery, gotTime = r.URL.Path, r.PostForm.Get("query"), r.PostForm.Get("time")
		_, _ = w.Write(fixture(t, "vector.json"))
	}))
	defer srv.Close()

	at := time.Unix(1764547200, 0)
	got, err := NewClient(srv.URL+"/", nil).Query(context.Background(), `up{job="x"}`, at)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/query" || gotQuery != `up{job="x"}` || gotTime != "1764547200" {
		t.Errorf("request path=%q query=%q time=%q", gotPath, gotQuery, gotTime)
	}
	if len(got) != 2 || got[0].Value != 0.2345 || got[0].Labels["pod"] != "checkout-7d9f8b6c5-x2kqp" || !math.IsNaN(got[1].Value) {
		t.Errorf("samples = %+v", got)
	}
}

func TestClientQueryErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"prometheus error", http.StatusBadRequest, string(fixture(t, "error.json")), "bad_data"},
		{"matrix result", http.StatusOK, string(fixture(t, "matrix.json")), "unexpected result type"},
		{"not json", http.StatusBadGateway, "<html>bad gateway</html>", "HTTP 502"},
		{"bad value", http.StatusOK, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"abc"]}]}}`, "parse sample"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			_, err := NewClient(srv.URL, nil).Query(context.Background(), "up", time.Now())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestClientUnreachable(t *testing.T) {
	_, err := NewClient("http://127.0.0.1:1", nil).Query(context.Background(), "up", time.Now())
	if err == nil {
		t.Fatal("want connection error")
	}
}

// An error response without errorType (a proxy, a broken server) reads cleanly.
func TestClientErrorWithoutType(t *testing.T) {
	for body, want := range map[string]string{
		`{"status":"error","error":"injected"}`:                              "prometheus error (HTTP 500): injected",
		`{"status":"error","errorType":"timeout","error":"query timed out"}`: "prometheus error (HTTP 500, timeout): query timed out",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(body))
		}))
		_, err := NewClient(srv.URL, nil).Query(context.Background(), "up", time.Now())
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// TooLarge says whether a smaller query may succeed: Prometheus' load limits and its own query
// timeout, or a response over the size cap. Transport, auth and other server errors are not.
func TestTooLarge(t *testing.T) {
	limit := &APIError{Status: 422, Type: "execution", Msg: "query processing would load too many samples into memory in query execution"}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"sample limit", limit, true},
		{"wrapped", fmt.Errorf("usage of namespace shop cpu_p95: %w", limit), true},
		{"server-side timeout", &APIError{Status: 503, Type: "timeout", Msg: "query timed out in expression evaluation"}, true},
		{"response too large", fmt.Errorf("x: %w", ErrResponseTooLarge), true},
		{"500 without type", &APIError{Status: 500, Msg: "injected"}, false},
		{"bad data", &APIError{Status: 400, Type: "bad_data", Msg: "parse error"}, false},
		{"unavailable", &APIError{Status: 503, Type: "unavailable", Msg: "starting"}, false},
		{"transport", errors.New("prometheus query: dial tcp 127.0.0.1:1: connection refused"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := TooLarge(c.err); got != c.want {
			t.Errorf("%s: TooLarge = %v, want %v", c.name, got, c.want)
		}
	}
}

// A response over the cap is reported as too large, not as a truncated-JSON decode error.
func TestClientResponseTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[`))
		_, _ = w.Write(bytes.Repeat([]byte(" "), maxResponse))
		_, _ = w.Write([]byte(`]}}`))
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, nil).Query(context.Background(), "up", time.Now())
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
}
