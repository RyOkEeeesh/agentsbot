package fix

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/runner"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status/statustest"
)

// orcaScript は orca の代わり。ワークスペースは本当に作り、端末のコマンドは裏で走らせる。
const orcaScript = `case "$1 $2" in
"repo show") echo '{"result":{"repo":{"path":"@SRC@"}}}' ;;
"worktree create")
	wt=$(mktemp -d @DIR@/ws-XXXXXX)/wt
	git -C @SRC@ worktree add -q -b "$4" "$wt" "$8" >&2 || exit 1
	printf '{"result":{"worktree":{"path":"%s","branch":"refs/heads/%s"}}}' "$wt" "$4" ;;
"terminal create") (cd "${4#path:}" && sh -c "$8") >/dev/null 2>&1 & ;;
"worktree rm") git -C @SRC@ worktree remove --force "${4#path:}" ;;
esac`

// waitFor は dir に name ができるまで待つ sh の行。テストが段階を見てから先へ進めるために使う。
const waitFor = `until [ -e @DIR@/NAME ]; do sleep 0.01; done`

// usage は使用トークンの合計の行（入力 10、キャッシュ 20、出力 30）を出す sh の行。
const usage = `echo '{"type":"result","modelUsage":{"m":{"inputTokens":10,"cacheReadInputTokens":20,"outputTokens":30}}}'`

// result は修正して結果を書く sh の行。
const result = `echo "// fix" >> a.go
printf '{"fixed":["x"],"skipped":[]}' > .fix/result.json.tmp && mv .fix/result.json.tmp .fix/result.json`

type orcaEnv struct {
	dir string
	pr  forge.PullRequest
}

// newOrcaEnv は本物の git リポジトリと、orca・claude・agy の代わりのスクリプトを PATH に用意する。
func newOrcaEnv(t *testing.T, claude, agy string) orcaEnv {
	t.Helper()
	r := newRepo(t)
	git(t, r.src, "push", "-q", "origin", "HEAD:refs/pull/1/head")
	e := orcaEnv{dir: t.TempDir(), pr: forge.PullRequest{Ref: forge.PRRef{Owner: "o", Repo: "r", Number: 1}, HeadSHA: r.head}}
	for name, body := range map[string]string{"orca": orcaScript, "claude": claude, "agy": agy} {
		body = strings.NewReplacer("@SRC@", r.src, "@DIR@", e.dir).Replace(body)
		if err := os.WriteFile(filepath.Join(e.dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", e.dir+":"+os.Getenv("PATH"))
	t.Setenv("HOME", e.dir)
	return e
}

func (e orcaEnv) agent(claude string) *OrcaAgent {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	o := runner.NewOrca("orca", "", 30*time.Second, log)
	o.Poll = 10 * time.Millisecond
	return &OrcaAgent{Orca: o, Claude: claude, Model: "claude-sonnet-5-6", Effort: "high", Author: "fixer", Email: "fixer@x"}
}

func (e orcaEnv) sh(s, name string) string {
	return strings.NewReplacer("@DIR@", e.dir, "NAME", name).Replace(s)
}

// release は waitFor を先へ進める。
func (e orcaEnv) release(t *testing.T, name string) {
	if err := os.WriteFile(filepath.Join(e.dir, name), nil, 0o644); err != nil {
		t.Error(err)
	}
}

// step は記録が段階 stage・やり直し retry 回目になるのを待ち、その記録を返す。
func step(t *testing.T, b *status.Board, agent, stage string, retry int) status.Job {
	s := statustest.WaitUntil(t, b, func(s status.Snapshot) bool {
		return len(s.Running) == 1 && s.Running[0].Agent == agent && s.Running[0].Stage == stage && s.Running[0].Retry == retry
	})
	if len(s.Running) == 0 {
		return status.Job{}
	}
	return s.Running[0]
}

func TestOrcaAgentStages(t *testing.T) {
	e := newOrcaEnv(t, strings.ReplaceAll(waitFor, "NAME", `ai$(cat @DIR@/round 2>/dev/null)`)+"\n"+result+"\n"+usage, "exit 1")
	// 1 回目は落ちて round を進め、2 回目は通る
	check := e.sh(`if [ -e @DIR@/round ]; then exit 0; fi; `+waitFor+`; echo 2 > @DIR@/round; exit 1`, "check")
	statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			step(t, b, "claude", status.StageAI, 0)
			e.release(t, "ai")
			step(t, b, "claude", status.StageCheck, 0)
			e.release(t, "check")
			if j := step(t, b, "claude", status.StageAI, 1); j.MaxRetries != 2 {
				t.Errorf("MaxRetries = %d", j.MaxRetries)
			}
			e.release(t, "ai2")
		}()
		ch, err := e.agent("claude").Fix(ctx, e.pr, "input", []string{check})
		if err != nil || ch.Commit == "" {
			t.Errorf("Fix = %+v, %v", ch, err)
		}
		<-done
		if j := step(t, b, "claude", status.StageCheck, 1); j.MaxRetries != 2 {
			t.Errorf("job = %+v", j)
		} else if want := (status.Usage{Input: 20, CacheRead: 40, Output: 60}); j.Usage == nil || *j.Usage != want {
			t.Errorf("usage = %+v, want %+v", j.Usage, want)
		}
	})
}

// 直させ直しの途中で claude が落ちて agy に切り替わったら、やり直しの回数は最初に戻る。
func TestFallbackResetsStage(t *testing.T) {
	e := newOrcaEnv(t, "if [ -e @DIR@/round ]; then exit 1; fi\n"+result+"\n"+usage, strings.ReplaceAll(waitFor, "NAME", "agy-go")+"\n"+result+"\n"+usage)
	check := e.sh(`if [ -e @DIR@/NAME ]; then exit 0; fi; touch @DIR@/NAME; exit 1`, "round")
	fb := &FallbackAgent{Primary: e.agent("claude"), Fallback: e.agent("")}
	statustest.Run(t, status.Job{}, func(ctx context.Context, b *status.Board) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if j := step(t, b, "agy", status.StageAI, 0); j.MaxRetries != 0 {
				t.Errorf("job = %+v", j)
			}
			e.release(t, "agy-go")
		}()
		if ch, err := fb.Fix(ctx, e.pr, "input", []string{check}); err != nil || ch.Commit == "" {
			t.Errorf("Fix = %+v, %v", ch, err)
		}
		<-done
		// claude の 1 回目と agy の分。何も出さずに落ちた 2 回目に、1 回目の分を数え直さない
		if s, _ := b.Snapshot(); s.Running[0].Usage == nil || *s.Running[0].Usage != (status.Usage{Input: 20, CacheRead: 40, Output: 60}) {
			t.Errorf("usage = %+v", s.Running[0].Usage)
		}
	})
}

// 確認コマンドが .github などのファイルを書き換えて落ちたら、エージェントには直せないので、やり直させずに断る。
func TestCheckRewritesProtected(t *testing.T) {
	e := newOrcaEnv(t, "echo x >> @DIR@/runs\n"+result+"\n"+usage, "exit 1")
	_, err := e.agent("claude").Fix(context.Background(), e.pr, "input", []string{"echo new >> .github/workflows/x.yml", "git diff --exit-code"})
	var refusal Refusal
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Reason, "- `.github/workflows/x.yml`") || !strings.Contains(refusal.Reason, "+new") {
		t.Errorf("err = %v", err)
	}
	if runs, _ := os.ReadFile(filepath.Join(e.dir, "runs")); string(runs) != "x\n" {
		t.Errorf("agent runs = %q, want one", runs)
	}
}

// 確認コマンドが保護対象でないファイルを書き換えて落ちたら、断らずにエージェントにやり直させる。
func TestCheckRewritesUnprotected(t *testing.T) {
	e := newOrcaEnv(t, "echo x >> @DIR@/runs\n"+result+"\n"+usage, "exit 1")
	// 1 回目は a.go を書き換えて落ち、2 回目は通る
	check := e.sh(`if [ -e @DIR@/NAME ]; then exit 0; fi; touch @DIR@/NAME; echo "// check" >> a.go; exit 1`, "round")
	ch, err := e.agent("claude").Fix(context.Background(), e.pr, "input", []string{check})
	if err != nil || ch.Commit == "" {
		t.Errorf("Fix = %+v, %v", ch, err)
	}
	if runs, _ := os.ReadFile(filepath.Join(e.dir, "runs")); string(runs) != "x\nx\n" {
		t.Errorf("agent runs = %q, want two", runs)
	}
}

// 確認コマンドが保護対象を書き換えても、通れば断らず、書き換えは commit に入れない。
func TestCheckRewritesProtectedButPasses(t *testing.T) {
	e := newOrcaEnv(t, result+"\n"+usage, "exit 1")
	ch, err := e.agent("claude").Fix(context.Background(), e.pr, "input", []string{"echo new >> .github/workflows/x.yml"})
	if err != nil || ch.Commit == "" || !reflect.DeepEqual(ch.Files, []string{"a.go"}) {
		t.Errorf("Fix = %+v, %v", ch, err)
	}
}
