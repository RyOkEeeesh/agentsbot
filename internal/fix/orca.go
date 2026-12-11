package fix

import (
	"context"
	"errors"
	"fmt"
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

// OrcaAgent は Orca のワークスペースで Claude Code に修正させ、commit まで行う。
type OrcaAgent struct {
	Orca          *runner.Orca // Timeout は 1 件の修正にかけてよい時間
	Claude        string       // claude コマンド
	Model         string       // 例: sonnet
	Author, Email string       // commit の author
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
	ws, err := a.Orca.CreateWorkspace(ctx, pr, "fix")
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
	if err := os.Mkdir(filepath.Join(ws.Path, Dir), 0o755); err != nil {
		return Change{}, err
	}
	if err := os.WriteFile(filepath.Join(ws.Path, InputFile), []byte(input), 0o644); err != nil {
		return Change{}, err
	}
	exit := filepath.Join(ws.Path, ExitFile)
	if err := a.Orca.LaunchCommand(ctx, ws.Path, "fix", runner.WithExitFile(claudeCommand(a.Claude, a.Model, Prompt), exit)); err != nil {
		return Change{}, err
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
