package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type call struct{ method, path, body string }

func server(t *testing.T, openPRs string) (*httptest.Server, *[]call) {
	t.Helper()
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{r.Method, r.URL.Path, string(b)})
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(openPRs))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			_, _ = w.Write([]byte(`{"number": 7, "html_url": "https://github.com/acme/gitops/pull/7"}`))
		case r.Method == http.MethodPatch:
			_, _ = w.Write([]byte(`{"number": 3, "html_url": "https://github.com/acme/gitops/pull/3"}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

var req = Request{Owner: "acme", Repo: "gitops", Head: "gitsize/x", Base: "main", Title: "t", Body: "b <!-- gitsize:id=abc -->", Marker: "<!-- gitsize:id=abc -->", Labels: []string{"gitsize"}}

func TestOpenNew(t *testing.T) {
	srv, calls := server(t, `[{"number": 1, "body": "unrelated"}]`)
	pr, err := (&Client{BaseURL: srv.URL, Token: "tok"}).OpenOrUpdate(context.Background(), req)
	if err != nil || pr.Number != 7 {
		t.Fatalf("pr = %+v, err = %v", pr, err)
	}
	if len(*calls) != 3 || (*calls)[1].method != http.MethodPost || (*calls)[2].path != "/repos/acme/gitops/issues/7/labels" {
		t.Errorf("calls = %+v", *calls)
	}
	var body map[string]string
	_ = json.Unmarshal([]byte((*calls)[1].body), &body)
	if body["head"] != "gitsize/x" || body["base"] != "main" {
		t.Errorf("create body = %v", body)
	}
}

func TestUpdateExisting(t *testing.T) {
	srv, calls := server(t, `[{"number": 3, "body": "old <!-- gitsize:id=abc -->", "head": {"ref": "gitsize/x", "repo": {"full_name": "acme/gitops"}}}]`)
	pr, err := (&Client{BaseURL: srv.URL, Token: "tok"}).OpenOrUpdate(context.Background(), req)
	if err != nil || pr.Number != 3 {
		t.Fatalf("pr = %+v, err = %v", pr, err)
	}
	if (*calls)[1].method != http.MethodPatch || (*calls)[1].path != "/repos/acme/gitops/pulls/3" {
		t.Errorf("calls = %+v", *calls)
	}
}

func TestAPIError(t *testing.T) {
	srv, _ := server(t, `[]`)
	_, err := (&Client{BaseURL: srv.URL, Token: "wrong"}).OpenOrUpdate(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("err = %v", err)
	}
}

func TestParseRepo(t *testing.T) {
	tests := []struct {
		in, owner, repo string
		ok              bool
	}{
		{"https://github.com/acme/gitops.git", "acme", "gitops", true},
		{"git@github.com:acme/gitops.git", "acme", "gitops", true},
		{"https://github.com/acme/gitops/", "acme", "gitops", true},
		{"https://gitlab.com/acme/gitops", "", "", false},
	}
	for _, tt := range tests {
		o, r, err := ParseRepo(tt.in)
		if (err == nil) != tt.ok || o != tt.owner || r != tt.repo {
			t.Errorf("ParseRepo(%q) = %q, %q, %v", tt.in, o, r, err)
		}
	}
}

// A PR carrying the marker is only ours if its head is our branch in our repo. Anyone can paste
// the marker into a PR from a fork; updating that PR would dress their code up as a gitsize PR.
func TestNeverAdoptsForeignPR(t *testing.T) {
	tests := []struct{ name, open string }{
		{"fork with the same branch name", `[{"number": 3, "body": "<!-- gitsize:id=abc -->", "head": {"ref": "gitsize/x", "repo": {"full_name": "evil/gitops"}}}]`},
		{"other branch", `[{"number": 3, "body": "<!-- gitsize:id=abc -->", "head": {"ref": "feature", "repo": {"full_name": "acme/gitops"}}}]`},
		{"deleted fork", `[{"number": 3, "body": "<!-- gitsize:id=abc -->", "head": {"ref": "gitsize/x", "repo": null}}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, calls := server(t, tt.open)
			pr, err := (&Client{BaseURL: srv.URL, Token: "tok"}).OpenOrUpdate(context.Background(), req)
			if err != nil || pr.Number != 7 {
				t.Fatalf("pr = %+v, err = %v", pr, err)
			}
			for _, c := range *calls {
				if c.method == http.MethodPatch {
					t.Fatalf("patched a foreign PR: %+v", *calls)
				}
			}
		})
	}
}
