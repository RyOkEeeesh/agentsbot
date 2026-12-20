package runner

import (
	"bytes"
	"encoding/json"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
)

// UsageFile は AI の出力（stream-json）の写し。終了コードのファイルと同じディレクトリに、起動のたびに作り直す。
const UsageFile = "usage.jsonl"

// parseUsage は agy か Claude Code の stream-json からトークン数を数える。読めない行は飛ばす。
// done は最後の合計が出ていること。出るまでは手順ごとの数の合計を返す（Claude Code の途中の出力トークンは実際より少ない）。
func parseUsage(data []byte) (total status.Usage, done bool) {
	messages := map[string]status.Usage{} // Claude Code は同じ応答を何行かに分けて出すので、ID ごとに最後の 1 つだけ数える
	for line := range bytes.Lines(data) {
		var kind struct{ Event, Type string }
		if json.Unmarshal(line, &kind) != nil {
			continue
		}
		switch {
		case kind.Event == "step_update":
			var l struct {
				StepUpdate struct{ Usage agyUsage } `json:"step_update"`
			}
			if json.Unmarshal(line, &l) == nil {
				total = add(total, l.StepUpdate.Usage.usage())
			}
		case kind.Event == "result":
			var l struct{ Result struct{ Usage *agyUsage } }
			if json.Unmarshal(line, &l) == nil && l.Result.Usage != nil {
				total = l.Result.Usage.usage()
			}
			return total, true
		case kind.Type == "assistant":
			var l struct {
				Message struct {
					ID    string
					Usage struct {
						Input      int64 `json:"input_tokens"`
						CacheWrite int64 `json:"cache_creation_input_tokens"`
						CacheRead  int64 `json:"cache_read_input_tokens"`
						Output     int64 `json:"output_tokens"`
					}
				}
			}
			if json.Unmarshal(line, &l) == nil {
				u := l.Message.Usage
				messages[l.Message.ID] = status.Usage{Input: u.Input + u.CacheWrite, CacheRead: u.CacheRead, Output: u.Output}
			}
		case kind.Type == "result":
			// modelUsage には補助に使う別のモデルの分も入る
			var l struct {
				ModelUsage map[string]struct {
					InputTokens, CacheCreationInputTokens, CacheReadInputTokens, OutputTokens int64
				}
			}
			if json.Unmarshal(line, &l) == nil && len(l.ModelUsage) > 0 {
				clear(messages)
				for _, u := range l.ModelUsage {
					total = add(total, status.Usage{Input: u.InputTokens + u.CacheCreationInputTokens, CacheRead: u.CacheReadInputTokens, Output: u.OutputTokens})
				}
			}
			// 合計が出たら agy と同じくそこで終える。後ろの行を足すと二重に数える
			for _, u := range messages {
				total = add(total, u)
			}
			return total, true
		}
	}
	for _, u := range messages {
		total = add(total, u)
	}
	return total, false
}

type agyUsage struct {
	Input     int64 `json:"input_tokens"`
	CacheRead int64 `json:"cache_read_tokens"`
	Output    int64 `json:"output_tokens"` // thinking_tokens を含む
}

func (u agyUsage) usage() status.Usage {
	return status.Usage{Input: u.Input, CacheRead: u.CacheRead, Output: u.Output}
}

func add(a, b status.Usage) status.Usage {
	return status.Usage{Input: a.Input + b.Input, CacheRead: a.CacheRead + b.CacheRead, Output: a.Output + b.Output}
}
