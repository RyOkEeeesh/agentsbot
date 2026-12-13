package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestParseResultRejectsIncompleteComment(t *testing.T) {
	for _, comment := range []string{
		`{"path":"","line":3,"body":"b"}`,
		`{"path":"a.go","line":3,"body":" \n\t"}`,
	} {
		in := `{"verdict":"comment","summary":"s","comments":[` + comment + `]}`
		if _, err := ParseResult([]byte(in)); err == nil || !strings.Contains(err.Error(), "is incomplete") {
			t.Errorf("ParseResult(%s) err = %v", in, err)
		}
	}
}

func TestOrcaReviewCleansUpWhenLaunchFails(t *testing.T) {
	f := &fakeOrca{wt: t.TempDir(), onLaunch: func(string) {}}
	o := newTestOrca(f, time.Second)
	launchErr := errors.New("launch failed")
	o.run = func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
		out, err := f.run(ctx, dir, name, args...)
		if args[0] == "terminal" && args[1] == "create" {
			return nil, launchErr
		}
		return out, err
	}
	if _, err := o.Review(context.Background(), req); !errors.Is(err, launchErr) {
		t.Errorf("err = %v", err)
	}
	if !strings.HasSuffix(f.called(), "orca terminal create\norca worktree rm\ngit branch -D") {
		t.Errorf("calls = %s", f.called())
	}
}

func TestRemoveWorkspaceDeletesBranch(t *testing.T) {
	var gotDir string
	var gotArgs []string
	var log bytes.Buffer
	o := NewOrca("orca", "", time.Second, slog.New(slog.NewTextHandler(&log, nil)))
	o.run = func(_ context.Context, dir, name string, args ...string) ([]byte, error) {
		if name == "git" {
			gotDir = dir
			gotArgs = args
			return nil, errors.New("git [branch -D -- agent/review-kakebo-7]: exit status 1: error: branch 'agent/review-kakebo-7' not found.")
		}
		return []byte(`{"ok":true}`), nil
	}
	o.RemoveWorkspace(Workspace{Path: "/wt", RepoPath: "/repos/kakebo", Branch: "agent/review-kakebo-7"})
	if gotDir != "/repos/kakebo" || strings.Join(gotArgs, " ") != "branch -D -- agent/review-kakebo-7" {
		t.Errorf("git call = dir:%q args:%v", gotDir, gotArgs)
	}
	if log.Len() != 0 {
		t.Errorf("not found should not warn, got %s", log.String())
	}

	o.run = func(_ context.Context, _, name string, _ ...string) ([]byte, error) {
		if name == "git" {
			return nil, errors.New("branch is checked out")
		}
		return []byte(`{"ok":true}`), nil
	}
	o.RemoveWorkspace(Workspace{Path: "/wt", RepoPath: "/repos/kakebo", Branch: "agent/review-kakebo-7"})
	if !strings.Contains(log.String(), "delete branch") {
		t.Errorf("expected warning log, got %q", log.String())
	}
}
