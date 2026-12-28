package fix

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/runner"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
)

// Change はエージェントの修正を commit した結果。ワークスペースはもう消えている。
type Change struct {
	Result Result
	Commit string   // 作った commit。変更がなければ ""
	Files  []string // 変更したパス
	GitDir string   // push に使う git ディレクトリ（リポジトリ本体。worktree を消しても残る）
}

// OrcaAgent は Orca のワークスペースでエージェントに修正させ、commit まで行う。
// Claude が空でなければ Claude Code を、空なら権限を絞った agy（Orca.Model）を使う。
type OrcaAgent struct {
	Orca          *runner.Orca // Timeout は 1 件の修正にかけてよい時間
	Claude        string       // claude コマンド。空なら agy を使う
	Model         string       // claude の --model（例: claude-sonnet-5-6）。agy のときは Orca.Model を使う
	Effort        string       // claude の --effort（例: high）
	Author, Email string       // commit の author
}

// FallbackAgent は Primary が結果を書かずに終了したとき（利用制限・認証切れ・起動失敗など）だけ
// Fallback に切り替えてやり直す。Refusal・キャンセル・タイムアウト・壊れた JSON では切り替えない。
type FallbackAgent struct {
	Primary  Agent
	Fallback Agent
	Log      *slog.Logger
}

func (f *FallbackAgent) Fix(ctx context.Context, pr forge.PullRequest, input string, check []string) (Change, error) {
	ch, err := f.Primary.Fix(ctx, pr, input, check)
	if err == nil || f.Fallback == nil || ctx.Err() != nil || !errors.Is(err, runner.ErrNoResult) {
		return ch, err
	}
	if f.Log != nil {
		f.Log.Warn("primary agent stopped without result, falling back", "pr", pr.Ref, "err", err)
	}
	ch, err2 := f.Fallback.Fix(ctx, pr, input, check)
	if err2 != nil {
		var refusal Refusal
		if errors.As(err2, &refusal) || ctx.Err() != nil {
			return Change{}, err2
		}
		return Change{}, fmt.Errorf("primary (%v) 失敗後のフォールバックも失敗: %w", err, err2)
	}
	return ch, nil
}

// claudeCommand は修正役の claude を起動する行を作る。シェルは渡さない（制限の中身は runner.ClaudeCommand）。
func claudeCommand(bin, model, effort, prompt string) string {
	return runner.ClaudeCommand(bin, model, effort, "Read,Grep,Glob,Edit,Write", prompt)
}

// Fix は PR の head でワークスペースを作り、エージェントに直させて commit する。push はしない。
// check があれば commit の前に走らせ、落ちたら出力を渡して maxCheckRetries 回まで直させる。通らなければ Refusal を返す。
// 確認コマンドが protectedDirs の下を書き換えて落ちたときは、直させずに Refusal を返す。
func (a *OrcaAgent) Fix(ctx context.Context, pr forge.PullRequest, input string, check []string) (Change, error) {
	ctx, cancel := context.WithTimeout(ctx, a.Orca.Timeout)
	defer cancel()
	prefix, name := "fix", "claude"
	if a.Claude == "" {
		prefix, name = "fix-agy", "agy"
	}
	// フォールバックで 2 人目が始まるときもここを通るので、前の記録を消す
	status.Update(ctx, func(j *status.Job) { j.Stage, j.Agent, j.Retry, j.MaxRetries = status.StagePrepare, name, 0, 0 })
	ws, err := a.Orca.CreateWorkspace(ctx, pr, prefix)
	if err != nil {
		return Change{}, err
	}
	defer a.Orca.RemoveWorkspace(ws)

	// エージェントが .git を書き換える前に控える
	gitDir, err := revParse(ctx, ws.Path, "--absolute-git-dir")
	if err != nil {
		return Change{}, err
	}
	commonDir, err := revParse(ctx, ws.Path, "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return Change{}, err
	}
	// .fix は結果の置き場所。消すと削除が差分に出るので断る。
	if _, err := os.Lstat(filepath.Join(ws.Path, Dir)); err == nil {
		return Change{}, Refusal{Reason: fmt.Sprintf("PR に `%s` があるので、直せません（結果の置き場所に使うため）。", Dir)}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Change{}, err
	}
	if a.Claude == "" {
		if err := checkAgySafe(ws.Path); err != nil {
			return Change{}, err
		}
	}
	if err := os.Mkdir(filepath.Join(ws.Path, Dir), 0o755); err != nil {
		return Change{}, err
	}
	if err := os.WriteFile(filepath.Join(ws.Path, InputFile), []byte(input), 0o644); err != nil {
		return Change{}, err
	}
	exit := filepath.Join(ws.Path, ExitFile)
	var dones []func() // agy の設定の一時ファイルを、エージェントが終わる Fix の最後に消す
	defer func() {
		for _, d := range dones {
			d()
		}
	}()
	launch := func(prompt string) error {
		if a.Claude != "" {
			return a.Orca.LaunchCommand(ctx, ws.Path, "fix", runner.WithExitFile(claudeCommand(a.Claude, a.Model, a.Effort, prompt), exit))
		}
		done, err := a.Orca.Launch(ctx, ws.Path, "fix", prompt, exit)
		if err == nil {
			dones = append(dones, done)
		}
		return err
	}
	var res Result
	wait := func() error {
		return a.Orca.Wait(ctx, filepath.Join(ws.Path, ResultFile), exit, func(data []byte) (err error) {
			res, err = ParseResult(data)
			return err
		})
	}
	if err := launch(Prompt); err != nil {
		return Change{}, err
	}
	status.Update(ctx, func(j *status.Job) { j.Stage = status.StageAI })
	if err := wait(); err != nil {
		return Change{}, err
	}
	g := Git{GitDir: gitDir, WorkTree: ws.Path}
	for retry := 0; ; retry++ {
		if err := removeFiles(ws.Path, res.Delete); err != nil {
			return Change{}, err
		}
		if len(check) == 0 {
			break
		}
		changed, err := g.Stage(ctx)
		if err != nil {
			return Change{}, err
		}
		if !changed {
			break
		}
		status.Update(ctx, func(j *status.Job) { j.Stage = status.StageCheck })
		out, ok, err := runCheck(ctx, ws.Path, check)
		if err != nil {
			return Change{}, err
		}
		var rewritten []string
		if !ok {
			rewritten, err = g.Rewritten(ctx) // Restore で戻す前に見る
			if err != nil {
				return Change{}, err
			}
		}
		if err := g.Restore(ctx); err != nil {
			return Change{}, err
		}
		if ok {
			break
		}
		body := strings.TrimSpace(out)
		fence := runner.FenceFor(body)
		if bad := Forbidden(rewritten); len(bad) > 0 {
			// エージェントは触れないので、やり直させても通らない
			return Change{}, Refusal{Reason: fmt.Sprintf("直したあとの確認（`%s`）が落ち、確認コマンドが次のファイルを書き換えていました。fixbot はこのファイルに触れないので、push しませんでした。人が直してください。\n\n- `%s`\n\n%s\n%s\n%s", CheckFile, strings.Join(bad, "`\n- `"), fence, body, fence)}
		}
		if retry == maxCheckRetries {
			return Change{}, Refusal{Reason: fmt.Sprintf("直したあとの確認（`%s`）が %d 回直させても通らないので、push しませんでした。\n\n%s\n%s\n%s", CheckFile, maxCheckRetries, fence, body, fence)}
		}
		if err := os.WriteFile(filepath.Join(ws.Path, CheckLog), []byte(out), 0o644); err != nil {
			return Change{}, err
		}
		if err := os.Rename(filepath.Join(ws.Path, ResultFile), filepath.Join(ws.Path, PrevResultFile)); err != nil {
			return Change{}, err
		}
		a.Orca.Log.Info("check failed, asking agent to fix", "pr", pr.Ref, "retry", retry+1)
		status.Update(ctx, func(j *status.Job) { j.Stage, j.Retry, j.MaxRetries = status.StageAI, retry+1, maxCheckRetries })
		// エージェントは結果を書いたあともしばらく動いている。終わる（終了コードが書かれる）のを待ってから消す。
		// 先に消すと、前の終了コードが後から書かれ、やり直しの Wait が結果を待たずに諦める
		if err := waitFile(ctx, exit, a.Orca.Poll); err != nil {
			return Change{}, err
		}
		if err := os.Remove(exit); err != nil {
			return Change{}, err
		}
		// 残っていると、次の起動が出力を作り直すまでの間、前の使用トークンを数え直してしまう
		_ = os.Remove(filepath.Join(ws.Path, Dir, runner.UsageFile))
		if err := launch(RetryPrompt); err != nil {
			return Change{}, err
		}
		if err := wait(); err != nil {
			return Change{}, err
		}
	}
	sha, files, err := g.Commit(ctx, a.Author, a.Email, commitMessage(res))
	if err != nil {
		return Change{}, err
	}
	return Change{Result: res, Commit: sha, Files: files, GitDir: commonDir}, nil
}

// checkAgySafe は PR に agy の設定フォルダが入っていないか確かめる。
// 消すと削除が commit に入るので、あれば起動せずに断る。
func checkAgySafe(wt string) error {
	for _, d := range runner.AgentConfigDirs {
		if _, err := os.Lstat(filepath.Join(wt, d)); err == nil {
			return Refusal{Reason: fmt.Sprintf("PR に `%s` があるので、agy では直せません。", d)}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// removeFiles は dir の中の paths を消す。os.Root なので、symlink をたどって dir の外へ出ることはない。
func removeFiles(dir string, paths []string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range paths {
		if err := root.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete %s: %w", p, err)
		}
	}
	return nil
}

func revParse(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"rev-parse"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse %v: %w", args, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func commitMessage(r Result) string {
	var b strings.Builder
	b.WriteString("fix: レビューの指摘を直す\n")
	if len(r.Fixed) > 0 {
		b.WriteString("\n")
		for _, f := range r.Fixed {
			b.WriteString("- " + strings.ReplaceAll(f, "\n", " ") + "\n")
		}
	}
	return b.String()
}
