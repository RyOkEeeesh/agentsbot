package pipeline

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/webhook"
)

type fakeForge struct {
	heads  []string // GetPullRequest のたびに先頭から返す（最後の値は使い回す）
	calls  int
	draft  bool
	posted []forge.Review
}

func (f *fakeForge) GetPullRequest(_ context.Context, ref forge.PRRef) (forge.PullRequest, error) {
	i := min(f.calls, len(f.heads)-1)
	f.calls++
	return forge.PullRequest{Ref: ref, HeadSHA: f.heads[i], State: "open", Draft: f.draft}, nil
}

func (f *fakeForge) GetDiff(context.Context, forge.PRRef) (string, error) {
	return "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n x\n+y\n", nil
}

func (f *fakeForge) PostReview(_ context.Context, _ forge.PRRef, r forge.Review) error {
	f.posted = append(f.posted, r)
	return nil
}

var ref = forge.PRRef{Forge: "forgejo", Owner: "o", Repo: "r", Number: 1}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestPostsFixedReviewOncePerDelivery(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}}
	p := New(ff, quiet())

	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"}) // 同じ配信の再送

	if len(ff.posted) != 1 {
		t.Fatalf("posted %d reviews", len(ff.posted))
	}
	r := ff.posted[0]
	if r.CommitID != "h1" || r.Event != forge.EventApprove {
		t.Errorf("review = %+v", r)
	}
	if len(r.Comments) != 1 || r.Comments[0].Path != "a.go" || r.Comments[0].Line != 2 {
		t.Errorf("comments = %+v", r.Comments)
	}
}

func TestRetriesWhenHeadMoves(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1", "h2", "h2"}}
	p := New(ff, quiet())

	if err := p.run(context.Background(), ref, quiet()); err != nil {
		t.Fatal(err)
	}
	if len(ff.posted) != 1 || ff.posted[0].CommitID != "h2" {
		t.Errorf("posted = %+v", ff.posted)
	}
}

func TestGivesUpWhenHeadKeepsMoving(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1", "h2", "h3", "h4", "h5", "h6", "h7"}}
	p := New(ff, quiet())

	if err := p.run(context.Background(), ref, quiet()); !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("err = %v", err)
	}
	if len(ff.posted) != 0 {
		t.Error("should not post")
	}
}

func TestSkipsDraft(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}, draft: true}
	New(ff, quiet()).Handle(context.Background(), webhook.Event{Ref: ref})
	if len(ff.posted) != 0 {
		t.Error("should not post on draft")
	}
}

func TestEventFor(t *testing.T) {
	cases := map[Verdict]forge.ReviewEvent{
		VerdictApprove:        forge.EventApprove,
		VerdictComment:        forge.EventApprove,
		VerdictRequestChanges: forge.EventRequestChanges,
		"unknown":             forge.EventApprove,
	}
	for v, want := range cases {
		if got := EventFor(v); got != want {
			t.Errorf("EventFor(%q) = %q, want %q", v, got, want)
		}
	}
}

func TestReRequestOnSameHeadReviewsAgain(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}}
	p := New(ff, quiet())

	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d2"}) // 人による再依頼

	if len(ff.posted) != 2 {
		t.Fatalf("posted %d reviews, want 2", len(ff.posted))
	}
}

func TestForgetsOldDeliveries(t *testing.T) {
	p := New(&fakeForge{heads: []string{"h1"}}, quiet())
	for i := range maxRememberedDeliveries + 1 {
		p.markDone(strconv.Itoa(i))
	}
	if len(p.done) != maxRememberedDeliveries || len(p.doneOrder) != maxRememberedDeliveries {
		t.Errorf("remembered %d / %d", len(p.done), len(p.doneOrder))
	}
}
