//go:build unix

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status/statustest"
)

// 2026-12-20 に実物の agy 1.6.1 と claude 2.1.353 が出した行（関係のない項目は省いた）。
const (
	agySteps = `{"event":"init","conversation_id":"x","init":{"model":"gemini-helium-high"}}
{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":13066,"output_tokens":109,"thinking_tokens":75,"cache_read_tokens":0,"total_tokens":13175}}}
{"event":"step_update","step_update":{"step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"hello"}}
{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":2336,"output_tokens":35,"thinking_tokens":33,"cache_read_tokens":10870,"total_tokens":2371}}}
`
	agyResult = `{"event":"result","result":{"status":"SUCCESS","response":"hello\n","usage":{"input_tokens":15402,"output_tokens":144,"thinking_tokens":108,"cache_read_tokens":10870,"total_tokens":15546}}}
`
	claudeSteps = `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":2,"cache_creation_input_tokens":616,"cache_read_input_tokens":5640,"output_tokens":1}}}
{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":2,"cache_creation_input_tokens":616,"cache_read_input_tokens":5640,"output_tokens":17}}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"hello"}]}}
{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":2,"cache_creation_input_tokens":83,"cache_read_input_tokens":6256,"output_tokens":4}}}
`
	claudeResult = `{"type":"result","subtype":"success","result":"hello","usage":{"input_tokens":4},"modelUsage":{"claude-haiku-5-5":{"inputTokens":1218,"outputTokens":16,"cacheReadInputTokens":0,"cacheCreationInputTokens":0},"claude-sonnet-5-5":{"inputTokens":4,"outputTokens":75,"cacheReadInputTokens":11896,"cacheCreationInputTokens":699}}}
`
)

func TestParseUsage(t *testing.T) {
	agy := status.Usage{Input: 15402, CacheRead: 10870, Output: 144}
	for _, c := range []struct {
		name, in string
		want     status.Usage
		done     bool
	}{
		{"agy の途中", agySteps, agy, false},
		{"agy の合計", agySteps + agyResult, agy, true},
		{"claude の途中", claudeSteps, status.Usage{Input: 703, CacheRead: 11896, Output: 21}, false},
		{"claude の合計", claudeSteps + claudeResult, status.Usage{Input: 1921, CacheRead: 11896, Output: 91}, true},
		{"内訳のない合計", claudeSteps + `{"type":"result","subtype":"error","modelUsage":{}}`, status.Usage{Input: 703, CacheRead: 11896, Output: 21}, true},
		{"claude の合計のあとの行は数えない", claudeSteps + claudeResult + claudeSteps + claudeResult, status.Usage{Input: 1921, CacheRead: 11896, Output: 91}, true},
		{"空", "", status.Usage{}, false},
		{"読めない行", "こわれた\n" + `{"event":"step_update","step_update":"x"}` + "\n[1]\n" + `{"type":"user","x":"` + strings.Repeat("x", 2<<20) + `"}` + "\n" + agySteps + `{"event":"res`, agy, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, done := parseUsage([]byte(c.in)); got != c.want || done != c.done {
				t.Errorf("parseUsage = %+v, %v, want %+v, %v", got, done, c.want, c.done)
			}
		})
	}
}

func TestWithExitFileKeepsExitCodeAndOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".review")
	exit := filepath.Join(dir, "exit")
	for range 2 { // 2 回目の起動は前の出力に足さない
		out, err := exec.Command("sh", "-c", WithExitFile("echo out; (exit 3)", exit)).Output()
		if err != nil || string(out) != "out\n" {
			t.Fatalf("out = %q, err = %v", out, err)
		}
	}
	if got, _ := os.ReadFile(exit); string(got) != "3\n" {
		t.Errorf("exit = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, UsageFile)); string(got) != "out\n" {
		t.Errorf("usage = %q", got)
	}
}

func TestOrcaReviewReportsUsage(t *testing.T) {
	put := func(t *testing.T, wt, name, content string) {
		if err := os.WriteFile(filepath.Join(wt, ".review", name), []byte(content), 0o644); err != nil {
			t.Error(err)
		}
	}
	total := status.Usage{Input: 1921, CacheRead: 11896, Output: 91}
	partial := status.Usage{Input: 703, CacheRead: 11896, Output: 21}
	for _, c := range []struct {
		name     string
		grace    time.Duration
		onLaunch func(t *testing.T, wt string, b *status.Board)
		want     *status.Usage
	}{
		{"結果のあとに合計が届く", 10 * time.Second, func(t *testing.T, wt string, b *status.Board) {
			put(t, wt, UsageFile, claudeSteps)
			statustest.WaitUntil(t, b, func(s status.Snapshot) bool {
				u := s.Running[0].Usage
				return u != nil && *u == partial
			})
			writeResult(t, wt, approved)
			time.Sleep(50 * time.Millisecond)
			put(t, wt, "exit", "0\n")
			put(t, wt, UsageFile, claudeSteps+claudeResult)
		}, &total},
		{"AI が終わらない", 50 * time.Millisecond, func(t *testing.T, wt string, _ *status.Board) {
			put(t, wt, UsageFile, claudeSteps)
			writeResult(t, wt, approved)
		}, &partial},
		{"合計を出さずに終わる", 10 * time.Second, func(t *testing.T, wt string, _ *status.Board) {
			put(t, wt, UsageFile, claudeSteps)
			put(t, wt, "exit", "1\n")
			writeResult(t, wt, approved)
		}, &partial},
		{"出力がない", 50 * time.Millisecond, func(t *testing.T, wt string, _ *status.Board) {
			writeResult(t, wt, approved)
		}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
				f := &fakeOrca{wt: t.TempDir()}
				f.onLaunch = func(wt string) { c.onLaunch(t, wt, b) }
				o := newTestOrca(f, time.Minute)
				o.ExitGrace = c.grace
				start := time.Now()
				if r, err := o.Review(ctx, req); err != nil || r.Summary != "ok" {
					t.Errorf("Review = %+v, %v", r, err)
				}
				if d := time.Since(start); d > 5*time.Second {
					t.Errorf("took %s", d)
				}
				s, _ := b.Snapshot()
				if got := s.Running[0].Usage; (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
					t.Errorf("usage = %+v, want %+v", got, c.want)
				}
			})
		})
	}
}

// 制限時間が近いときは合計を待たない。待って時間を使い切ると、できあがった修正の commit が失敗する。
func TestWaitLeavesTimeNearDeadline(t *testing.T) {
	dir := t.TempDir()
	result := filepath.Join(dir, "result.json")
	if err := os.WriteFile(result, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, UsageFile), []byte(claudeSteps), 0o644); err != nil {
		t.Fatal(err)
	}
	statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
		// 残り時間は ExitGrace より長く、2 倍よりは短い
		ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		o := &Orca{Poll: 10 * time.Millisecond, ExitGrace: 200 * time.Millisecond}
		start := time.Now()
		if err := o.Wait(ctx, result, filepath.Join(dir, "exit"), func([]byte) error { return nil }); err != nil || ctx.Err() != nil {
			t.Errorf("err = %v, ctx = %v", err, ctx.Err())
		}
		if d := time.Since(start); d >= 100*time.Millisecond {
			t.Errorf("took %s", d)
		}
		s, _ := b.Snapshot()
		want := status.Usage{Input: 703, CacheRead: 11896, Output: 21}
		if got := s.Running[0].Usage; got == nil || *got != want {
			t.Errorf("usage = %+v, want %+v", got, want)
		}
	})
}
