package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status/statustest"
)

// agy が結果を書かずに終わったら、制限した claude でやり直す。画面の表示も claude に切り替え、agy の観点は消す。
func TestFallbackToClaude(t *testing.T) {
	primary := &fakeOrca{wt: t.TempDir()}
	secondary := &fakeOrca{wt: t.TempDir()}
	statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
		primary.onLaunch = func(wt string) {
			if err := os.WriteFile(filepath.Join(wt, ProgressFile), []byte("3\n"), 0o644); err != nil {
				t.Error(err)
			}
			// 観点が読まれてから終了させる
			statustest.WaitUntil(t, b, func(s status.Snapshot) bool { return s.Running[0].Viewpoint == 3 })
			if err := os.WriteFile(filepath.Join(wt, ExitFile), []byte("3\n"), 0o644); err != nil {
				t.Error(err)
			}
		}
		secondary.onLaunch = func(wt string) {
			statustest.WaitUntil(t, b, func(s status.Snapshot) bool {
				return s.Running[0].Agent == "claude" && s.Running[0].Viewpoint == 0
			})
			writeResult(t, wt, `{"verdict":"approve","summary":"LGTM","comments":[]}`)
		}
		claude := newTestOrca(secondary, 20*time.Second)
		claude.Claude, claude.Model, claude.Effort = "/bin/claude", "claude-sonnet-5-6", "medium"
		f := &Fallback{Primary: newTestOrca(primary, 20*time.Second), Secondary: claude, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

		r, err := f.Review(ctx, req)
		if err != nil || r.Verdict != "approve" {
			t.Errorf("r = %+v, err = %v", r, err)
		}
	})
	if create := strings.Join(secondary.create, " "); !strings.Contains(create, "--name review-claude-") {
		t.Errorf("create = %s", create)
	}
	launch := strings.Join(secondary.launch, " ")
	for _, want := range []string{"'/bin/claude' -p --model 'claude-sonnet-5-6' --effort 'medium'", "--restricted --safe-mode --strict-mcp-config --tools Read,Grep,Glob,Write --"} {
		if !strings.Contains(launch, want) {
			t.Errorf("launch lacks %q: %s", want, launch)
		}
	}
}

// countRunner は呼ばれた回数を数え、決めたエラーを返す。
type countRunner struct {
	err   error
	calls int
}

func (c *countRunner) Review(context.Context, Request) (Result, error) {
	c.calls++
	return Result{}, c.err
}

// 主が成功したとき、呼び出し元がキャンセルしたとき、タイムアウトしたときは、副を呼ばない。
func TestFallbackDoesNotSwitch(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error // 主が返すエラー
	}{
		{"主が成功", context.Background(), nil},
		{"キャンセル済み", canceled, fmt.Errorf("%w (exit 1)", ErrNoResult)},
		{"タイムアウト", context.Background(), errors.New("agent did not finish within 20m0s")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, secondary := &countRunner{err: tc.err}, &countRunner{}
			f := &Fallback{Primary: primary, Secondary: secondary, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if _, err := f.Review(tc.ctx, req); !errors.Is(err, tc.err) || primary.calls != 1 || secondary.calls != 0 {
				t.Errorf("err = %v, primary = %d, secondary = %d", err, primary.calls, secondary.calls)
			}
		})
	}
}

// 副も失敗したら、主の失敗の理由も返す。pipeline が見分けられるように、副のエラーは包む。
func TestFallbackReportsBothErrors(t *testing.T) {
	primary := &countRunner{err: fmt.Errorf("%w (exit 3)", ErrNoResult)}
	secondary := &countRunner{err: fmt.Errorf("%w: broken", ErrBadResult)}
	f := &Fallback{Primary: primary, Secondary: secondary, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	_, err := f.Review(context.Background(), req)
	if !errors.Is(err, ErrBadResult) || !strings.Contains(err.Error(), "exit 3") {
		t.Errorf("err = %v", err)
	}
}

// 結果が壊れているだけなら切り替えない（pipeline が同じエージェントでやり直す）。
func TestFallbackKeepsPrimaryOnBadResult(t *testing.T) {
	primary := &fakeOrca{wt: t.TempDir()}
	primary.onLaunch = func(wt string) { writeResult(t, wt, `{`) }
	secondary := &fakeOrca{wt: t.TempDir(), onLaunch: func(string) {}}
	f := &Fallback{Primary: newTestOrca(primary, time.Second), Secondary: newTestOrca(secondary, time.Second), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if _, err := f.Review(context.Background(), req); err == nil || secondary.called() != "" {
		t.Errorf("err = %v, secondary calls = %s", err, secondary.called())
	}
}
