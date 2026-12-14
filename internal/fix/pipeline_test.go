package fix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/webhook"
)

type fakeForge struct {
	prs         []forge.PullRequest // GetPullRequest のたびに先頭から返す（最後の値は使い回す）
	calls       int
	prErrAt     int // この回（1 始まり）の GetPullRequest をエラーにする。0 なら失敗しない
	reviews     []forge.PastReview
	reviewsErr  error
	comments    []string
	unassign    []string
	existing    []forge.Comment // ListComments が返す、前からあるコメント
	reviewReq   []string
	commentsErr error
	replies     []string          // "reviewID path:line body"
	replyErr    error             // ReplyComment が返すエラー
	files       map[string]string // GetFile が返す "commit:path" の中身。なければ ErrNotFound
	fileErr     error
}

func (f *fakeForge) GetFile(_ context.Context, _ forge.PRRef, commit, path string) ([]byte, error) {
	if f.fileErr != nil {
		return nil, f.fileErr
	}
	if s, ok := f.files[commit+":"+path]; ok {
		return []byte(s), nil
	}
	return nil, forge.ErrNotFound
}

func (f *fakeForge) ReplyComment(_ context.Context, _ forge.PRRef, reviewID int64, c forge.PastComment, body string) error {
	if f.replyErr != nil {
		return f.replyErr
	}
	f.replies = append(f.replies, fmt.Sprintf("%d %s:%d %s", reviewID, c.Path, c.Line, body))
	return nil
}

func (f *fakeForge) ListComments(context.Context, forge.PRRef) ([]forge.Comment, error) {
	return f.existing, f.commentsErr
}

func (f *fakeForge) RequestReview(_ context.Context, _ forge.PRRef, login string) error {
	f.reviewReq = append(f.reviewReq, login)
	return nil
}

func (f *fakeForge) GetPullRequest(context.Context, forge.PRRef) (forge.PullRequest, error) {
	pr := f.prs[min(f.calls, len(f.prs)-1)]
	f.calls++
	if f.calls == f.prErrAt {
		return forge.PullRequest{}, errors.New("api down")
	}
	return pr, nil
}
func (f *fakeForge) ListReviews(context.Context, forge.PRRef) ([]forge.PastReview, error) {
	return f.reviews, f.reviewsErr
}
func (f *fakeForge) CreateComment(ctx context.Context, _ forge.PRRef, body string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.comments = append(f.comments, body)
	return nil
}
func (f *fakeForge) Unassign(ctx context.Context, _ forge.PRRef, login string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.unassign = append(f.unassign, login)
	return nil
}

type fakeAgent struct {
	change Change
	err    error
	wait   bool // ctx が終わるまで待ってから ctx.Err() を返す
	calls  int
	check  []string // 渡された確認コマンド
}

func (a *fakeAgent) Fix(ctx context.Context, _ forge.PullRequest, _ string, check []string) (Change, error) {
	a.calls++
	a.check = check
	if a.wait {
		<-ctx.Done()
		return Change{}, ctx.Err()
	}
	return a.change, a.err
}

type fakePusher struct {
	pushed []string
	err    error
}

func (p *fakePusher) Push(_ context.Context, gitDir string, _ forge.PullRequest, sha string) error {
	p.pushed = append(p.pushed, gitDir+"@"+sha)
	return p.err
}

var openPR = forge.PullRequest{
	Ref: forge.PRRef{Forge: "forgejo", Owner: "kaji-dev", Repo: "r", Number: 3}, State: "open", HeadSHA: "h1",
	HeadBranch: "feat/x", HeadRepo: "kaji-dev/r", BaseRepo: "kaji-dev/r", DefaultBranch: "main", Assignees: []string{"Fixer"},
}

var pendingReview = []forge.PastReview{{Author: "reviewer", State: "REQUEST_CHANGES", Body: "直して"}}

var goodChange = Change{
	Result: Result{Fixed: []string{"a.go:3 を直した"}, Skipped: []Skip{{Item: "b.go:9", Reason: "仕様どおり"}}},
	Commit: "c1", Files: []string{"a.go"}, GitDir: "/repo/.git",
}

func run(t *testing.T, f *fakeForge, a *fakeAgent, ctx context.Context) *fakePusher {
	t.Helper()
	return runWith(t, f, a, &fakePusher{}, ctx)
}

func runWith(t *testing.T, f *fakeForge, a *fakeAgent, p *fakePusher, ctx context.Context) *fakePusher {
	t.Helper()
	return runEvent(t, f, a, p, ctx, "")
}

// requestedBy が空でなければ、その人の変更要求で自動に起きたイベントにする。
func runEvent(t *testing.T, f *fakeForge, a *fakeAgent, p *fakePusher, ctx context.Context, requestedBy string) *fakePusher {
	t.Helper()
	pl := &Pipeline{Forge: f, Agent: a, Pusher: p, Fixer: "fixer", Reviewer: "reviewer", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	pl.Handle(ctx, webhook.Event{Ref: openPR.Ref, Delivery: "d", Auto: requestedBy != "", RequestedBy: requestedBy})
	return p
}

func with(mod func(*forge.PullRequest)) forge.PullRequest {
	pr := openPR
	mod(&pr)
	return pr
}

// 終わり方にかかわらず、コメントと担当者の解除はちょうど 1 回。
func assertReported(t *testing.T, f *fakeForge, want string) {
	t.Helper()
	if len(f.comments) != 1 || len(f.unassign) != 1 || f.unassign[0] != "fixer" {
		t.Fatalf("comments=%q unassign=%v", f.comments, f.unassign)
	}
	if !strings.Contains(f.comments[0], want) {
		t.Errorf("comment %q does not contain %q", f.comments[0], want)
	}
}

func TestNotAssignedDoesNothing(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{with(func(p *forge.PullRequest) { p.Assignees = []string{"u"} })}, reviews: pendingReview}
	a := &fakeAgent{change: goodChange}
	run(t, f, a, context.Background())
	if len(f.comments)+len(f.unassign)+a.calls != 0 {
		t.Errorf("comments=%v unassign=%v agent=%d", f.comments, f.unassign, a.calls)
	}
}

func TestRefusesBeforeAgent(t *testing.T) {
	for name, pr := range map[string]forge.PullRequest{
		"fork":           with(func(p *forge.PullRequest) { p.HeadRepo = "someone/r" }),
		"head repo gone": with(func(p *forge.PullRequest) { p.HeadRepo = "" }),
		"default branch": with(func(p *forge.PullRequest) { p.HeadBranch = "main" }),
		"closed":         with(func(p *forge.PullRequest) { p.State = "closed" }),
		"draft":          with(func(p *forge.PullRequest) { p.Draft = true }),
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeForge{prs: []forge.PullRequest{pr}, reviews: pendingReview}
			a := &fakeAgent{change: goodChange}
			p := run(t, f, a, context.Background())
			if a.calls != 0 || len(p.pushed) != 0 {
				t.Errorf("agent=%d pushed=%v", a.calls, p.pushed)
			}
			assertReported(t, f, "")
		})
	}
}

func TestNoPending(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: []forge.PastReview{{State: "APPROVED", Body: "LGTM"}}}
	a := &fakeAgent{change: goodChange}
	run(t, f, a, context.Background())
	if a.calls != 0 {
		t.Error("agent ran without pending reviews")
	}
	assertReported(t, f, "直す指摘がありません")
}

func TestAgentRefusal(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	p := run(t, f, &fakeAgent{err: Refusal{Reason: "PR に `.agents` がある"}}, context.Background())
	if len(p.pushed) != 0 {
		t.Error("pushed")
	}
	assertReported(t, f, "PR に `.agents` がある")
}

func TestAgentErrorUnassigns(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	run(t, f, &fakeAgent{err: errors.New("agent did not finish within 30m0s")}, context.Background())
	assertReported(t, f, "agent did not finish within 30m0s")
}

func TestNoChanges(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	c := goodChange
	c.Commit, c.Files = "", nil
	p := run(t, f, &fakeAgent{change: c}, context.Background())
	if len(p.pushed) != 0 {
		t.Error("pushed")
	}
	assertReported(t, f, "変更がありません")
}

// 変更なしのように push しない終わり方も、ログに 1 行残る。
func TestFinishedIsLogged(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	c := goodChange
	c.Commit, c.Files = "", nil
	var buf bytes.Buffer
	pl := &Pipeline{Forge: f, Agent: &fakeAgent{change: c}, Pusher: &fakePusher{}, Fixer: "fixer", Reviewer: "reviewer", Log: slog.New(slog.NewTextHandler(&buf, nil))}
	pl.Handle(context.Background(), webhook.Event{Ref: openPR.Ref, Delivery: "d"})
	if got := buf.String(); !strings.Contains(got, `msg="fix finished"`) || !strings.Contains(got, "pushed=false") || !strings.Contains(got, "result=変更がありません。") {
		t.Errorf("log = %s", got)
	}
}

func TestForbiddenFiles(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	c := goodChange
	c.Files = []string{"a.go", ".github/workflows/x.yml"}
	p := run(t, f, &fakeAgent{change: c}, context.Background())
	if len(p.pushed) != 0 {
		t.Error("pushed")
	}
	assertReported(t, f, ".github/workflows/x.yml")
}

func TestHeadMovedNoPush(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR, with(func(p *forge.PullRequest) { p.HeadSHA = "h2" })}, reviews: pendingReview}
	a := &fakeAgent{change: goodChange}
	p := run(t, f, a, context.Background())
	if len(p.pushed) != 0 || a.calls != 1 {
		t.Errorf("pushed=%v agent=%d", p.pushed, a.calls)
	}
	assertReported(t, f, "push")
}

func TestClosedDuringFixNoPush(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR, with(func(p *forge.PullRequest) { p.State = "closed" })}, reviews: pendingReview}
	p := run(t, f, &fakeAgent{change: goodChange}, context.Background())
	if len(p.pushed) != 0 {
		t.Error("pushed")
	}
	assertReported(t, f, "")
}

func TestPushesAndReports(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	p := run(t, f, &fakeAgent{change: goodChange}, context.Background())
	if len(p.pushed) != 1 || p.pushed[0] != "/repo/.git@c1" {
		t.Errorf("pushed=%v", p.pushed)
	}
	assertReported(t, f, "a.go:3 を直した")
	for _, s := range []string{"b.go:9", "仕様どおり", "c1"} {
		if !strings.Contains(f.comments[0], s) {
			t.Errorf("comment does not contain %q", s)
		}
	}
}

func TestCanceledUnassigns(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	ctx, cancel := context.WithCancel(context.Background())
	a := &fakeAgent{wait: true}
	done := make(chan struct{})
	go func() {
		run(t, f, a, ctx)
		close(done)
	}()
	cancel()
	<-done
	assertReported(t, f, "中断")
}

// 停止で待機中のまま呼ばれたジョブも、担当者から外して中断をコメントする。
func TestStoppedBeforeStartUnassigns(t *testing.T) {
	f := &fakeForgeCtx{fakeForge: fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &fakeAgent{change: goodChange}
	p := &fakePusher{}
	pl := &Pipeline{Forge: f, Agent: a, Pusher: p, Fixer: "fixer", Reviewer: "reviewer", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	pl.Handle(ctx, webhook.Event{Ref: openPR.Ref})
	if a.calls != 0 || len(p.pushed) != 0 {
		t.Errorf("agent=%d pushed=%v", a.calls, p.pushed)
	}
	assertReported(t, &f.fakeForge, "中断")
}

// fakeForgeCtx は本物と同じく、止まった ctx では API を呼べない。
type fakeForgeCtx struct{ fakeForge }

func (f *fakeForgeCtx) GetPullRequest(ctx context.Context, ref forge.PRRef) (forge.PullRequest, error) {
	if err := ctx.Err(); err != nil {
		return forge.PullRequest{}, err
	}
	return f.fakeForge.GetPullRequest(ctx, ref)
}

func (f *fakeForgeCtx) ListReviews(ctx context.Context, ref forge.PRRef) ([]forge.PastReview, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.fakeForge.ListReviews(ctx, ref)
}

func TestPushErrorReported(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	runWith(t, f, &fakeAgent{change: goodChange}, &fakePusher{err: errors.New("rejected: non-fast-forward")}, context.Background())
	assertReported(t, f, "rejected: non-fast-forward")
}

func TestListReviewsErrorReported(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviewsErr: errors.New("reviews down")}
	a := &fakeAgent{change: goodChange}
	run(t, f, a, context.Background())
	if a.calls != 0 {
		t.Error("agent ran without reviews")
	}
	assertReported(t, f, "reviews down")
}

func TestRecheckBeforePush(t *testing.T) {
	for name, f := range map[string]*fakeForge{
		"turned draft": {prs: []forge.PullRequest{openPR, with(func(p *forge.PullRequest) { p.Draft = true })}},
		"api error":    {prs: []forge.PullRequest{openPR}, prErrAt: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f.reviews = pendingReview
			p := run(t, f, &fakeAgent{change: goodChange}, context.Background())
			if len(p.pushed) != 0 {
				t.Error("pushed")
			}
			assertReported(t, f, "")
		})
	}
}

func TestManualDoesNotRequestReview(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: pendingReview}
	run(t, f, &fakeAgent{change: goodChange}, context.Background())
	if len(f.reviewReq) != 0 || strings.Contains(f.comments[0], autoMark) {
		t.Errorf("reviewReq=%v comment=%q", f.reviewReq, f.comments[0])
	}
}

var notAssigned = with(func(p *forge.PullRequest) { p.Assignees = nil })

func TestAutoPushesAndRequestsReview(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{notAssigned}, reviews: pendingReview,
		existing: []forge.Comment{{Author: "fixer", Body: "x " + autoMark}, {Author: "u", Body: autoMark}, {Author: "u", Body: autoMark}}}
	p := runEvent(t, f, &fakeAgent{change: goodChange}, &fakePusher{}, context.Background(), "Reviewer")
	if len(p.pushed) != 1 || len(f.reviewReq) != 1 || f.reviewReq[0] != "Reviewer" {
		t.Errorf("pushed=%v reviewReq=%v", p.pushed, f.reviewReq)
	}
	if len(f.comments) != 1 || !strings.Contains(f.comments[0], autoMark) {
		t.Errorf("comments=%q, want one with the auto mark", f.comments)
	}
	if len(f.unassign) != 0 {
		t.Errorf("unassigned although not assigned: %v", f.unassign)
	}
}

func TestAutoWithoutPushDoesNotRequestReview(t *testing.T) {
	c := goodChange
	c.Commit, c.Files = "", nil
	for name, a := range map[string]*fakeAgent{
		"no changes":  {change: c},
		"agent error": {err: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeForge{prs: []forge.PullRequest{notAssigned}, reviews: pendingReview}
			runEvent(t, f, a, &fakePusher{}, context.Background(), "Reviewer")
			if len(f.reviewReq) != 0 {
				t.Errorf("reviewReq=%v", f.reviewReq)
			}
			if len(f.comments) != 1 || !strings.Contains(f.comments[0], autoMark) {
				t.Errorf("comments=%q", f.comments)
			}
		})
	}
}

func TestAutoStopsAtLimit(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{notAssigned}, reviews: pendingReview, existing: atLimit()}
	a := &fakeAgent{change: goodChange}
	runEvent(t, f, a, &fakePusher{}, context.Background(), "Reviewer")
	if a.calls != 0 || len(f.reviewReq) != 0 {
		t.Errorf("agent=%d reviewReq=%v", a.calls, f.reviewReq)
	}
	if len(f.comments) != 1 || !strings.Contains(f.comments[0], "人に任せます") || strings.Contains(f.comments[0], autoMark) {
		t.Errorf("comments=%q", f.comments)
	}
}

func TestAutoCountErrorStops(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{notAssigned}, reviews: pendingReview, commentsErr: errors.New("comments down")}
	a := &fakeAgent{change: goodChange}
	runEvent(t, f, a, &fakePusher{}, context.Background(), "Reviewer")
	if a.calls != 0 || len(f.reviewReq) != 0 {
		t.Errorf("agent=%d reviewReq=%v", a.calls, f.reviewReq)
	}
	if len(f.comments) != 1 || !strings.Contains(f.comments[0], "comments down") {
		t.Errorf("comments=%q", f.comments)
	}
}

func atLimit() []forge.Comment {
	var existing []forge.Comment
	for range maxAutoRounds {
		existing = append(existing, forge.Comment{Author: "Fixer", Body: "直しました\n" + autoMark})
	}
	return existing
}

// 人の変更要求は上限を数えず、その人に再レビューを依頼し、目印は付けない。
func TestHumanRequestPushesAndRequestsReviewFromHuman(t *testing.T) {
	f := &fakeForge{prs: []forge.PullRequest{notAssigned}, reviews: pendingReview, existing: atLimit()}
	a := &fakeAgent{change: goodChange}
	p := runEvent(t, f, a, &fakePusher{}, context.Background(), "kaji")
	if a.calls != 1 || len(p.pushed) != 1 || len(f.reviewReq) != 1 || f.reviewReq[0] != "kaji" {
		t.Errorf("agent=%d pushed=%v reviewReq=%v", a.calls, p.pushed, f.reviewReq)
	}
	if len(f.comments) != 1 || !strings.Contains(f.comments[0], "kaji に再レビュー") || strings.Contains(f.comments[0], autoMark) {
		t.Errorf("comments=%q", f.comments)
	}
	if len(f.unassign) != 0 {
		t.Errorf("unassigned although not assigned: %v", f.unassign)
	}
}

// 人の変更要求は、push しなくても結果を見てもらうためにその人に再レビューを依頼する（bot と違い往復は続かない）。
func TestHumanRequestWithoutPushStillRequestsReview(t *testing.T) {
	c := goodChange
	c.Commit, c.Files = "", nil
	for name, a := range map[string]*fakeAgent{
		"no changes":  {change: c},
		"agent error": {err: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeForge{prs: []forge.PullRequest{notAssigned}, reviews: pendingReview}
			runEvent(t, f, a, &fakePusher{}, context.Background(), "kaji")
			if len(f.reviewReq) != 1 || f.reviewReq[0] != "kaji" {
				t.Errorf("reviewReq=%v", f.reviewReq)
			}
			if len(f.comments) != 1 || !strings.Contains(f.comments[0], "kaji に再レビュー") || strings.Contains(f.comments[0], autoMark) {
				t.Errorf("comments=%q", f.comments)
			}
		})
	}
}

// 返信は同じ path:line の一番新しい未解消のスレッドに付け、付けられなかった分（未知の path:line や API エラー）は PR のコメントに書く。push しなかったときは付けない。
func TestRepliesGoToLatestThread(t *testing.T) {
	reviews := []forge.PastReview{
		{ID: 1, Author: "reviewer", State: "REQUEST_CHANGES", Comments: []forge.PastComment{{Path: "a.go", Line: 3, Body: "古い"}}},
		{ID: 2, Author: "reviewer", State: "REQUEST_CHANGES", Comments: []forge.PastComment{{Path: "a.go", Line: 3, Body: "新しい"}}},
	}
	change := goodChange
	change.Result.Replies = []Reply{{Path: "a.go", Line: 3, Body: "直した"}, {Path: "x.go", Line: 1, Body: "?"}}

	f := &fakeForge{prs: []forge.PullRequest{openPR}, reviews: reviews}
	run(t, f, &fakeAgent{change: change}, context.Background())
	if want := []string{"2 a.go:3 直した"}; strings.Join(f.replies, "|") != strings.Join(want, "|") {
		t.Errorf("replies = %q", f.replies)
	}
	// 返信したものはコメントに書かず、付けられなかったものだけ書く
	if c := f.comments[0]; strings.Contains(c, "a.go:3: 直した") || !strings.Contains(c, "x.go:1: ?") {
		t.Errorf("comment = %q", c)
	}

	noCommit := change
	noCommit.Commit = ""
	f = &fakeForge{prs: []forge.PullRequest{openPR}, reviews: reviews}
	run(t, f, &fakeAgent{change: noCommit}, context.Background())
	if len(f.replies) != 1 {
		t.Errorf("no commit: replies = %q", f.replies)
	}

	f = &fakeForge{prs: []forge.PullRequest{openPR}, reviews: reviews}
	runWith(t, f, &fakeAgent{change: change}, &fakePusher{err: errors.New("rejected")}, context.Background())
	if len(f.replies) != 0 {
		t.Errorf("push failed: replies = %q", f.replies)
	}

	// ReplyComment が失敗したら PR のコメントに残す
	f = &fakeForge{prs: []forge.PullRequest{openPR}, reviews: reviews, replyErr: errors.New("api down")}
	run(t, f, &fakeAgent{change: change}, context.Background())
	if len(f.replies) != 0 {
		t.Errorf("reply error: replies = %q", f.replies)
	}
	if len(f.comments) == 0 || !strings.Contains(f.comments[0], "a.go:3: 直した") {
		t.Errorf("reply error: comments = %q", f.comments)
	}
}

func TestCheckFromBase(t *testing.T) {
	pr := openPR
	pr.BaseSHA = "b1"
	t.Run("read from base", func(t *testing.T) {
		f := &fakeForge{prs: []forge.PullRequest{pr}, reviews: pendingReview,
			files: map[string]string{"b1:" + CheckFile: "# 型\npnpm astro check\n", "h1:" + CheckFile: "rm -rf /"}}
		a := &fakeAgent{change: goodChange}
		run(t, f, a, context.Background())
		if !reflect.DeepEqual(a.check, []string{"pnpm astro check"}) {
			t.Errorf("check = %q", a.check)
		}
	})
	t.Run("missing", func(t *testing.T) {
		f := &fakeForge{prs: []forge.PullRequest{pr}, reviews: pendingReview}
		a := &fakeAgent{change: goodChange}
		run(t, f, a, context.Background())
		if a.calls != 1 || a.check != nil {
			t.Errorf("calls=%d check=%q", a.calls, a.check)
		}
	})
	t.Run("error", func(t *testing.T) {
		f := &fakeForge{prs: []forge.PullRequest{pr}, reviews: pendingReview, fileErr: errors.New("api down")}
		a := &fakeAgent{change: goodChange}
		p := run(t, f, a, context.Background())
		if a.calls != 0 || len(p.pushed) != 0 || len(f.comments) != 1 || !strings.Contains(f.comments[0], CheckFile) {
			t.Errorf("agent=%d push=%v comments=%q", a.calls, p.pushed, f.comments)
		}
	})
}
