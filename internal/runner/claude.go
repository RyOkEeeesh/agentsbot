package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// claudePrompt はシェルのない Claude Code 向けの指示。InputFile の手順のうち、シェルが要るものを置き換える。
const claudePrompt = Prompt + "シェルは使えないので、" + ResultFile + " は .tmp を経由せず直接書き、" + ProgressFile + " は書かないでください。"

// ClaudeCommand は claude を起動する行を作る。渡す道具は tools だけで、ファイルの道具は作業ディレクトリ（ワークスペース）に
// 閉じ込め（--restricted）、PR に入った設定・hooks・MCP・CLAUDE.md を読まない（--restricted・--safe-mode・--strict-mcp-config）。
// 確認が要る操作は待たずに拒否する。2026-12-09 に実機で確かめた。claude を更新したら internal/fix の claude_live_test.go を流す。
func ClaudeCommand(bin, model, effort, tools, prompt string) string {
	c := ShellQuote(bin) + " -p --model " + ShellQuote(model)
	if effort != "" {
		c += " --effort " + ShellQuote(effort)
	}
	return c +
		" --restricted --safe-mode --strict-mcp-config --tools " + tools +
		" --permission-mode acceptEdits --permission-prompts none --no-session-persistence --output-format stream-json --verbose " +
		ShellQuote(prompt) + " < /dev/null"
}

// Fallback は Primary が結果を書かずに終了したとき（利用制限・認証切れ・起動失敗など）だけ Secondary でやり直す。
type Fallback struct {
	Primary, Secondary Runner
	Log                *slog.Logger
}

var _ Runner = (*Fallback)(nil)

func (f *Fallback) Review(ctx context.Context, req Request) (Result, error) {
	r, err := f.Primary.Review(ctx, req)
	if err == nil || ctx.Err() != nil || !errors.Is(err, ErrNoResult) {
		return r, err
	}
	f.Log.Warn("primary agent stopped without result, falling back", "pr", req.PR.Ref, "err", err)
	r, err2 := f.Secondary.Review(ctx, req)
	if err2 != nil && ctx.Err() == nil {
		return r, fmt.Errorf("primary (%v) 失敗後のフォールバックも失敗: %w", err, err2)
	}
	return r, err2
}
