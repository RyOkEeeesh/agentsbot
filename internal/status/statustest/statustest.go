// Package statustest は、status.Board を通して処理を走らせるテスト用の道具。
package statustest

import (
	"context"
	"testing"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/queue"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
)

// Run は run を Board のジョブとして 1 回走らせ、終わったあとの状態を返す。
// run の中では、b の Snapshot の Running[0] が自分の記録になる。
func Run(t testing.TB, job status.Job, run func(ctx context.Context, b *status.Board)) status.Snapshot {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	q := queue.New()
	stopped := make(chan struct{})
	go func() {
		q.Run(ctx)
		close(stopped)
	}()
	defer func() {
		stop()
		<-stopped
	}()
	b := status.New("test", 1)
	b.Submit(q, "k", job, func(ctx context.Context) { run(ctx, b) })
	return WaitUntil(t, b, func(s status.Snapshot) bool { return len(s.Running) == 0 && len(s.Waiting) == 0 })
}

// WaitUntil は b が ok になるまで待つ。
func WaitUntil(t testing.TB, b *status.Board, ok func(status.Snapshot) bool) status.Snapshot {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		s, changed := b.Snapshot()
		if ok(s) {
			return s
		}
		select {
		case <-changed:
		case <-timeout:
			t.Errorf("timed out: %+v", s)
			return s
		}
	}
}
