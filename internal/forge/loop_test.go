package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// Forgejo の issue コメント一覧は page を無視して毎回全件を返す（2026-12-11 に実機で確認）。
func TestListComments(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/kaji-dev/r/issues/3/comments" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if calls++; calls > 1 {
			http.Error(w, "called again", http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, `[{"body":"a","user":{"login":"agent"}},{"body":"b","user":{"login":"u"}}]`)
	}))
	defer srv.Close()
	got, err := NewForgejo(srv.URL, "t", srv.Client()).ListComments(context.Background(), fixRef)
	if err != nil {
		t.Fatal(err)
	}
	want := []Comment{{Author: "agent", Body: "a"}, {Author: "u", Body: "b"}}
	if !reflect.DeepEqual(got, want) || calls != 1 {
		t.Errorf("ListComments = %+v, calls = %d", got, calls)
	}
}

func TestRequestReview(t *testing.T) {
	var got struct{ Reviewers []string }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/kaji-dev/r/pulls/3/requested_reviewers" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	if err := NewForgejo(srv.URL, "t", srv.Client()).RequestReview(context.Background(), fixRef, "reviewer"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Reviewers, []string{"reviewer"}) {
		t.Errorf("reviewers = %v", got.Reviewers)
	}
}

func TestReplyComment(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/kaji-dev/r/pulls/3/reviews/9/comments" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		got = append(got, m)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	f := NewForgejo(srv.URL, "t", srv.Client())
	for _, c := range []PastComment{{Path: "a.go", Line: 3}, {Path: "b.go", Line: 7, Old: true}} {
		if err := f.ReplyComment(context.Background(), fixRef, 9, c, "返信"); err != nil {
			t.Fatal(err)
		}
	}
	want := []map[string]any{
		{"path": "a.go", "body": "返信", "new_position": float64(3)},
		{"path": "b.go", "body": "返信", "old_position": float64(7)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bodies = %v", got)
	}
}
