package prom

import (
	"context"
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
