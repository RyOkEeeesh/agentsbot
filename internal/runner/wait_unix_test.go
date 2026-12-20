//go:build unix

package runner

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOrcaWaitRetriesBrokenResult(t *testing.T) {
	f := &fakeOrca{wt: t.TempDir()}
	f.onLaunch = func(wt string) {
		// 読み取りは 200ms ごと。1 回目の読み取りの後に壊れた JSON を置き、2 回目の後に差し替える。
		time.Sleep(50 * time.Millisecond)
		writeResult(t, wt, `{"verdict":"approve",`)
		time.Sleep(200 * time.Millisecond)
		writeResult(t, wt, `{"verdict":"approve","summary":"ok"}`)
	}
	o := newTestOrca(f, 5*time.Second)
	o.Poll = 200 * time.Millisecond
	r, err := o.Review(context.Background(), req)
	if err != nil || r.Summary != "ok" {
		t.Fatalf("Review = %+v, %v", r, err)
	}
}

// .review を壊されても、タイムアウトを待たずにエラーで返る。
func TestOrcaReviewRejectsTamperedReviewDir(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, tamper := range map[string]func(wt string) error{
		"result fifo":    func(wt string) error { return syscall.Mkfifo(filepath.Join(wt, ResultFile), 0o644) },
		"exit fifo":      func(wt string) error { return syscall.Mkfifo(filepath.Join(wt, ExitFile), 0o644) },
		"result symlink": func(wt string) error { return os.Symlink(outside, filepath.Join(wt, ResultFile)) },
		"exit symlink":   func(wt string) error { return os.Symlink(outside, filepath.Join(wt, ExitFile)) },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeOrca{wt: t.TempDir()}
			f.onLaunch = func(wt string) {
				if err := tamper(wt); err != nil {
					t.Error(err)
				}
			}
			var log bytes.Buffer
			o := newTestOrca(f, 5*time.Second)
			o.Log = slog.New(slog.NewTextHandler(&log, nil))
			start := time.Now()
			_, err := o.Review(context.Background(), req)
			if err == nil || strings.Contains(err.Error(), "did not finish") || time.Since(start) > 2*time.Second {
				t.Errorf("err = %v after %s", err, time.Since(start))
			}
			if strings.Contains(log.String(), "SECRET") || strings.Contains(err.Error(), "SECRET") {
				t.Error("content behind a symlink leaked")
			}
		})
	}
}

// .review が消えていても、exit が symlink・ディレクトリでも、.review が symlink でも、リンク先は触らず exit を書き直す。
func TestAgyCommandRecreatesReviewDir(t *testing.T) {
	for name, setup := range map[string]func(wt, outside string) error{
		"missing":       func(wt, _ string) error { return nil },
		"exit symlink":  func(wt, o string) error { return mkdirSym(wt, o, ".review/exit") },
		"usage symlink": func(wt, o string) error { return mkdirSym(wt, o, ".review/usage.jsonl") },
		"exit dir":      func(wt, _ string) error { return os.MkdirAll(filepath.Join(wt, ExitFile, "x"), 0o755) },
		"review symlink": func(wt, o string) error {
			// リンク先にある exit は消されない
			if err := os.WriteFile(filepath.Join(filepath.Dir(o), "exit"), []byte("keep"), 0o644); err != nil {
				return err
			}
			return os.Symlink(filepath.Dir(o), filepath.Join(wt, ".review"))
		},
		"review dangling": func(wt, _ string) error {
			return os.Symlink("/nonexistent/dir", filepath.Join(wt, ".review"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			wt, outside := t.TempDir(), filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := setup(wt, outside); err != nil {
				t.Fatal(err)
			}
			exit := filepath.Join(wt, ExitFile)
			if out, err := exec.Command("sh", "-c", "agy() { echo out; return 3; }; "+agyCommand("s", "", "p", exit)).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if got, err := os.ReadFile(exit); err != nil || string(got) != "3\n" {
				t.Errorf("exit = %q, %v", got, err)
			}
			if got, _ := os.ReadFile(outside); string(got) != "keep" {
				t.Errorf("outside = %q", got)
			}
			if got, err := os.ReadFile(filepath.Join(filepath.Dir(outside), "exit")); err == nil && string(got) != "keep" {
				t.Errorf("exit behind symlink = %q", got)
			} else if err != nil && name == "review symlink" {
				t.Errorf("exit behind symlink was removed: %v", err)
			}
		})
	}
}

func mkdirSym(wt, target, rel string) error {
	if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, rel)), 0o755); err != nil {
		return err
	}
	return os.Symlink(target, filepath.Join(wt, rel))
}
