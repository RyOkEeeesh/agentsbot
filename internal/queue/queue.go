// Package queue はレビューのジョブを 1 本ずつ順に実行する。
//
// 同じキー（PR）のジョブが来たら、待機中のものは置き換え、実行中のものはキャンセルする。
// つまり同じ PR については常に最新の依頼だけが最後まで走る。
package queue

import (
	"context"
	"sync"
)

type Job func(ctx context.Context)

type Queue struct {
	// NoCancel が true なら、同じキーの依頼が来ても実行中のジョブは止めず、終わってから次を走らせる。
	NoCancel bool
	// RunPendingOnStop が true なら、ctx が終わったとき待機中のジョブを終わった ctx で 1 度ずつ呼ぶ（片付けのため）。
	RunPendingOnStop bool

	mu      sync.Mutex
	pending map[string]Job
	order   []string
	running string
	cancel  context.CancelFunc
	wake    chan struct{}
}

func New() *Queue {
	return &Queue{pending: map[string]Job{}, wake: make(chan struct{}, 1)}
}

// Submit はジョブを追加する。同じキーのジョブが実行中ならキャンセルする。
func (q *Queue) Submit(key string, job Job) {
	q.mu.Lock()
	if _, ok := q.pending[key]; !ok {
		q.order = append(q.order, key)
	}
	q.pending[key] = job
	if !q.NoCancel && q.running == key && q.cancel != nil {
		q.cancel()
	}
	q.mu.Unlock()

	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Run は ctx が終わるまでジョブを順に実行する。実行中のジョブには ctx から派生した context を渡す。
func (q *Queue) Run(ctx context.Context) {
	for {
		key, job, ok := q.next()
		if !ok {
			select {
			case <-ctx.Done():
				q.stop(ctx)
				return
			case <-q.wake:
				continue
			}
		}

		jobCtx, cancel := context.WithCancel(ctx)
		q.mu.Lock()
		q.running, q.cancel = key, cancel
		q.mu.Unlock()

		job(jobCtx)

		q.mu.Lock()
		q.running, q.cancel = "", nil
		q.mu.Unlock()
		cancel()

		if ctx.Err() != nil {
			q.stop(ctx)
			return
		}
	}
}

func (q *Queue) stop(ctx context.Context) {
	if !q.RunPendingOnStop {
		return
	}
	for {
		_, job, ok := q.next()
		if !ok {
			return
		}
		job(ctx)
	}
}

func (q *Queue) next() (string, Job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return "", nil, false
	}
	key := q.order[0]
	q.order = q.order[1:]
	job := q.pending[key]
	delete(q.pending, key)
	return key, job, true
}
