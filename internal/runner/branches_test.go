package runner

import (
	"context"
	"errors"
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
	if !strings.HasSuffix(f.called(), "orca terminal create\norca worktree rm") {
		t.Errorf("calls = %s", f.called())
	}
}
