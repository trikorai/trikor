package explain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientComplete(t *testing.T) {
	var sawKey, sawVersion, sawModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawKey = r.Header.Get("x-api-key")
		sawVersion = r.Header.Get("anthropic-version")
		var req messagesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		sawModel = req.Model
		if req.System == "" || len(req.Messages) != 1 || req.Messages[0].Role != "user" {
			t.Errorf("bad request: %+v", req)
		}
		_ = json.NewEncoder(w).Encode(messagesResponse{
			Content: []contentBlock{{Type: "text", Text: " rewritten body "}},
		})
	}))
	t.Cleanup(srv.Close)

	c := &Client{APIKey: "secret-key", Model: "claude-test", BaseURL: srv.URL, HTTP: srv.Client()}
	out, err := c.Complete(context.Background(), "sys", "user body")
	if err != nil {
		t.Fatal(err)
	}
	if out != "rewritten body" {
		t.Fatalf("out = %q", out)
	}
	if sawKey != "secret-key" {
		t.Fatalf("api key header = %q", sawKey)
	}
	if sawVersion != "2023-06-01" || sawModel != "claude-test" {
		t.Fatalf("version=%q model=%q", sawVersion, sawModel)
	}
}

func TestClientHTTPErrorDoesNotLeakKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"auth","message":"invalid x-api-key"}}`))
	}))
	t.Cleanup(srv.Close)

	c := &Client{APIKey: "super-secret-token", BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := c.Complete(context.Background(), "s", "u")
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("error leaked API key: %v", err)
	}
}

func TestNewClientRequiresEnv(t *testing.T) {
	t.Setenv(APIKeyEnv, "")
	if _, err := NewClient(""); err == nil || !strings.Contains(err.Error(), APIKeyEnv) {
		t.Fatalf("err = %v", err)
	}
}
