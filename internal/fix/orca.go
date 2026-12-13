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
	Model         string       // claude の --model（例: sonnet）。agy のときは Orca.Model を使う
	Author, Email string       // commit の author
}

// FallbackAgent は Primary が結果を書かずに終了したとき（利用制限・認証切れ・起動失敗など）だけ
// Fallback に切り替えてやり直す。Refusal・キャンセル・タイムアウト・壊れた JSON では切り替えない。
type FallbackAgent struct {
	Primary  Agent
	Fallback Agent
	Log      *slog.Logger
}

func (f *FallbackAgent) Fix(ctx context.Context, pr forge.PullRequest, input string) (Change, error) {
	ch, err := f.Primary.Fix(ctx, pr, input)
	if err == nil || f.Fallback == nil || ctx.Err() != nil || !errors.Is(err, runner.ErrNoResult) {
		return ch, err
	}
	if f.Log != nil {
		f.Log.Warn("primary agent stopped without result, falling back", "pr", pr.Ref, "err", err)
	}
	ch, err2 := f.Fallback.Fix(ctx, pr, input)
	if err2 != nil {
		var refusal Refusal
		if errors.As(err2, &refusal) || ctx.Err() != nil {
			return Change{}, err2
		}
		return Change{}, fmt.Errorf("primary (%v) 失敗後のフォールバックも失敗: %w", err, err2)
	}
	return ch, nil
}

// claudeCommand は修正役の claude を起動する行を作る。シェルを渡さず、ファイルの道具を作業ディレクトリ（ワークスペース）に
// 閉じ込め（--restricted）、PR に入った設定・hooks・MCP・CLAUDE.md を読まない（--restricted・--safe-mode・--strict-mcp-config）。
// 確認が要る操作は待たずに拒否する。2026-12-09 に実機で確かめた。claude を更新したら claude_live_test.go を流す。
func claudeCommand(bin, model, prompt string) string {
	return runner.ShellQuote(bin) + " -p --model " + runner.ShellQuote(model) +
		" --restricted --safe-mode --strict-mcp-config --tools Read,Grep,Glob,Edit,Write" +
		" --permission-mode acceptEdits --permission-prompts none --no-session-persistence " +
		runner.ShellQuote(prompt) + " < /dev/null"
}

// Fix は PR の head でワークスペースを作り、エージェントに直させて commit する。push はしない。
func (a *OrcaAgent) Fix(ctx context.Context, pr forge.PullRequest, input string) (Change, error) {
	ctx, cancel := context.WithTimeout(ctx, a.Orca.Timeout)
	defer cancel()
	prefix := "fix"
	if a.Claude == "" {
		prefix = "fix-agy"
	}
	ws, err := a.Orca.CreateWorkspace(ctx, pr, prefix)
	if err != nil {
		return Change{}, err
	}
	defer a.Orca.RemoveWorkspace(ws.Path)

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
	if a.Claude != "" {
		if err := a.Orca.LaunchCommand(ctx, ws.Path, "fix", runner.WithExitFile(claudeCommand(a.Claude, a.Model, Prompt), exit)); err != nil {
			return Change{}, err
		}
	} else {
		done, err := a.Orca.Launch(ctx, ws.Path, "fix", Prompt, exit)
		if err != nil {
			return Change{}, err
		}
		defer done()
	}
	var res Result
	if err := a.Orca.Wait(ctx, filepath.Join(ws.Path, ResultFile), exit, func(data []byte) (err error) {
		res, err = ParseResult(data)
		return err
	}); err != nil {
		return Change{}, err
	}
	if err := removeFiles(ws.Path, res.Delete); err != nil {
		return Change{}, err
	}
	sha, files, err := Git{GitDir: gitDir, WorkTree: ws.Path}.Commit(ctx, a.Author, a.Email, commitMessage(res))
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
