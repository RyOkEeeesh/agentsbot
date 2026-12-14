package fix

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseCheck(t *testing.T) {
	got := ParseCheck([]byte("# 型\n\npnpm install --frozen-lockfile\n  pnpm astro check  \n"))
	want := []string{"pnpm install --frozen-lockfile", "pnpm astro check"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRunCheck(t *testing.T) {
	t.Setenv("FIXBOT_FORGEJO_TOKEN", "secret")
	dir := t.TempDir()

	if out, ok, err := runCheck(context.Background(), dir, []string{"true", "echo hi"}); err != nil || !ok || out != "" {
		t.Errorf("pass: out=%q ok=%v err=%v", out, ok, err)
	}

	// 最初に落ちたところで止め、出力を返す。トークンは見えない
	out, ok, err := runCheck(context.Background(), dir, []string{`echo "tok=[$FIXBOT_FORGEJO_TOKEN]"; echo boom >&2; exit 3`, "touch ran"})
	if err != nil || ok {
		t.Fatalf("fail: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(out, "tok=[]") || !strings.Contains(out, "boom") || !strings.Contains(out, "exit status 3") {
		t.Errorf("out = %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("ran the command after the failing one")
	}

	// 長い出力は末尾を残す
	out, _, _ = runCheck(context.Background(), dir, []string{"yes x | head -c 100000; echo END; false"})
	if len(out) > maxCheckOutput || !strings.Contains(out, "END") {
		t.Errorf("len=%d tail=%q", len(out), out[max(0, len(out)-40):])
	}

	// マルチバイト文字の途中で切っても不正な UTF-8 にならない
	out, _, _ = runCheck(context.Background(), dir, []string{"yes あ | head -c 100000; echo END; false"})
	if !utf8.ValidString(out) || len(out) > maxCheckOutput || !strings.Contains(out, "END") {
		t.Errorf("valid=%v len=%d", utf8.ValidString(out), len(out))
	}
}

func TestRunCheckCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go cancel()
	if _, _, err := runCheck(ctx, t.TempDir(), []string{"sleep 5 & sleep 5"}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestWaitFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "exit")
	go func() {
		time.Sleep(30 * time.Millisecond)
		os.WriteFile(p, []byte("0\n"), 0o644)
	}()
	if err := waitFile(context.Background(), p, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := waitFile(ctx, p+"-none", 5*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}
