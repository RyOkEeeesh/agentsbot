package status

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/queue"
)

// waitUntil は Board が ok になるまで、変化の通知を待つ。
func waitUntil(t *testing.T, b *Board, ok func(Snapshot) bool) Snapshot {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		s, changed := b.Snapshot()
		if ok(s) {
			return s
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("timed out: %+v", s)
		}
	}
}

func start(t *testing.T, workers int) (*Board, *queue.Queue) {
	t.Helper()
	q := queue.New()
	q.Workers = workers
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		q.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return New("reviewbot", workers), q
}

func pr(n int64, title string) Job { return Job{Repo: "o/r", Number: n, Title: title} }

func submit(b *Board, q *queue.Queue, job Job, run func(context.Context)) {
	b.Submit(q, fmt.Sprintf("%s#%d", job.Repo, job.Number), job, run)
}

// hold は release が閉じるか、ctx が切れるまで走り続けるジョブ。
func hold(release <-chan struct{}) func(context.Context) {
	return func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
			Update(ctx, func(j *Job) { j.Result = &Result{Kind: ResultCanceled} })
		}
	}
}

func titles(jobs []Job) []string {
	out := []string{}
	for _, j := range jobs {
		out = append(out, j.Title)
	}
	return out
}

func TestBoardLifecycle(t *testing.T) {
	b, q := start(t, 1)
	proceed, releaseB := make(chan struct{}), make(chan struct{})
	defer close(releaseB)
	submit(b, q, pr(1, "A"), func(ctx context.Context) {
		<-proceed
		Update(ctx, func(j *Job) {
			j.Stage = StageAI
			j.Result = &Result{Kind: ResultApproved}
		})
	})
	waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 1 })
	submit(b, q, pr(2, "B"), hold(releaseB))

	s, _ := b.Snapshot()
	if s.Bot != "reviewbot" || s.Workers != 1 || s.Now.IsZero() {
		t.Errorf("snapshot = %+v", s)
	}
	if a := s.Running[0]; a.Title != "A" || a.Stage != StagePrepare || a.StartedAt.IsZero() || a.QueuedAt.IsZero() {
		t.Errorf("running = %+v", a)
	}
	if !reflect.DeepEqual(titles(s.Waiting), []string{"B"}) || !s.Waiting[0].StartedAt.IsZero() {
		t.Errorf("waiting = %+v", s.Waiting)
	}

	close(proceed)
	s = waitUntil(t, b, func(s Snapshot) bool { return len(s.Recent) == 1 && len(s.Running) == 1 })
	if a := s.Recent[0]; a.Title != "A" || a.Stage != StageAI || a.Result.Kind != ResultApproved || a.FinishedAt.IsZero() {
		t.Errorf("recent = %+v", a)
	}
	if s.Running[0].Title != "B" || len(s.Waiting) != 0 {
		t.Errorf("running = %+v, waiting = %+v", s.Running, s.Waiting)
	}
}

func TestBoardReplacesWaiting(t *testing.T) {
	b, q := start(t, 1)
	release := make(chan struct{})
	defer close(release)
	submit(b, q, pr(9, "X"), hold(release))
	waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 1 })
	submit(b, q, pr(1, "A"), hold(release))
	submit(b, q, pr(2, "B"), hold(release))
	submit(b, q, pr(1, "A2"), hold(release))
	if s, _ := b.Snapshot(); !reflect.DeepEqual(titles(s.Waiting), []string{"A2", "B"}) {
		t.Errorf("waiting = %v", titles(s.Waiting))
	}
}

func TestBoardSupersedesRunning(t *testing.T) {
	b, q := start(t, 1)
	release := make(chan struct{})
	defer close(release)
	submit(b, q, pr(1, "old"), hold(release))
	waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 1 })
	submit(b, q, pr(1, "new"), hold(release))
	s := waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 1 && s.Running[0].Title == "new" })
	if len(s.Waiting) != 0 || !reflect.DeepEqual(titles(s.Recent), []string{"old"}) || s.Recent[0].Result.Kind != ResultCanceled {
		t.Errorf("snapshot = %+v", s)
	}
}

// 同じ PR の依頼が同時に届いても、queue が捨てた方が待ちに残り続けない。
func TestBoardConcurrentSubmit(t *testing.T) {
	b, q := start(t, 2)
	for range 2000 { // すれ違うのはまれなので、何度も試す
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { submit(b, q, pr(1, "A"), func(context.Context) {}) })
		}
		wg.Wait()
		waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 0 && len(s.Waiting) == 0 })
	}
}

func TestBoardIgnoresJobWithoutResult(t *testing.T) {
	b, q := start(t, 1)
	ran := make(chan struct{})
	submit(b, q, pr(1, "A"), func(context.Context) { close(ran) })
	<-ran
	if s := waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 0 }); len(s.Recent) != 0 {
		t.Errorf("recent = %+v", s.Recent)
	}
}

func TestBoardKeepsLatest50(t *testing.T) {
	b, q := start(t, 1)
	for i := range int64(60) {
		submit(b, q, pr(i, fmt.Sprint(i)), func(ctx context.Context) {
			Update(ctx, func(j *Job) { j.Result = &Result{Kind: ResultApproved} })
		})
	}
	s := waitUntil(t, b, func(s Snapshot) bool { return len(s.Recent) > 0 && s.Recent[0].Title == "59" })
	if len(s.Recent) != 50 || s.Recent[49].Title != "10" {
		t.Errorf("recent = %v", titles(s.Recent))
	}
}

func TestUpdateWithoutBoard(t *testing.T) {
	Update(context.Background(), func(*Job) { t.Error("called") })
}

func TestUpdateSkipsNoChange(t *testing.T) {
	b, q := start(t, 1)
	again, updated, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	set := func(j *Job) { j.Viewpoint = 2 }
	submit(b, q, pr(1, "A"), func(ctx context.Context) {
		Update(ctx, set)
		<-again
		Update(ctx, set)
		close(updated)
		<-release
	})
	waitUntil(t, b, func(s Snapshot) bool { return len(s.Running) == 1 && s.Running[0].Viewpoint == 2 })
	_, changed := b.Snapshot()
	close(again)
	<-updated
	select {
	case <-changed:
		t.Error("notified without a change")
	default:
	}
}

func TestClip(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{" あいう\nえ", 2, "あい…"},
		{"あい\nえ", 2, "あい"},
		{"\n\n あ \n", 5, "あ"},
		{"", 5, ""},
	} {
		if got := Clip(c.in, c.n); got != c.want {
			t.Errorf("Clip(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

// 起動のたびに別の setter を使い、前の起動までの分に足す。同じ setter の値は置き換わる。
func TestUsageSetter(t *testing.T) {
	b, q := start(t, 1)
	submit(b, q, pr(1, "A"), func(ctx context.Context) {
		if a := UsageAttr(ctx); !a.Equal(slog.Attr{}) {
			t.Errorf("attr = %v", a)
		}
		first := UsageSetter(ctx)
		first(Usage{Input: 1, CacheRead: 2, Output: 3})
		first(Usage{Input: 10, CacheRead: 20, Output: 30})
		UsageSetter(ctx)(Usage{Input: 1, CacheRead: 1, Output: 1})
		if got := UsageAttr(ctx).String(); got != "tokens=[in=11 cached=21 out=31]" {
			t.Errorf("attr = %s", got)
		}
		Update(ctx, func(j *Job) { j.Result = &Result{Kind: ResultApproved} })
	})
	s := waitUntil(t, b, func(s Snapshot) bool { return len(s.Recent) == 1 })
	if want := (Usage{Input: 11, CacheRead: 21, Output: 31}); s.Recent[0].Usage == nil || *s.Recent[0].Usage != want {
		t.Errorf("usage = %+v, want %+v", s.Recent[0].Usage, want)
	}
	UsageSetter(context.Background())(Usage{Input: 1}) // Board がなくても落ちない
}
