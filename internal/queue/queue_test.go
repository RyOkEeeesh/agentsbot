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
