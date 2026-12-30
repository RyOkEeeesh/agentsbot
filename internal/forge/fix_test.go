package forge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

var fixRef = PRRef{Forge: "forgejo", Owner: "kaji-dev", Repo: "r", Number: 3}

func TestGetPullRequestFixFields(t *testing.T) {
	for _, tc := range []struct {
		name, headRepo, want string
	}{
		{"same repo", `{"full_name":"kaji-dev/r"}`, "kaji-dev/r"},
		{"head repo gone", `null`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"number":3,"state":"open","head":{"sha":"h","ref":"feat/x","repo":`+tc.headRepo+`},
					"base":{"sha":"b","repo":{"full_name":"kaji-dev/r","default_branch":"main"}},
					"assignees":[{"login":"fixer"},{"login":"u"}],"labels":[{"name":"bug"},{"name":"no-fix"}]}`)
			}))
			defer srv.Close()
			pr, err := NewForgejo(srv.URL, "t", srv.Client()).GetPullRequest(context.Background(), fixRef)
			if err != nil {
				t.Fatal(err)
			}
			if pr.HeadBranch != "feat/x" || pr.HeadRepo != tc.want || pr.BaseRepo != "kaji-dev/r" || pr.DefaultBranch != "main" ||
				!reflect.DeepEqual(pr.Assignees, []string{"fixer", "u"}) || !reflect.DeepEqual(pr.Labels, []string{"bug", "no-fix"}) {
				t.Errorf("unexpected pr: %+v", pr)
			}
		})
	}
}

func TestCreateComment(t *testing.T) {
	var got struct{ Body string }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/kaji-dev/r/issues/3/comments" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	if err := NewForgejo(srv.URL, "t", srv.Client()).CreateComment(context.Background(), fixRef, "こんにちは"); err != nil {
		t.Fatal(err)
	}
	if got.Body != "こんにちは" {
		t.Errorf("body = %q", got.Body)
	}
}

func unassignServer(t *testing.T, assignees string, patched *[]string, calls *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/kaji-dev/r/issues/3" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodGet:
			io.WriteString(w, `{"assignees":`+assignees+`}`)
		case http.MethodPatch:
			*calls++
			var body struct {
				Assignees []string `json:"assignees"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			*patched = body.Assignees
			io.WriteString(w, `{}`)
		}
	}))
}

func TestUnassignKeepsOthers(t *testing.T) {
	var patched []string
	calls := 0
	srv := unassignServer(t, `[{"login":"Fixer"},{"login":"u"}]`, &patched, &calls)
	defer srv.Close()
	if err := NewForgejo(srv.URL, "t", srv.Client()).Unassign(context.Background(), fixRef, "fixer"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !reflect.DeepEqual(patched, []string{"u"}) {
		t.Errorf("calls=%d patched=%v", calls, patched)
	}
}

func TestUnassignLastAssigneeSendsEmptyList(t *testing.T) {
	var patched []string
	calls := 0
	srv := unassignServer(t, `[{"login":"fixer"}]`, &patched, &calls)
	defer srv.Close()
	if err := NewForgejo(srv.URL, "t", srv.Client()).Unassign(context.Background(), fixRef, "fixer"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || patched == nil || len(patched) != 0 {
		t.Errorf("calls=%d patched=%#v (want empty, non-null list)", calls, patched)
	}
}

func TestUnassignNotAssigned(t *testing.T) {
	var patched []string
	calls := 0
	srv := unassignServer(t, `[{"login":"u"}]`, &patched, &calls)
	defer srv.Close()
	if err := NewForgejo(srv.URL, "t", srv.Client()).Unassign(context.Background(), fixRef, "fixer"); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Errorf("PATCH called %d times", calls)
	}
}
