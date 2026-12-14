package queue

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestQueueRunsSeriallyAndReplacesPending(t *testing.T) {
	q := New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var ran []string
	done := make(chan struct{})
	record := func(name string) Job {
		return func(context.Context) {
			mu.Lock()
			ran = append(ran, name)
			n := len(ran)
			mu.Unlock()
			if n == 2 {
				close(done)
			}
		}
	}

	// Run 開始前に積むので、a1 は a2 に置き換えられる。
	q.Submit("a", record("a1"))
	q.Submit("b", record("b1"))
	q.Submit("a", record("a2"))
	go q.Run(ctx)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timeout")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 2 || ran[0] != "a2" || ran[1] != "b1" {
		t.Errorf("ran = %v", ran)
	}
}

func TestQueueCancelsRunningJobOfSameKey(t *testing.T) {
	q := New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Run(ctx)

	started := make(chan struct{})
	canceled := make(chan struct{})
	second := make(chan struct{})

	q.Submit("a", func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(canceled)
	})
	<-started
	q.Submit("a", func(context.Context) { close(second) })

	for _, ch := range []chan struct{}{canceled, second} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("timeout")
		}
	}
}

func TestQueueNoCancelKeepsRunningJob(t *testing.T) {
	q := New()
	q.NoCancel = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started, release := make(chan struct{}), make(chan struct{})
	firstErr := make(chan error, 1)
	secondRan := make(chan struct{})
	q.Submit("a", func(jc context.Context) {
		close(started)
		<-release
		firstErr <- jc.Err()
	})
	go q.Run(ctx)
	<-started
	q.Submit("a", func(context.Context) { close(secondRan) })

	select {
	case <-secondRan:
		t.Fatal("second job ran while the first was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-firstErr; err != nil {
		t.Errorf("running job was canceled: %v", err)
	}
	select {
	case <-secondRan:
	case <-time.After(time.Second):
		t.Fatal("second job did not run")
	}
}

// 停止したとき、待機中のジョブは止まった ctx で 1 度だけ呼ばれる（片付けのため）。
func TestQueueRunPendingOnStop(t *testing.T) {
	q := New()
	q.RunPendingOnStop = true
	ctx, cancel := context.WithCancel(context.Background())

	started := make(chan struct{})
	var gotErr error
	q.Submit("a", func(jc context.Context) {
		close(started)
		<-jc.Done()
	})
	q.Submit("b", func(jc context.Context) { gotErr = jc.Err() })
	done := make(chan struct{})
	go func() {
		q.Run(ctx)
		close(done)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return")
	}
	if gotErr == nil {
		t.Error("pending job b was not called with a stopped context")
	}
}

// 別のキーは Workers 本まで並列に走り、同じキーは同時に走らない。
func TestQueueRunsInParallelUpToWorkers(t *testing.T) {
	q := New()
	q.Workers = 2
	q.NoCancel = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	cur, peak := 0, 0
	byKey := map[string]int{}
	var wg sync.WaitGroup
	wg.Add(4)
	aStarted := make(chan struct{})
	var once sync.Once
	job := func(key string) Job {
		return func(context.Context) {
			defer wg.Done()
			if key == "a" {
				once.Do(func() { close(aStarted) })
			}
			mu.Lock()
			cur++
			byKey[key]++
			peak = max(peak, cur)
			if byKey[key] > 1 {
				t.Errorf("key %s ran concurrently", key)
			}
			mu.Unlock()
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			cur--
			byKey[key]--
			mu.Unlock()
		}
	}
	for _, k := range []string{"a", "b", "c"} {
		q.Submit(k, job(k))
	}
	go q.Run(ctx)
	<-aStarted
	q.Submit("a", job("a")) // a は実行中なので、終わるまで待つ
	wg.Wait()
	if peak != 2 {
		t.Errorf("peak concurrency = %d, want 2", peak)
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
	}
}

// Workers > 1 かつ NoCancel = false のとき、再投入したキーだけがキャンセルされ、別のキーは止まらない。
func TestQueueParallelCancelsOnlySameKey(t *testing.T) {
	q := New()
	q.Workers = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	aStarted, bStarted := make(chan struct{}), make(chan struct{})
	aCanceled, a2Ran := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	bErr := make(chan error, 1)

	q.Submit("a", func(jc context.Context) {
		close(aStarted)
		<-jc.Done()
		close(aCanceled)
	})
	q.Submit("b", func(jc context.Context) {
		close(bStarted)
		<-release
		bErr <- jc.Err()
	})
	go q.Run(ctx)
	waitFor(t, aStarted, "a start")
	waitFor(t, bStarted, "b start")

	q.Submit("a", func(context.Context) { close(a2Ran) })
	waitFor(t, aCanceled, "a cancel")
	waitFor(t, a2Ran, "second a")

	close(release)
	if err := <-bErr; err != nil {
		t.Errorf("b was canceled: %v", err)
	}
}

// 実行中のキーの待機分は、後から来た別のキーを追い越されても、空きワーカーで別のキーが先に走る。
func TestQueueSkipsRunningKeyAndRunsLaterKey(t *testing.T) {
	q := New()
	q.Workers = 2
	q.NoCancel = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	aStarted, cRan := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var order []string
	rec := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}

	q.Submit("a", func(context.Context) {
		close(aStarted)
		<-release
		rec("a1")
	})
	go q.Run(ctx)
	waitFor(t, aStarted, "a start")

	a2Ran := make(chan struct{})
	q.Submit("a", func(context.Context) { rec("a2"); close(a2Ran) }) // a 実行中なので待機
	q.Submit("c", func(context.Context) { rec("c"); close(cRan) })

	waitFor(t, cRan, "c run while a is running")
	close(release)
	waitFor(t, a2Ran, "second a")

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 3 || order[0] != "c" || order[1] != "a1" || order[2] != "a2" {
		t.Errorf("order = %v, want [c a1 a2]", order)
	}
}
