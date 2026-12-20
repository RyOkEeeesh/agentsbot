//go:build unix

package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status/statustest"
)

const approved = `{"verdict":"approve","summary":"ok"}`

func TestOrcaReviewReportsViewpoint(t *testing.T) {
	statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
		f := &fakeOrca{wt: t.TempDir()}
		f.onLaunch = func(wt string) {
			if err := os.WriteFile(filepath.Join(wt, ProgressFile), []byte("2\n"), 0o644); err != nil {
				t.Error(err)
			}
			statustest.WaitUntil(t, b, func(s status.Snapshot) bool {
				return s.Running[0].Viewpoint == 2 && s.Running[0].Stage == status.StageAI
			})
			writeResult(t, wt, approved)
		}
		if _, err := newTestOrca(f, 20*time.Second).Review(ctx, req); err != nil {
			t.Error(err)
		}
	})
}

// 進み具合は AI の自己申告なので、おかしな中身は無視してレビューを続ける。
func TestOrcaReviewIgnoresBadProgress(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("3"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(content string) func(string) error {
		return func(p string) error { return os.WriteFile(p, []byte(content), 0o644) }
	}
	for name, put := range map[string]func(path string) error{
		"empty":   write(""),
		"5":       write("5"),
		"long":    write(strings.Repeat("1", 1<<20)),
		"symlink": func(p string) error { return os.Symlink(outside, p) },
		"dir":     func(p string) error { return os.Mkdir(p, 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
				f := &fakeOrca{wt: t.TempDir()}
				f.onLaunch = func(wt string) {
					if err := put(filepath.Join(wt, ProgressFile)); err != nil {
						t.Error(err)
					}
					time.Sleep(50 * time.Millisecond) // 何度か読ませる
					writeResult(t, wt, approved)
				}
				if _, err := newTestOrca(f, 5*time.Second).Review(ctx, req); err != nil {
					t.Error(err)
				}
				if s, _ := b.Snapshot(); s.Running[0].Viewpoint != 0 {
					t.Errorf("viewpoint = %d", s.Running[0].Viewpoint)
				}
			})
		})
	}
}
