// Package queue はレビューのジョブを Workers 本まで並列に実行する（既定は 1 本）。
//
// 同じキー（PR）のジョブが来たら、待機中のものは置き換え、実行中のものはキャンセルする。
// つまり同じ PR については常に最新の依頼だけが最後まで走り、同じキーが同時に走ることはない。
package queue

import (
	"context"
	"sync"
)

type Job func(ctx context.Context)

type Queue struct {
	// Workers は同時に走らせるジョブの数。0 以下なら 1。
	Workers int
	// NoCancel が true なら、同じキーの依頼が来ても実行中のジョブは止めず、終わってから次を走らせる。
	NoCancel bool
	// RunPendingOnStop が true なら、ctx が終わったとき待機中のジョブを終わった ctx で 1 度ずつ呼ぶ（片付けのため）。
	RunPendingOnStop bool

	mu      sync.Mutex
	pending map[string]Job
	order   []string
	running map[string]context.CancelFunc
	wake    chan struct{}
}

func New() *Queue {
	return &Queue{pending: map[string]Job{}, running: map[string]context.CancelFunc{}, wake: make(chan struct{}, 1)}
}

// Submit はジョブを追加する。同じキーのジョブが実行中ならキャンセルする。
func (q *Queue) Submit(key string, job Job) {
	q.mu.Lock()
	if _, ok := q.pending[key]; !ok {
		q.order = append(q.order, key)
	}
	q.pending[key] = job
	if cancel := q.running[key]; !q.NoCancel && cancel != nil {
		cancel()
	}
	q.mu.Unlock()

	q.signal()
}

// Run は ctx が終わるまでジョブを実行する。実行中のジョブには ctx から派生した context を渡す。
func (q *Queue) Run(ctx context.Context) {
	sem := make(chan struct{}, max(q.Workers, 1))
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		q.stop(ctx)
	}()
	for ctx.Err() == nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		key, job, jobCtx, cancel, ok := q.startNext(ctx)
		if !ok {
			<-sem
			select {
			case <-ctx.Done():
				return
			case <-q.wake:
			}
			continue
		}

		wg.Add(1)
		go func() {
			defer func() {
				q.mu.Lock()
				delete(q.running, key)
				q.mu.Unlock()
				cancel()
				<-sem
				q.signal() // 空いた枠と、実行中だったキーの待機分を拾わせる
				wg.Done()
			}()
			job(jobCtx)
		}()
	}
}

func (q *Queue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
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

// startNext は次のジョブを取り出し、同じロックの中で running に登録する。
// 取り出しと登録の間に隙間があると、その間の Submit が実行中のジョブをキャンセルできない。
func (q *Queue) startNext(ctx context.Context) (string, Job, context.Context, context.CancelFunc, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key, job, ok := q.nextLocked()
	if !ok {
		return "", nil, nil, nil, false
	}
	jobCtx, cancel := context.WithCancel(ctx)
	q.running[key] = cancel
	return key, job, jobCtx, cancel, true
}

func (q *Queue) next() (string, Job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.nextLocked()
}

func (q *Queue) nextLocked() (string, Job, bool) {
	for i, key := range q.order {
		if _, busy := q.running[key]; busy {
			continue
		}
		q.order = append(q.order[:i], q.order[i+1:]...)
		job := q.pending[key]
		delete(q.pending, key)
		return key, job, true
	}
	return "", nil, false
}
