package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const marker = "<!-- gitsize:abc123 -->"

// fakeGitLab records requests and serves a canned list of open merge requests.
type fakeGitLab struct {
	mu       sync.Mutex
	open     []MR
	calls    []string // "METHOD escapedPath"
	bodies   []map[string]any
	token    string
	failOn   string // "METHOD path-suffix" to answer 500
	listHits int
}

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = r.Header.Get("PRIVATE-TOKEN")
	f.calls = append(f.calls, r.Method+" "+r.URL.EscapedPath())
	if f.failOn != "" && f.failOn == r.Method {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		return
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	f.bodies = append(f.bodies, body)
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		f.listHits++
		_ = json.NewEncoder(w).Encode(f.open)
	case http.MethodPost:
		_ = json.NewEncoder(w).Encode(MR{IID: 7, URL: "https://gitlab.com/acme/gitops/-/merge_requests/7"})
	case http.MethodPut:
		_ = json.NewEncoder(w).Encode(MR{IID: 3, URL: "https://gitlab.com/acme/gitops/-/merge_requests/3"})
	}
}

func newClient(t *testing.T, f *fakeGitLab) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Token: "glpat-secret", HTTP: srv.Client()}
}

func request() Request {
	return Request{
		Namespace: "acme/platform", Repo: "gitops", Head: "gitsize/shop-checkout", Base: "main",
		Title: "rightsize checkout", Body: "body\n" + marker, Marker: marker, Labels: []string{"gitsize", "cost"},
	}
}

func TestOpenOrUpdateCreates(t *testing.T) {
	f := &fakeGitLab{open: []MR{{IID: 1, Description: "unrelated"}}}
	mr, err := newClient(t, f).OpenOrUpdate(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	if mr.IID != 7 || !strings.HasSuffix(mr.URL, "/merge_requests/7") {
		t.Errorf("mr = %+v", mr)
	}
	wantCalls := []string{
		"GET /api/v4/projects/acme%2Fplatform%2Fgitops/merge_requests",
		"POST /api/v4/projects/acme%2Fplatform%2Fgitops/merge_requests",
	}
	if fmt.Sprint(f.calls) != fmt.Sprint(wantCalls) {
		t.Fatalf("calls = %v, want %v", f.calls, wantCalls)
	}
	post := f.bodies[1]
	if post["source_branch"] != "gitsize/shop-checkout" || post["target_branch"] != "main" ||
		post["title"] != "rightsize checkout" || post["labels"] != "gitsize,cost" ||
		!strings.Contains(post["description"].(string), marker) {
		t.Errorf("create body = %v", post)
	}
	if post["remove_source_branch"] != true {
		t.Errorf("remove_source_branch = %v, want true", post["remove_source_branch"])
	}
	if f.token != "glpat-secret" {
		t.Errorf("PRIVATE-TOKEN = %q", f.token)
	}
}

func TestOpenOrUpdateUpdatesExistingByMarker(t *testing.T) {
	f := &fakeGitLab{open: []MR{{IID: 1, Description: "unrelated"}, ours(3, "old body "+marker)}}
	mr, err := newClient(t, f).OpenOrUpdate(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	if mr.IID != 3 {
		t.Errorf("mr = %+v, want the existing !3", mr)
	}
	last := f.calls[len(f.calls)-1]
	if last != "PUT /api/v4/projects/acme%2Fplatform%2Fgitops/merge_requests/3" {
		t.Errorf("last call = %q", last)
	}
	put := f.bodies[len(f.bodies)-1]
	if put["add_labels"] != "gitsize,cost" || put["source_branch"] != nil {
		t.Errorf("update body = %v (must add labels and never re-send branches)", put)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "POST") {
			t.Errorf("must not open a second MR: %v", f.calls)
		}
	}
}

func TestFindOpenPaginates(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		if got := r.URL.Query().Get("page"); got != fmt.Sprint(page) {
			t.Errorf("page = %s, want %d", got, page)
		}
		if r.URL.Query().Get("state") != "opened" {
			t.Errorf("state = %q", r.URL.Query().Get("state"))
		}
		var mrs []MR
		for i := 0; i < 100; i++ {
			d := "other"
			if page == 2 && i == 99 {
				d = marker
			}
			mrs = append(mrs, ours(page*1000+i, d))
		}
		_ = json.NewEncoder(w).Encode(mrs)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	mr, err := c.FindOpen(context.Background(), "acme", "gitops", "gitsize/shop-checkout", marker)
	if err != nil || mr == nil || mr.IID != 2099 {
		t.Fatalf("mr = %+v, err = %v", mr, err)
	}
}

func TestOpenOrUpdateErrors(t *testing.T) {
	f := &fakeGitLab{failOn: http.MethodPost}
	_, err := newClient(t, f).OpenOrUpdate(context.Background(), request())
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") || strings.Contains(err.Error(), "glpat-secret") {
		t.Errorf("err = %v", err)
	}
}

func TestLabelsOptional(t *testing.T) {
	f := &fakeGitLab{}
	req := request()
	req.Labels = nil
	if _, err := newClient(t, f).OpenOrUpdate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.bodies[1]["labels"]; ok {
		t.Errorf("labels must be omitted when empty: %v", f.bodies[1])
	}
}

func TestParseRepo(t *testing.T) {
	tests := []struct {
		in       string
		ns, repo string
		wantErr  bool
	}{
		{"https://gitlab.com/acme/gitops.git", "acme", "gitops", false},
		{"https://gitlab.com/acme/gitops", "acme", "gitops", false},
		{"git@gitlab.com:acme/gitops.git", "acme", "gitops", false},
		{"ssh://git@gitlab.com/acme/gitops.git", "acme", "gitops", false},
		{"https://gitlab.com/acme/platform/gitops/", "acme/platform", "gitops", false},
		{"https://oauth2:tok@gitlab.com/acme/gitops.git", "acme", "gitops", false},
		{"https://github.com/acme/gitops.git", "", "", true},
		{"https://gitlab.com/acme", "", "", true},
		{"", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			ns, repo, err := ParseRepo(tt.in)
			if (err != nil) != tt.wantErr || ns != tt.ns || repo != tt.repo {
				t.Errorf("ParseRepo(%q) = %q, %q, %v", tt.in, ns, repo, err)
			}
		})
	}
}

// ours is an open MR from gitsize's branch in the same project.
func ours(iid int, desc string) MR {
	return MR{IID: iid, Description: desc, SourceBranch: "gitsize/shop-checkout", SourceProjectID: 10, ProjectID: 10}
}

// An MR carrying the marker is only ours if it comes from our branch in the same project:
// anyone can paste the marker into an MR from a fork.
func TestNeverAdoptsForeignMR(t *testing.T) {
	fork := ours(3, marker)
	fork.SourceProjectID = 99
	other := ours(4, marker)
	other.SourceBranch = "feature"
	for name, mr := range map[string]MR{"fork": fork, "other branch": other} {
		t.Run(name, func(t *testing.T) {
			f := &fakeGitLab{open: []MR{mr}}
			got, err := newClient(t, f).OpenOrUpdate(context.Background(), request())
			if err != nil || got.IID != 7 {
				t.Fatalf("mr = %+v, err = %v (want a new MR)", got, err)
			}
			for _, c := range f.calls {
				if strings.HasPrefix(c, "PUT") {
					t.Fatalf("updated a foreign MR: %v", f.calls)
				}
			}
		})
	}
}
