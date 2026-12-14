package fix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// CheckFile は push の前に走らせる確認コマンド（1 行 1 コマンド、# と空行は無視）。
// base 側から読むので、PR やエージェントはコマンドを書き換えられない。なければ確認しない。
const CheckFile = ".fixbot-check"

// CheckLog は落ちた確認の出力。直させるときにエージェントに読ませる。
const (
	CheckLog       = ".fix/check.log"
	PrevResultFile = ".fix/result-prev.json"
)

// maxCheckRetries は、確認が落ちたときにエージェントに直させる回数。
const maxCheckRetries = 2

// maxCheckOutput を超える確認の出力は末尾だけ残す（エラーはたいてい最後に出る）。
const maxCheckOutput = 8 << 10

// RetryPrompt は確認が落ちたあとにエージェントを起動し直すときの指示。
const RetryPrompt = "push 前の確認コマンドが失敗しました。" + CheckLog + " の出力を読んで原因を直してください。" +
	"前回の結果は " + PrevResultFile + " にあります。前回の内容に今回直したことを足して、" + InputFile + " の「結果の書き方」のとおり " + ResultFile + " に書いてください。"

// ParseCheck は CheckFile の中身からコマンドを取り出す。
func ParseCheck(data []byte) []string {
	var cmds []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			cmds = append(cmds, l)
		}
	}
	return cmds
}

// runCheck は dir で cmds を順に sh -c で走らせ、最初に落ちたものの出力（末尾）を返す。全部通れば ok。
// 環境変数は PATH と HOME だけ渡す（fixbot のトークンを PR のコードに見せない）。
func runCheck(ctx context.Context, dir string, cmds []string) (out string, ok bool, err error) {
	var buf bytes.Buffer
	for _, c := range cmds {
		fmt.Fprintf(&buf, "$ %s\n", c)
		cmd := exec.CommandContext(ctx, "sh", "-c", c)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "CI=1"}
		cmd.Stdout, cmd.Stderr = &buf, &buf
		// 子プロセス（pnpm → node など）ごと止める
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 10 * time.Second
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) {
				return "", false, fmt.Errorf("run check %q: %w", c, err)
			}
			fmt.Fprintf(&buf, "\n(%v)\n", err)
			b := buf.Bytes()
			tail := b[max(0, len(b)-maxCheckOutput):]
			if len(b) > maxCheckOutput {
				// 切り口がマルチバイト文字の途中なら、その欠けた先頭を読み飛ばす
				for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
					tail = tail[1:]
				}
			}
			return string(tail), false, nil
		}
	}
	return "", true, nil
}

// waitFile は path ができるまで poll ごとに見に行く。
func waitFile(ctx context.Context, path string, poll time.Duration) error {
	for {
		if _, err := os.Lstat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}
