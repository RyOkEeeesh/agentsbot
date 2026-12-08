//go:build unix

package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOrcaWaitRetriesBrokenResult(t *testing.T) {
	good := filepath.Join(t.TempDir(), "good.json")
	if err := os.WriteFile(good, []byte(`{"verdict":"approve","summary":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	f := &fakeOrca{wt: t.TempDir()}
	f.onLaunch = func(wt string) {
		// 時間に頼らず「1 回目は壊れた JSON」にするため、最初は FIFO を置く。
		path := filepath.Join(wt, ResultFile)
		if err := syscall.Mkfifo(path, 0o644); err != nil {
			written <- err
			return
		}
		go func() {
			// 書き込み側の open は、wait が読みに来るまで返らない。
			w, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				written <- err
				return
			}
			// 閉じる前に差し替えるので、次の読み取りは必ず正しいファイルになる。
			_, werr := w.WriteString(`{"verdict":"approve",`)
			written <- errors.Join(werr, os.Rename(good, path), w.Close())
		}()
	}

	r, err := newTestOrca(f, time.Second).Review(context.Background(), req)
	if err != nil || r.Summary != "ok" {
		t.Fatalf("Review = %+v, %v", r, err)
	}
	// FIFO が読まれていなければ、書き込み側はまだ open で止まっている。
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("broken JSON was not read")
	}
}
