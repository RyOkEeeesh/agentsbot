package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
)

// Orca は Orca のエージェントにレビューさせる。
//
// PR ごとに Orca の新しいワークスペースを PR の head で作り（Orca の画面ではそのリポジトリのプロジェクトに出る）、
// その端末で権限を絞った agy（Claude があれば claude）を起動して結果ファイルを待つ。終わったら（失敗・キャンセルでも）ワークスペースを消す。
// orca agent launch は権限の指定を渡せないので、terminal create でコマンドを実行する。
type Orca struct {
	Bin   string // orca コマンド
	Home  string // 拒否する場所を決めるホームディレクトリ
	Model string // 空ならエージェントの既定のモデル
	// Claude が空でなければ、Review は agy の代わりにこの claude コマンドを使う（Model と Effort を渡す）。
	Claude, Effort string
	Timeout        time.Duration // エージェント 1 回の起動にかけてよい時間（フォールバックすると agy と claude で別々に数える）
	Poll           time.Duration // 結果ファイルを見に行く間隔
	// ExitGrace は、結果が書かれたあと、使用トークンの合計が出るまで待つ時間の上限。
	ExitGrace time.Duration
	Log       *slog.Logger

	// run はコマンドを実行する（テストで差し替える）。
	run func(ctx context.Context, dir, name string, args ...string) ([]byte, error)
}

var _ Runner = (*Orca)(nil)

func NewOrca(bin, model string, timeout time.Duration, log *slog.Logger) *Orca {
	home, _ := os.UserHomeDir() // 取れなければ Review がエラーにする
	return &Orca{Bin: bin, Home: home, Model: model, Timeout: timeout, Poll: 5 * time.Second, ExitGrace: 30 * time.Second, Log: log, run: runCmd}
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
	if !filepath.IsAbs(o.Home) {
		return Result{}, fmt.Errorf("home directory is unknown: %q", o.Home)
	}
	prefix, name := "review", "agy"
	if o.Claude != "" {
		prefix, name = "review-claude", "claude"
	}
	ws, err := o.CreateWorkspace(ctx, pr, prefix)
	if err != nil {
		return Result{}, err
	}
	defer o.RemoveWorkspace(ws)
	wt := ws.Path

	if err := cleanWorkspace(wt); err != nil {
		return Result{}, err
	}
	req.Commits = o.commits(ctx, ws.RepoPath, pr)
	if err := os.MkdirAll(filepath.Join(wt, ".review"), 0o755); err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(wt, InputFile), []byte(Input(req)), 0o644); err != nil {
		return Result{}, err
	}
	exit := filepath.Join(wt, ExitFile)
	if o.Claude == "" {
		done, err := o.Launch(ctx, wt, "review", Prompt, exit)
		if err != nil {
			return Result{}, err
		}
		defer done()
	} else {
		// 読むことと結果を書くことだけさせる
		c := ClaudeCommand(o.Claude, o.Model, o.Effort, "Read,Grep,Glob,Write", claudePrompt)
		if err := o.LaunchCommand(ctx, wt, "review", WithExitFile(c, exit)); err != nil {
			return Result{}, err
		}
	}
	status.Update(ctx, func(j *status.Job) { j.Stage, j.Agent, j.Viewpoint = status.StageAI, name, 0 })
	var r Result
	err = o.Wait(ctx, filepath.Join(wt, ResultFile), exit, func(data []byte) (err error) {
		if r, err = ParseResult(data); err != nil {
			return fmt.Errorf("%w: %w", ErrBadResult, err)
		}
		return nil
	})
	return r, err
}

// Workspace は PR の head で作った Orca のワークスペース。
type Workspace struct {
	Path     string // ワークスペース（git worktree）のパス
	RepoPath string // Orca に登録したリポジトリ本体のパス
	Branch   string // Orca が作ったローカルブランチ名（refs/heads/ なし）
}

// CreateWorkspace は PR の head を取ってきて、Orca のワークスペースを作る。名前は prefix で始まる。
// 片付けは呼び出し側が RemoveWorkspace で行う。
func (o *Orca) CreateWorkspace(ctx context.Context, pr forge.PullRequest, prefix string) (Workspace, error) {
	// Orca に登録したリポジトリは Forgejo と同じ名前にしておく。
	repo := "name:" + pr.Ref.Repo
	repoPath, err := o.repoPath(ctx, repo)
	if err != nil {
		return Workspace{}, err
	}
	// PR の head はまだ手元にないことがあるので取ってくる。
	// shortcut: リモート名は origin 決め打ち。別名のリポジトリが出てきたら設定にする。
	if _, err := o.run(ctx, repoPath, "git", "fetch", "--quiet", "origin", fmt.Sprintf("refs/pull/%d/head", pr.Ref.Number)); err != nil {
		return Workspace{}, fmt.Errorf("fetch pull head: %w", err)
	}

	// 時刻を付けて、前の片付けに失敗していても名前がぶつからないようにする
	name := fmt.Sprintf("%s-%s-%d-%.8s-%s", prefix, pr.Ref.Repo, pr.Ref.Number, pr.HeadSHA, time.Now().Format("150405"))
	args := []string{"worktree", "create", "--name", name, "--repo", repo, "--base-branch", pr.HeadSHA,
		"--setup", "skip", "--json"} // setup（pnpm install など）は PR のスクリプトを動かすので走らせない
	if pr.URL != "" {
		args = append(args, "--reference", pr.URL)
	}
	out, err := o.run(ctx, "", o.Bin, args...)
	if err != nil {
		return Workspace{}, fmt.Errorf("create worktree: %w", err)
	}
	var created struct {
		Result struct {
			Worktree struct {
				Path   string `json:"path"`
				Branch string `json:"branch"`
			} `json:"worktree"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &created); err != nil || created.Result.Worktree.Path == "" {
		return Workspace{}, fmt.Errorf("create worktree: unexpected output: %s", out)
	}
	return Workspace{
		Path:     created.Result.Worktree.Path,
		RepoPath: repoPath,
		Branch:   strings.TrimPrefix(created.Result.Worktree.Branch, "refs/heads/"),
	}, nil
}

// Launch はワークスペースの Orca の端末で、権限を絞った agy を prompt で起動する。
// 終わるまで done を呼ばない（設定の一時ファイルを消す）。
func (o *Orca) Launch(ctx context.Context, wt, title, prompt, exitFile string) (done func(), err error) {
	if !filepath.IsAbs(o.Home) {
		return nil, fmt.Errorf("home directory is unknown: %q", o.Home)
	}
	// 設定はエージェントが書き換えられない場所に置く（~/.cache は拒否している）
	cache := filepath.Join(o.Home, ".cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	settings, err := agySettings(o.Home)
	if err != nil {
		return nil, err
	}
	sf, err := os.CreateTemp(cache, "reviewbot-agy-*.json")
	if err != nil {
		return nil, err
	}
	done = func() { _ = os.Remove(sf.Name()) }
	_, werr := sf.Write(settings)
	if err := errors.Join(werr, sf.Close()); err != nil {
		done()
		return nil, err
	}
	if err := o.LaunchCommand(ctx, wt, title, agyCommand(sf.Name(), o.Model, prompt, exitFile)); err != nil {
		done()
		return nil, err
	}
	return done, nil
}

// LaunchCommand はワークスペースの Orca の端末で command を実行する。終了は WithExitFile で知らせる。
func (o *Orca) LaunchCommand(ctx context.Context, wt, title, command string) error {
	if _, err := o.run(ctx, "", o.Bin, "terminal", "create", "--worktree", "path:"+wt, "--title", title,
		"--command", command, "--json"); err != nil {
		return fmt.Errorf("launch agent: %w", err)
	}
	return nil
}

// ErrNoResult はエージェントが結果ファイルを書かずに終了したときのエラー。
var ErrNoResult = errors.New("agent stopped without writing a result")

// ErrBadResult はエージェントの書いた結果が読めなかった（JSON が壊れている、項目が足りない）ときのエラー。
var ErrBadResult = errors.New("agent wrote a bad result")

// Wait は結果ファイルが現れるまで待ち、parse に渡す。parse が続けて 2 回失敗したら諦める
// （エージェントには tmp に書いてから mv するよう頼んでいるので、普通は書きかけを読まない）。
// エージェントが終わって（exitPath が書かれて）結果がなければ、タイムアウトを待たずに諦める。
// 待つ間、exitPath の隣の progress（ProgressFile）に書かれた観点の番号と、UsageFile の使用トークンを画面に出す。
func (o *Orca) Wait(ctx context.Context, resultPath, exitPath string, parse func([]byte) error) error {
	var lastErr error
	t := time.NewTicker(o.Poll)
	defer t.Stop()
	progress := filepath.Join(filepath.Dir(exitPath), filepath.Base(ProgressFile))
	reportUsage := usageReporter(ctx, filepath.Join(filepath.Dir(exitPath), UsageFile))
	for {
		reportViewpoint(ctx, progress)
		reportUsage()
		// 終了を見た後に結果ファイルを読むので、終了の直前に書かれた結果は取りこぼさない
		code, exitErr := readRegular(exitPath)
		if exitErr != nil && !errors.Is(exitErr, os.ErrNotExist) {
			return exitErr
		}
		if data, err := readRegular(resultPath); err == nil {
			err := parse(data)
			if err == nil {
				o.settleUsage(ctx, exitPath, reportUsage)
				return nil
			}
			if lastErr != nil {
				// このあとワークスペースごと消えるので、中身の先頭を残す
				o.Log.Warn("broken agent result", "head", string(data[:min(len(data), 500)]), "err", err)
				return err
			}
			lastErr = err
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		} else if exitErr == nil && len(code) > 0 { // 空ならシェルが書いている途中
			o.settleUsage(ctx, exitPath, reportUsage)
			return fmt.Errorf("%w (exit %s)", ErrNoResult, bytes.TrimSpace(code))
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("agent did not finish within %s", o.Timeout)
			}
			return ctx.Err()
		case <-t.C:
		}
	}
}

// usageReporter は path の使用トークンを読んで記録する関数を返す。戻り値は、最後の合計まで読めたか。
// サイズと更新時刻が前に読んだときと同じなら、読み直さない。
// shortcut: 変わっていればファイル全体を読む。出力が何十 MB にもなるなら、続きから読むようにする。
func usageReporter(ctx context.Context, path string) func() bool {
	set := status.UsageSetter(ctx)
	var (
		lastSize int64 = -1
		lastMod  time.Time
		lastDone bool
	)
	return func() bool {
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			return false
		}
		if st.Size() == lastSize && st.ModTime().Equal(lastMod) {
			return lastDone
		}
		data, err := readRegular(path)
		if err != nil {
			return false
		}
		u, done := parseUsage(data)
		lastSize, lastMod, lastDone = st.Size(), st.ModTime(), done
		if u != (status.Usage{}) {
			set(u)
		}
		return done
	}
}

// settleUsage は、エージェントが最後の一言を終えて使用トークンの合計を出すのを ExitGrace まで待つ。
// 合計を出さずに終わることもあるので、終了コードが書かれていれば少しだけ待って諦める（tee は終了コードより遅れて書くことがある）。
// 制限時間が近ければ待たない（使い切ると、このあとの commit などが失敗する）。
func (o *Orca) settleUsage(ctx context.Context, exitPath string, report func() bool) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 2*o.ExitGrace {
		report()
		return
	}
	grace := time.After(o.ExitGrace)
	for exited := 0; !report() && exited < 2; {
		if _, err := os.Lstat(exitPath); err == nil {
			exited++
		}
		select {
		case <-ctx.Done():
			return
		case <-grace:
			return
		case <-time.After(min(o.Poll, 200*time.Millisecond)):
		}
	}
}

// maxProgressBytes は ProgressFile から読む上限。書かれるのは数字 1 つだけ。
const maxProgressBytes = 64

// reportViewpoint は path に 1〜4 が書いてあれば、今の観点として記録する。自己申告なので、それ以外は無視する。
func reportViewpoint(ctx context.Context, path string) {
	data, err := readRegularMax(path, maxProgressBytes)
	if err != nil {
		return
	}
	if s := string(bytes.TrimSpace(data)); len(s) == 1 && s[0] >= '1' && s[0] <= '4' {
		status.Update(ctx, func(j *status.Job) { j.Viewpoint = int(s[0] - '0') })
	}
}

// maxCommitBytes を超えるコミット一覧は切る。
const maxCommitBytes = 8 << 10

// commits はこの PR のコミット一覧を返す。レビュー役は git を使えないので、ここで取って渡す。
// 取れなくてもレビューはできるので、失敗は警告にとどめる。
func (o *Orca) commits(ctx context.Context, repoPath string, pr forge.PullRequest) string {
	base := pr.MergeBase
	if base == "" {
		base = pr.BaseSHA
	}
	if base == "" {
		return ""
	}
	out, err := o.run(ctx, repoPath, "git", "log", "--max-count=50", "--format=- %h %s%n%b", base+".."+pr.HeadSHA, "--")
	if err != nil {
		o.Log.Warn("list commits", "pr", pr.Ref, "err", err)
		return ""
	}
	if len(out) > maxCommitBytes {
		return strings.ToValidUTF8(string(out[:maxCommitBytes]), "") + "\n（以下省略）\n"
	}
	return string(out)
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

// RemoveWorkspace はワークスペースと一時ブランチを消す。エージェントの端末も止まる。キャンセル後でも消せるよう別の ctx を使う。
func (o *Orca) RemoveWorkspace(ws Workspace) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := o.run(ctx, "", o.Bin, "worktree", "rm", "--worktree", "path:"+ws.Path, "--force", "--delete-branch", "--json"); err != nil {
		o.Log.Warn("remove worktree", "path", ws.Path, "err", err)
	}
	if ws.Branch != "" && ws.RepoPath != "" {
		// orca worktree rm --delete-branch は未マージのブランチを残すので、ここで確実に消す。
		if _, err := o.run(ctx, ws.RepoPath, "git", "branch", "-D", "--", ws.Branch); err != nil && !strings.Contains(err.Error(), "not found") {
			o.Log.Warn("delete branch", "repo", ws.RepoPath, "branch", ws.Branch, "err", err)
		}
	}
}

// readRegular は通常ファイルだけを読む。レビュー役は .review に書けるので、FIFO（読むと止まる）や
// symlink（外のファイルを読む）に差し替えられうる。開くときに拒否して、確認と読み取りの間の差し替えも防ぐ。
// shortcut: .review 自体が symlink なのは見ない（中身は元から信用しない）。unix 専用、他 OS に出すなら分ける。
func readRegular(path string) ([]byte, error) {
	return readRegularMax(path, math.MaxInt64)
}

// readRegularMax は readRegular と同じで、先頭の limit バイトまでしか読まない。
func readRegularMax(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	return io.ReadAll(io.LimitReader(f, limit))
}
