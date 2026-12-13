package forge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestForgejoGetPullRequestAndDiff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "token tkn" {
			t.Errorf("Authorization = %q", got)
		}
		switch r.URL.Path {
		case "/api/v1/repos/kaji-dev/kakebo/pulls/7":
			io.WriteString(w, `{"number":7,"title":"t","body":"b","state":"open","draft":true,"user":{"login":"agent"},"head":{"sha":"h1"},"base":{"sha":"b1"},"merge_base":"m1","html_url":"https://f/kaji-dev/kakebo/pulls/7"}`)
		case "/api/v1/repos/kaji-dev/kakebo/pulls/7.diff":
			io.WriteString(w, "diff --git a/x b/x\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewForgejo(srv.URL+"/", "tkn", srv.Client())
	ref := PRRef{Forge: "forgejo", Owner: "kaji-dev", Repo: "kakebo", Number: 7}

	pr, err := c.GetPullRequest(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if pr.HeadSHA != "h1" || pr.BaseSHA != "b1" || pr.MergeBase != "m1" || pr.URL != "https://f/kaji-dev/kakebo/pulls/7" || !pr.Draft || pr.Author != "agent" || pr.State != "open" {
		t.Errorf("unexpected pr: %+v", pr)
	}

	diff, err := c.GetDiff(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if diff != "diff --git a/x b/x\n" {
		t.Errorf("diff = %q", diff)
	}
}

func TestForgejoPostReview(t *testing.T) {
	var got forgejoCreateReview
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/o/r/pulls/1/reviews" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	c := NewForgejo(srv.URL, "tkn", srv.Client())
	ref := PRRef{Forge: "forgejo", Owner: "o", Repo: "r", Number: 1}
	err := c.PostReview(context.Background(), ref, Review{
		CommitID: "abc",
		Event:    EventComment,
		Body:     "summary",
		Comments: []ReviewComment{{Path: "a.go", Line: 3, Body: "x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Event != "COMMENT" || got.CommitID != "abc" || len(got.Comments) != 1 || got.Comments[0].NewPosition != 3 {
		t.Errorf("unexpected request: %+v", got)
	}
}

func TestForgejoPostReviewRejectsUnknownEvent(t *testing.T) {
	c := NewForgejo("http://invalid.example", "tkn", nil)
	err := c.PostReview(context.Background(), PRRef{}, Review{CommitID: "abc", Event: "PENDING"})
	if err == nil {
		t.Fatal("expected error for PENDING")
	}
}

func TestForgejoGetFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/repos/o/r/raw/.reviewbotignore" && r.URL.Query().Get("ref") == "b1" {
			io.WriteString(w, "dist/\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewForgejo(srv.URL, "tkn", srv.Client())
	ref := PRRef{Forge: "forgejo", Owner: "o", Repo: "r", Number: 1}

	b, err := c.GetFile(context.Background(), ref, "b1", ".reviewbotignore")
	if err != nil || string(b) != "dist/\n" {
		t.Fatalf("GetFile = %q, %v", b, err)
	}
	if _, err := c.GetFile(context.Background(), ref, "other", ".reviewbotignore"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestForgejoListReviews(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path + "?" + r.URL.Query().Get("page") {
		case "/api/v1/repos/o/r/pulls/1/reviews?1":
			io.WriteString(w, `[{"id":1,"state":"REQUEST_CHANGES","commit_id":"c1","body":"総評","comments_count":2,"user":{"login":"reviewer"}},{"id":2,"state":"PENDING","comments_count":1}]`)
		case "/api/v1/repos/o/r/pulls/1/reviews?2":
			io.WriteString(w, `[{"id":3,"state":"REQUEST_REVIEW","comments_count":1},{"id":4,"state":"COMMENT","body":"b4","comments_count":0,"user":null}]`)
		case "/api/v1/repos/o/r/pulls/1/reviews?3":
			io.WriteString(w, `[]`)
		case "/api/v1/repos/o/r/pulls/1/reviews/1/comments?":
			io.WriteString(w, `[{"path":"a.go","body":"x","position":3,"resolver":null,"user":{"login":"reviewer"}},{"path":"a.go","body":"y","position":0,"original_position":7,"resolver":{"login":"u"},"user":{"login":"u"}}]`)
		default:
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := NewForgejo(srv.URL, "tkn", srv.Client()).ListReviews(context.Background(), PRRef{Owner: "o", Repo: "r", Number: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := []PastReview{
		{ID: 1, Author: "reviewer", State: "REQUEST_CHANGES", CommitID: "c1", Body: "総評", Comments: []PastComment{
			{Author: "reviewer", Path: "a.go", Body: "x", Line: 3},
			{Author: "u", Path: "a.go", Body: "y", Line: 7, Old: true, Resolved: true},
		}},
		{ID: 4, State: "COMMENT", Body: "b4"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reviews = %+v", got)
	}
}
