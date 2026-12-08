package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Orca は Orca のエージェントにレビューさせる。
//
// PR ごとに Orca の新しいワークスペースを PR の head で作り（Orca の画面ではそのリポジトリのプロジェクトに出る）、
// エージェントを起動して結果ファイルを待つ。終わったら（失敗・キャンセルでも）ワークスペースを消す。
// orchestration worker-start はまとめ役の端末が要るので、systemd からも呼べる worktree create と agent launch を使う。
type Orca struct {
	Bin     string        // orca コマンド
	Agent   string        // 例: "antigravity"
	Model   string        // 空ならエージェントの既定のモデル
	Timeout time.Duration // 1 件のレビューにかけてよい時間
	Poll    time.Duration // 結果ファイルを見に行く間隔
	Log     *slog.Logger

	// run はコマンドを実行する（テストで差し替える）。
	run func(ctx context.Context, dir, name string, args ...string) ([]byte, error)
}

var _ Runner = (*Orca)(nil)

func NewOrca(bin, agent, model string, timeout time.Duration, log *slog.Logger) *Orca {
	return &Orca{Bin: bin, Agent: agent, Model: model, Timeout: timeout, Poll: 5 * time.Second, Log: log, run: runCmd}
}

func runCmd(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return out, ctx.Err() // キャンセル・タイムアウトで止めたことが呼び出し元に分かるように
	}
	if err != nil {
		return out, fmt.Errorf("%s %v: %w: %s", name, args, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

func (o *Orca) Review(ctx context.Context, req Request) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	pr := req.PR

	// Orca に登録したリポジトリは Forgejo と同じ名前にしておく。
	repo := "name:" + pr.Ref.Repo
	repoPath, err := o.repoPath(ctx, repo)
	if err != nil {
		return Result{}, err
	}
	// PR の head はまだ手元にないことがあるので取ってくる。
	// shortcut: リモート名は origin 決め打ち。別名のリポジトリが出てきたら設定にする。
	if _, err := o.run(ctx, repoPath, "git", "fetch", "--quiet", "origin", fmt.Sprintf("refs/pull/%d/head", pr.Ref.Number)); err != nil {
		return Result{}, fmt.Errorf("fetch pull head: %w", err)
	}

	// 時刻を付けて、前のレビューの片付けに失敗していても名前がぶつからないようにする
	name := fmt.Sprintf("review-%s-%d-%.8s-%s", pr.Ref.Repo, pr.Ref.Number, pr.HeadSHA, time.Now().Format("150405"))
	args := []string{"worktree", "create", "--name", name, "--repo", repo, "--base-branch", pr.HeadSHA,
		"--setup", "skip", "--json"} // setup（pnpm install など）は PR のスクリプトを動かすので走らせない
	if pr.URL != "" {
		args = append(args, "--reference", pr.URL)
	}
	out, err := o.run(ctx, "", o.Bin, args...)
	if err != nil {
		return Result{}, fmt.Errorf("create worktree: %w", err)
	}
	var created struct {
		Result struct {
			Worktree struct {
				Path string `json:"path"`
			} `json:"worktree"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &created); err != nil || created.Result.Worktree.Path == "" {
		return Result{}, fmt.Errorf("create worktree: unexpected output: %s", out)
	}
	wt := created.Result.Worktree.Path
	defer o.remove(wt)

	if err := os.MkdirAll(filepath.Join(wt, ".review"), 0o755); err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(wt, InputFile), []byte(Input(req)), 0o644); err != nil {
		return Result{}, err
	}
	// PR に結果ファイルが入っていても、エージェントの結果と取り違えないよう消しておく
	for _, f := range []string{ResultFile, ResultFile + ".tmp"} {
		if err := os.Remove(filepath.Join(wt, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Result{}, err
		}
	}
	launch := []string{"agent", "launch", "--agent", o.Agent, "--surface", "terminal", "--worktree", "path:" + wt, "--prompt", Prompt, "--json"}
	if o.Model != "" {
		launch = append(launch, "--model", o.Model)
	}
	if _, err := o.run(ctx, "", o.Bin, launch...); err != nil {
		return Result{}, fmt.Errorf("launch agent: %w", err)
	}
	return o.wait(ctx, wt)
}

// stoppedPolls 回続けてエージェントが止まって見えたら、終わったとみなす（Poll が 5 秒なら約 30 秒）。
const stoppedPolls = 6

// wait は結果ファイルが現れるまで待つ。読めない JSON が続けて 2 回出たら諦める
// （エージェントには tmp に書いてから mv するよう頼んでいるので、普通は書きかけを読まない）。
// エージェントが動いた後に done になるか一覧から消え、結果がないままなら、タイムアウトを待たずに諦める。
// 起動直後も done と出るので、working などか返答を一度見るまでは終了とみなさない。
// shortcut: 一度も動かずに終わった起動失敗は起動中と区別できず、タイムアウトまで待つ。Orca が区別できる状態を出したら直す。
func (o *Orca) wait(ctx context.Context, wt string) (Result, error) {
	path := filepath.Join(wt, ResultFile)
	var lastErr error
	ran, stopped := false, 0
	t := time.NewTicker(o.Poll)
	defer t.Stop()
	for {
		// 状態を見た後に結果ファイルを読むので、終了の直前に書かれた結果は取りこぼさない
		if data, err := os.ReadFile(path); err == nil {
			r, err := ParseResult(data)
			if err == nil {
				return r, nil
			}
			if lastErr != nil {
				// このあとワークスペースごと消えるので、中身の先頭を残す
				o.Log.Warn("broken review result", "head", string(data[:min(len(data), 500)]), "err", err)
				return Result{}, err
			}
			lastErr = err
		} else if !errors.Is(err, os.ErrNotExist) {
			return Result{}, err
		} else if stopped >= stoppedPolls {
			return Result{}, errors.New("agent stopped without writing a result")
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return Result{}, fmt.Errorf("agent did not finish within %s", o.Timeout)
			}
			return Result{}, ctx.Err()
		case <-t.C:
		}
		agents, err := o.agents(ctx, wt)
		if err != nil {
			o.Log.Warn("check review agent", "path", wt, "err", err)
			stopped = 0
			continue
		}
		idle := true
		for _, a := range agents {
			idle = idle && a.State == "done"
			ran = ran || a.State != "done" || a.LastAssistantMessage != ""
		}
		if ran && idle {
			stopped++
		} else {
			stopped = 0
		}
	}
}

type agentStatus struct {
	State                string `json:"state"` // working, blocked, waiting, done
	LastAssistantMessage string `json:"lastAssistantMessage"`
}

// agents はワークスペースのエージェントの状態を返す。
func (o *Orca) agents(ctx context.Context, wt string) ([]agentStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second) // 固まっても結果ファイルを見に戻れるように
	defer cancel()
	out, err := o.run(ctx, "", o.Bin, "agent", "list", "--worktree", "path:"+wt, "--json")
	if err != nil {
		return nil, err
	}
	var listed struct {
		OK     bool `json:"ok"`
		Result struct {
			Agents []agentStatus `json:"agents"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &listed); err != nil || !listed.OK || listed.Result.Agents == nil {
		return nil, fmt.Errorf("agent list: unexpected output: %s", out)
	}
	return listed.Result.Agents, nil
}

func (o *Orca) repoPath(ctx context.Context, repo string) (string, error) {
	out, err := o.run(ctx, "", o.Bin, "repo", "show", "--repo", repo, "--json")
	if err != nil {
		return "", fmt.Errorf("repository is not registered in Orca (%s): %w", repo, err)
	}
	var shown struct {
		Result struct {
			Repo struct {
				Path string `json:"path"`
			} `json:"repo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &shown); err != nil || shown.Result.Repo.Path == "" {
		return "", fmt.Errorf("repo show: unexpected output: %s", out)
	}
	return shown.Result.Repo.Path, nil
}

// remove はワークスペースを消す。エージェントの端末も止まる。キャンセル後でも消せるよう別の ctx を使う。
func (o *Orca) remove(wt string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := o.run(ctx, "", o.Bin, "worktree", "rm", "--worktree", "path:"+wt, "--force", "--delete-branch", "--json"); err != nil {
		o.Log.Warn("remove review worktree", "path", wt, "err", err)
	}
}
