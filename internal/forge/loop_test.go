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

func TestListComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/kaji-dev/r/issues/3/comments" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch r.URL.Query().Get("page") {
		case "1":
			io.WriteString(w, `[{"body":"a","user":{"login":"agent"}},{"body":"b","user":{"login":"u"}}]`)
		case "2":
			io.WriteString(w, `[{"body":"c","user":{"login":"agent"}}]`)
		default:
			io.WriteString(w, `[]`)
		}
	}))
	defer srv.Close()
	got, err := NewForgejo(srv.URL, "t", srv.Client()).ListComments(context.Background(), fixRef)
	if err != nil {
		t.Fatal(err)
	}
	want := []Comment{{Author: "agent", Body: "a"}, {Author: "u", Body: "b"}, {Author: "agent", Body: "c"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListComments = %+v", got)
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
