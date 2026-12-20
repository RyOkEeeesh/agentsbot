package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/prep"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/runner"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status/statustest"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/webhook"
)

type fakeForge struct {
	heads  []string // GetPullRequest のたびに先頭から返す（最後の値は使い回す）
	calls  int
	draft  bool
	states []string          // GetPullRequest のたびの state（空なら "open"）
	diff   string            // 空なら defaultDiff
	files  map[string]string // "commit:path" → 中身（GetFile 用）
	posted []forge.Review

	reviews    []forge.PastReview
	reviewsErr error

	resolved   []int64
	resolveErr error
}

const defaultDiff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n x\n+y\n"

func (f *fakeForge) GetPullRequest(_ context.Context, ref forge.PRRef) (forge.PullRequest, error) {
	i := min(f.calls, len(f.heads)-1)
	f.calls++
	state := "open"
	if len(f.states) > 0 {
		state = f.states[min(f.calls-1, len(f.states)-1)]
	}
	return forge.PullRequest{Ref: ref, HeadSHA: f.heads[i], BaseSHA: "base", MergeBase: "mb", State: state, Draft: f.draft}, nil
}

func (f *fakeForge) GetDiff(context.Context, forge.PRRef) (string, error) {
	if f.diff != "" {
		return f.diff, nil
	}
	return defaultDiff, nil
}

func (f *fakeForge) GetFile(_ context.Context, _ forge.PRRef, commit, path string) ([]byte, error) {
	if c, ok := f.files[commit+":"+path]; ok {
		return []byte(c), nil
	}
	return nil, forge.ErrNotFound
}

func (f *fakeForge) ListReviews(context.Context, forge.PRRef) ([]forge.PastReview, error) {
	return f.reviews, f.reviewsErr
}

func (f *fakeForge) PostReview(_ context.Context, _ forge.PRRef, r forge.Review) error {
	f.posted = append(f.posted, r)
	return nil
}

func (f *fakeForge) ResolveComments(_ context.Context, _ forge.PRRef, ids []int64) error {
	if len(f.posted) == 0 {
		return errors.New("resolved before posting")
	}
	f.resolved = append(f.resolved, ids...)
	return f.resolveErr
}

// fakeRunner は決まった結果を返し、受け取った依頼を覚えておく。
type fakeRunner struct {
	result runner.Result
	err    error
	errs   []error // Review のたびに先頭から返す（尽きたら err）
	got    []runner.Request
}

func (f *fakeRunner) Review(_ context.Context, req runner.Request) (runner.Result, error) {
	f.got = append(f.got, req)
	if n := len(f.got); n <= len(f.errs) {
		return runner.Result{}, f.errs[n-1]
	}
	return f.result, f.err
}

func approve() *fakeRunner {
	return &fakeRunner{result: runner.Result{Verdict: "approve", Summary: "よさそうです"}}
}

var ref = forge.PRRef{Forge: "forgejo", Owner: "o", Repo: "r", Number: 1}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestPostsAgentReviewOncePerDelivery(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}}
	fr := &fakeRunner{result: runner.Result{
		Verdict: "request_changes",
		Summary: "直してほしい点があります",
		Comments: []runner.Comment{
			{Path: "a.go", Line: 2, Body: "ここ"},
			{Path: "a.go", Line: 40, Body: "diff の外"},
		},
	}}
	p := New(ff, fr, quiet(), prep.Options{})

	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"}) // 同じ配信の再送

	if len(ff.posted) != 1 || len(fr.got) != 1 {
		t.Fatalf("posted %d reviews, ran %d", len(ff.posted), len(fr.got))
	}
	if fr.got[0].PR.HeadSHA != "h1" || !strings.Contains(fr.got[0].Prepared.Text, "     2 +y") {
		t.Errorf("request = %+v", fr.got[0])
	}
	r := ff.posted[0]
	if r.CommitID != "h1" || r.Event != forge.EventRequestChanges {
		t.Errorf("review = %+v", r)
	}
	if len(r.Comments) != 1 || r.Comments[0].Path != "a.go" || r.Comments[0].Line != 2 {
		t.Errorf("comments = %+v", r.Comments)
	}
	if !strings.HasPrefix(r.Body, "直してほしい点があります\n") || !strings.Contains(r.Body, "**`a.go:40`**\n\ndiff の外") {
		t.Errorf("body = %s", r.Body)
	}
}

func TestSkipsWhenClosedDuringReview(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}, states: []string{"open", "closed"}}
	New(ff, approve(), quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	if len(ff.posted) != 0 {
		t.Errorf("posted = %+v", ff.posted)
	}
}

func TestRunnerFailureDoesNotPost(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}}
	p := New(ff, &fakeRunner{err: errors.New("agent did not finish")}, quiet(), prep.Options{})
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	if len(ff.posted) != 0 || p.isDone("d1") {
		t.Errorf("posted = %+v", ff.posted)
	}
}

func TestRetriesBadResultOnce(t *testing.T) {
	bad := fmt.Errorf("%w: decode result", runner.ErrBadResult)
	for _, tt := range []struct {
		name         string
		errs         []error
		runs, posted int
		wantErr      error // nil なら種類は問わない
	}{
		{"2 回目で成功", []error{bad}, 2, 1, nil},
		{"2 回とも失敗", []error{bad, bad}, 2, 0, runner.ErrBadResult},
		{"ほかの失敗はやり直さない", []error{errors.New("agent did not finish")}, 1, 0, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ff := &fakeForge{heads: []string{"h1"}}
			fr := approve()
			fr.errs = tt.errs
			err := New(ff, fr, quiet(), prep.Options{}).run(context.Background(), ref, quiet())
			if len(fr.got) != tt.runs || len(ff.posted) != tt.posted || (err == nil) != (tt.posted == 1) {
				t.Errorf("runs = %d, posted = %d, err = %v", len(fr.got), len(ff.posted), err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// 壊れた結果のやり直しは、head が動いたときのやり直しの上限に数えない。
func TestBadResultDoesNotCountAgainstHeadMoveLimit(t *testing.T) {
	// GetPullRequest は実行ごとに冒頭と再チェックで呼ぶ（壊れた結果のときは冒頭だけ）。
	// h1（壊れた結果）→ h1, h2 → h2, h3 → h3, h3（投稿）
	ff := &fakeForge{heads: []string{"h1", "h1", "h2", "h2", "h3", "h3", "h3"}}
	fr := approve()
	fr.errs = []error{fmt.Errorf("%w: decode result", runner.ErrBadResult)}

	if err := New(ff, fr, quiet(), prep.Options{}).run(context.Background(), ref, quiet()); err != nil {
		t.Fatal(err)
	}
	if len(fr.got) != 4 || len(ff.posted) != 1 || ff.posted[0].CommitID != "h3" {
		t.Errorf("runs = %d, posted = %+v", len(fr.got), ff.posted)
	}
}

// cancelingRunner は依頼をキャンセルしてから、壊れた結果を返す。
type cancelingRunner struct {
	cancel context.CancelFunc
	runs   int
}

func (r *cancelingRunner) Review(context.Context, runner.Request) (runner.Result, error) {
	r.runs++
	r.cancel()
	return runner.Result{}, runner.ErrBadResult
}

func TestDoesNotRetryBadResultWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ff := &fakeForge{heads: []string{"h1"}}
	cr := &cancelingRunner{cancel: cancel}

	err := New(ff, cr, quiet(), prep.Options{}).run(ctx, ref, quiet())
	if !errors.Is(err, context.Canceled) || cr.runs != 1 || ff.calls != 1 || len(ff.posted) != 0 {
		t.Errorf("err = %v, runs = %d, calls = %d, posted = %+v", err, cr.runs, ff.calls, ff.posted)
	}
}

func TestRetriesWhenHeadMoves(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1", "h2", "h2"}}
	p := New(ff, approve(), quiet(), prep.Options{})

	if err := p.run(context.Background(), ref, quiet()); err != nil {
		t.Fatal(err)
	}
	if len(ff.posted) != 1 || ff.posted[0].CommitID != "h2" {
		t.Errorf("posted = %+v", ff.posted)
	}
}

func TestGivesUpWhenHeadKeepsMoving(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1", "h2", "h3", "h4", "h5", "h6", "h7"}}
	p := New(ff, approve(), quiet(), prep.Options{})

	if err := p.run(context.Background(), ref, quiet()); !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("err = %v", err)
	}
	if len(ff.posted) != 0 {
		t.Error("should not post")
	}
}

func TestSkipsDraft(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}, draft: true}
	New(ff, approve(), quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref})
	if len(ff.posted) != 0 {
		t.Error("should not post on draft")
	}
}

// approve と言っていても指摘が付いていれば LGTM ではない。
func TestApproveWithCommentsRequestsChanges(t *testing.T) {
	res := runner.Result{Verdict: "approve", Summary: "s", Comments: []runner.Comment{{Path: "a.go", Line: 1, Body: "b"}}}
	if got := buildReview(forge.PullRequest{}, prep.Prepared{}, res, nil).Event; got != forge.EventRequestChanges {
		t.Errorf("event = %q, want %q", got, forge.EventRequestChanges)
	}
}

func TestEventFor(t *testing.T) {
	cases := map[Verdict]forge.ReviewEvent{
		VerdictApprove:        forge.EventApprove,
		VerdictComment:        forge.EventRequestChanges,
		VerdictRequestChanges: forge.EventRequestChanges,
		"unknown":             forge.EventRequestChanges,
	}
	for v, want := range cases {
		if got := EventFor(v); got != want {
			t.Errorf("EventFor(%q) = %q, want %q", v, got, want)
		}
	}
}

func TestReRequestOnSameHeadReviewsAgain(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}}
	p := New(ff, approve(), quiet(), prep.Options{})

	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d2"}) // 人による再依頼

	if len(ff.posted) != 2 {
		t.Fatalf("posted %d reviews, want 2", len(ff.posted))
	}
}

func TestForgetsOldDeliveries(t *testing.T) {
	p := New(&fakeForge{heads: []string{"h1"}}, approve(), quiet(), prep.Options{})
	for i := range maxRememberedDeliveries + 1 {
		p.markDone(strconv.Itoa(i))
	}
	if len(p.done) != maxRememberedDeliveries || len(p.doneOrder) != maxRememberedDeliveries {
		t.Errorf("remembered %d / %d", len(p.done), len(p.doneOrder))
	}
}

func TestExcludedFilesAreNotSentButListed(t *testing.T) {
	goSum := "diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n-x v1\n+x v2\n"
	ff := &fakeForge{heads: []string{"h1"}, diff: goSum + defaultDiff}
	fr := approve()
	New(ff, fr, quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})

	if len(ff.posted) != 1 {
		t.Fatalf("posted %d reviews", len(ff.posted))
	}
	if text := fr.got[0].Prepared.Text; strings.Contains(text, "go.sum") || !strings.Contains(text, "a.go") {
		t.Errorf("sent text = %s", text)
	}
	if r := ff.posted[0]; r.Event != forge.EventApprove || !strings.Contains(r.Body, "- `go.sum`: 除外パターン `go.sum`") {
		t.Errorf("review = %+v", r)
	}
}

func TestIgnoreFileFromBase(t *testing.T) {
	gen := "diff --git a/gen/x.go b/gen/x.go\n--- a/gen/x.go\n+++ b/gen/x.go\n@@ -1 +1 @@\n-a\n+b\n"
	goSum := "diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n-x v1\n+x v2\n"
	ff := &fakeForge{
		heads: []string{"h1"},
		diff:  gen + goSum + defaultDiff,
		files: map[string]string{"base:.reviewbotignore": "# 生成物\ngen/\n\n!go.sum\n"},
	}
	New(ff, approve(), quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})

	if len(ff.posted) != 1 {
		t.Fatalf("posted %d reviews", len(ff.posted))
	}
	body := ff.posted[0].Body
	if !strings.Contains(body, "- `gen/x.go`: 除外パターン `gen/`") || strings.Contains(body, "`go.sum`") ||
		!strings.Contains(body, "<details>") {
		t.Errorf("body = %s", body)
	}
}

func TestLockFileIsSummarized(t *testing.T) {
	goSum := "diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n-x v1 h1:a\n+x v2 h1:b\n"
	ff := &fakeForge{
		heads: []string{"h1"},
		diff:  goSum + defaultDiff,
		files: map[string]string{
			"mb:go.sum":   "x v1 h1:a\n", // 比べる起点は base の先端ではなく分岐点
			"base:go.sum": "x v0 h1:z\n",
			"h1:go.sum":   "x v2 h1:b\n",
		},
	}
	New(ff, approve(), quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})

	if len(ff.posted) != 1 {
		t.Fatalf("posted %d reviews", len(ff.posted))
	}
	body := ff.posted[0].Body
	if !strings.Contains(body, "=== go.sum (依存の変更: 追加 0・更新 1・削除 0) ===\n更新:\n- x v1 → v2\n") {
		t.Errorf("body = %s", body)
	}
}

func TestLockFileSummaryFailureDoesNotStopReview(t *testing.T) {
	goSum := "diff --git a/go.sum b/go.sum\n--- a/go.sum\n+++ b/go.sum\n@@ -1 +1 @@\n-x v1 h1:a\n+x v2 h1:b\n"
	ff := &fakeForge{
		heads: []string{"h1"},
		diff:  goSum + defaultDiff,
		files: map[string]string{"h1:go.sum": "broken\n"},
	}
	New(ff, approve(), quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})

	if len(ff.posted) != 1 || !strings.Contains(ff.posted[0].Body, "go.sum (依存の変更を要約できませんでした)") {
		t.Errorf("posted = %+v", ff.posted)
	}
}

func TestUnresolvedRequestsChanges(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}}
	fr := &fakeRunner{result: runner.Result{Verdict: "approve", Summary: "s", Unresolved: []string{"a.go:3 nil"}}}
	New(ff, fr, quiet(), prep.Options{}).Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	if len(ff.posted) != 1 || ff.posted[0].Event != forge.EventRequestChanges || !strings.Contains(ff.posted[0].Body, "### 未解消の指摘\n\n- a.go:3 nil\n") {
		t.Errorf("posted = %+v", ff.posted)
	}
}

func TestPassesPastReviews(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}, reviews: []forge.PastReview{{Body: "前"}}}
	fr := approve()
	p := New(ff, fr, quiet(), prep.Options{})
	p.Reviewer = "reviewer"
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	if len(fr.got) != 1 || len(fr.got[0].Past) != 1 || fr.got[0].Past[0].Body != "前" || fr.got[0].Reviewer != "reviewer" {
		t.Errorf("request = %+v", fr.got)
	}
}

func TestResolvesFixedComments(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}, resolveErr: errors.New("login failed"), reviews: []forge.PastReview{
		{Author: "reviewer", Comments: []forge.PastComment{
			{ID: 1, Author: "reviewer", Path: "a.go", Line: 3},
			{ID: 2, Author: "agent", Path: "a.go", Line: 3},                    // 1 への返信
			{ID: 3, Author: "reviewer", Path: "a.go", Line: 9},                 // エージェントが挙げていない
			{ID: 4, Author: "reviewer", Path: "b.go", Line: 1, Resolved: true}, // 解決済み
			{ID: 7, Author: "reviewer", Path: "a.go", Line: 3, Old: true},      // 旧ファイル側の別のスレッド
			{ID: 0, Author: "reviewer", Path: "c.go", Line: 1},                 // ID が取れていない
			{ID: 9, Author: "agent", Path: "c.go", Line: 1},                    // 先頭の ID が無いスレッドへの返信
			{ID: 0, Author: "agent", Path: "a.go", Line: 9},                    // 3 への返信で ID が取れていない
		}},
		{Author: "reviewer", Comments: []forge.PastComment{{ID: 5, Author: "reviewer", Path: "a.go", Line: 3}}}, // 同じ行の別のスレッド
		{Author: "kaji", Comments: []forge.PastComment{
			{ID: 6, Author: "kaji", Path: "a.go", Line: 3},     // 人の指摘
			{ID: 8, Author: "reviewer", Path: "a.go", Line: 3}, // 人の指摘への bot の返信
		}},
	}}
	fr := &fakeRunner{result: runner.Result{Verdict: "approve", Summary: "s", Resolved: []int64{0, 1, 2, 4, 5, 6, 7, 8, 9, 99}}}
	p := New(ff, fr, quiet(), prep.Options{})
	p.Reviewer = "Reviewer"
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	if !reflect.DeepEqual(ff.resolved, []int64{1, 7, 5}) {
		t.Errorf("resolved = %v", ff.resolved)
	}
	// 解決に失敗しても、投稿済みのレビューはやり直さない
	if len(ff.posted) != 1 || !p.isDone("d1") {
		t.Errorf("posted %d, done %v", len(ff.posted), p.isDone("d1"))
	}
}

func TestListReviewsFailureDoesNotPost(t *testing.T) {
	ff := &fakeForge{heads: []string{"h1"}, reviewsErr: errors.New("boom")}
	fr := approve()
	p := New(ff, fr, quiet(), prep.Options{})
	p.Handle(context.Background(), webhook.Event{Ref: ref, Delivery: "d1"})
	if len(fr.got) != 0 || len(ff.posted) != 0 || p.isDone("d1") {
		t.Errorf("ran %d, posted %+v", len(fr.got), ff.posted)
	}
}

// reviewFunc は関数を Runner にする。
type reviewFunc func(ctx context.Context) (runner.Result, error)

func (f reviewFunc) Review(ctx context.Context, _ runner.Request) (runner.Result, error) {
	return f(ctx)
}

func TestRecordsResult(t *testing.T) {
	ok := runner.Result{Verdict: "approve", Summary: "ok"}
	two := runner.Result{Verdict: "request_changes", Summary: "x", Comments: []runner.Comment{{Path: "a.go", Line: 2, Body: "a"}, {Path: "a.go", Line: 40, Body: "b"}}}
	// 前の指摘が直っていないだけの再レビュー。行コメントは出し直さないが、件数には数える
	old := runner.Result{Verdict: "request_changes", Summary: "x", Unresolved: []string{"a.go:2 a", "a.go:40 b"}, Comments: []runner.Comment{{Path: "a.go", Line: 2, Body: "new"}}}
	for _, c := range []struct {
		name   string
		draft  bool
		result runner.Result
		err    error
		want   *status.Result // nil なら最近の結果に載らない
	}{
		{"承認", false, ok, nil, &status.Result{Kind: status.ResultApproved}},
		{"指摘あり", false, two, nil, &status.Result{Kind: status.ResultChangesRequested, Comments: 2}},
		{"未解消あり", false, old, nil, &status.Result{Kind: status.ResultChangesRequested, Comments: 3}},
		{"失敗", false, runner.Result{}, errors.New("壊れた\n2 行目"), &status.Result{Kind: status.ResultFailed, Text: "run review: 壊れた"}},
		{"中断", false, runner.Result{}, context.Canceled, &status.Result{Kind: status.ResultCanceled}},
		{"draft", true, ok, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := New(&fakeForge{heads: []string{"h1"}, draft: c.draft}, &fakeRunner{result: c.result, err: c.err}, quiet(), prep.Options{})
			s := statustest.Run(t, status.Job{}, func(ctx context.Context, _ *status.Board) {
				p.Handle(ctx, webhook.Event{Ref: ref, Delivery: "d"})
			})
			var got *status.Result
			if len(s.Recent) == 1 {
				got = s.Recent[0].Result
				if got.Comments == 0 && got.Text == "" && got.Kind == status.ResultApproved && s.Recent[0].Stage != status.StagePost {
					t.Errorf("stage = %q", s.Recent[0].Stage)
				}
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("result = %+v, want %+v", got, c.want)
			}
		})
	}
}

// やり直すときは準備の段階に戻り、前の観点を消して、回数を増やす。
func TestRecordsRetry(t *testing.T) {
	for name, c := range map[string]struct {
		heads []string
		first error
	}{
		"head が動いた": {[]string{"h1", "h2", "h2"}, nil},
		"壊れた結果":     {[]string{"h1"}, runner.ErrBadResult},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []status.Job
			statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
				rn := reviewFunc(func(ctx context.Context) (runner.Result, error) {
					s, _ := b.Snapshot()
					seen = append(seen, s.Running[0])
					status.Update(ctx, func(j *status.Job) { j.Stage, j.Viewpoint = status.StageAI, 4 })
					if len(seen) == 1 && c.first != nil {
						return runner.Result{}, c.first
					}
					return runner.Result{Verdict: "approve", Summary: "ok"}, nil
				})
				New(&fakeForge{heads: c.heads}, rn, quiet(), prep.Options{}).Handle(ctx, webhook.Event{Ref: ref})
			})
			if len(seen) != 2 || seen[0].Retry != 0 || seen[1].Retry != 1 || seen[1].Stage != status.StagePrepare || seen[1].Viewpoint != 0 {
				t.Errorf("seen = %+v", seen)
			}
		})
	}
}
