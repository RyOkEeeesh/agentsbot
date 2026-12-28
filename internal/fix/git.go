package fix

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
)

// Git はエージェントが触ったワークスペースで git を動かす。hooks は動かさず、
// git ディレクトリはエージェントの起動前に控えたものを使う（ワークスペースの .git は書き換えられうる）。
type Git struct {
	GitDir   string
	WorkTree string
}

func (g Git) run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	base := []string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=", "-c", "core.fsmonitor=false", "--git-dir=" + g.GitDir}
	if g.WorkTree != "" {
		base = append(base, "--work-tree="+g.WorkTree)
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Dir = g.GitDir
	cmd.Env = append(os.Environ(), append([]string{"GIT_TERMINAL_PROMPT=0"}, env...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

// Commit は .fix を除いた変更をすべて commit し、sha と変更したパスを返す。変更がなければ sha は ""。
func (g Git) Commit(ctx context.Context, author, email, msg string) (string, []string, error) {
	if _, err := g.run(ctx, nil, "add", "-A", "--", ".", ":(exclude)"+Dir); err != nil {
		return "", nil, err
	}
	// 名前の変更は元と先の両方を見たいので、変更の検出をしない
	out, err := g.run(ctx, nil, "diff", "--cached", "--name-only", "--no-renames", "-z")
	if err != nil {
		return "", nil, err
	}
	files := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	if len(out) == 0 {
		return "", nil, nil
	}
	id := []string{"GIT_AUTHOR_NAME=" + author, "GIT_AUTHOR_EMAIL=" + email, "GIT_COMMITTER_NAME=" + author, "GIT_COMMITTER_EMAIL=" + email}
	if _, err := g.run(ctx, id, "-c", "commit.gpgsign=false", "commit", "--quiet", "--no-verify", "-m", msg); err != nil {
		return "", nil, err
	}
	sha, err := g.run(ctx, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSpace(string(sha)), files, nil
}

// Stage は .fix を除いた変更を index に載せ、変更があるかを返す。確認コマンドが書いたファイルを Restore で消せるようにする。
func (g Git) Stage(ctx context.Context) (bool, error) {
	if _, err := g.run(ctx, nil, "add", "-A", "--", ".", ":(exclude)"+Dir); err != nil {
		return false, err
	}
	out, err := g.run(ctx, nil, "diff", "--cached", "--name-only", "-z")
	return len(out) > 0, err
}

// Rewritten は、Stage のあとに書き換えられた追跡中のファイルを返す（新しく作られたファイルは含めない）。
func (g Git) Rewritten(ctx context.Context) ([]string, error) {
	out, err := g.run(ctx, nil, "diff", "--name-only", "--no-renames", "-z")
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), err
}

// Restore は作業ツリーを index に戻す（確認コマンドが変えた・作ったファイルを commit に入れない）。
// ignore されたもの（node_modules など）は、やり直しの確認で使うので残す。
func (g Git) Restore(ctx context.Context) error {
	if _, err := g.run(ctx, nil, "checkout", "--", ".", ":(exclude)"+Dir); err != nil {
		return err
	}
	_, err := g.run(ctx, nil, "clean", "-fdq", "--", ".", ":(exclude)"+Dir)
	return err
}

// Push は sha を url の branch に push する。force はしないので、branch が sha の親から動いていれば拒否される。
func (g Git) Push(ctx context.Context, url, login, token, sha, branch string) error {
	args, env := g.pushCommand(url, login, token, sha, branch)
	_, err := g.run(ctx, env, args...)
	return err
}

// pushCommand はトークンを引数に載せず（ps で見える）、環境変数の設定として渡す。
func (g Git) pushCommand(url, login, token, sha, branch string) (args, env []string) {
	auth := base64.StdEncoding.EncodeToString([]byte(login + ":" + token))
	return []string{"push", "--quiet", url, sha + ":refs/heads/" + branch},
		[]string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic " + auth}
}

// ForgejoPusher は fixer のトークンで Forgejo に push する。origin の認証だと fixer として push されないので使わない。
type ForgejoPusher struct {
	BaseURL      string // 例: https://forgejo.kaji.fyi
	Login, Token string
}

func (p ForgejoPusher) Push(ctx context.Context, gitDir string, pr forge.PullRequest, sha string) error {
	u := fmt.Sprintf("%s/%s/%s.git", strings.TrimRight(p.BaseURL, "/"), url.PathEscape(pr.Ref.Owner), url.PathEscape(pr.Ref.Repo))
	return Git{GitDir: gitDir}.Push(ctx, u, p.Login, p.Token, sha, pr.HeadBranch)
}
