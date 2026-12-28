package fix

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type testRepo struct {
	remote, src, wt string
	head            string // feat の先端
	g               Git
	common          string
}

// newRepo は bare の「リモート」と、feat の先端で作った worktree を用意する。
func newRepo(t *testing.T) testRepo {
	d := t.TempDir()
	r := testRepo{remote: filepath.Join(d, "remote.git"), src: filepath.Join(d, "src"), wt: filepath.Join(d, "wt")}
	git(t, d, "init", "-q", "--bare", r.remote)
	git(t, d, "clone", "-q", r.remote, r.src)
	os.MkdirAll(filepath.Join(r.src, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(r.src, "a.go"), []byte("package a\n"), 0o644)
	os.WriteFile(filepath.Join(r.src, ".github", "workflows", "x.yml"), []byte("on: push\n"), 0o644)
	git(t, r.src, "add", ".")
	git(t, r.src, "commit", "-qm", "init")
	git(t, r.src, "push", "-q", "origin", "HEAD:refs/heads/feat")
	r.head = git(t, r.src, "rev-parse", "HEAD")
	git(t, r.src, "worktree", "add", "-q", "--detach", r.wt, r.head)
	r.g = Git{GitDir: git(t, r.wt, "rev-parse", "--absolute-git-dir"), WorkTree: r.wt}
	r.common = git(t, r.wt, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return r
}

func (r testRepo) commit(t *testing.T) (string, []string) {
	t.Helper()
	sha, files, err := r.g.Commit(context.Background(), "fixer", "fixer@x", "fix: 直す")
	if err != nil {
		t.Fatal(err)
	}
	return sha, files
}

func TestCommitNoChanges(t *testing.T) {
	r := newRepo(t)
	if sha, files := r.commit(t); sha != "" || len(files) != 0 {
		t.Errorf("sha=%q files=%v, want none", sha, files)
	}
}

func TestCommitExcludesFix(t *testing.T) {
	r := newRepo(t)
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // fixed\n"), 0o644)
	os.MkdirAll(filepath.Join(r.wt, ".fix"), 0o755)
	os.WriteFile(filepath.Join(r.wt, ".fix", "result.json"), []byte("{}"), 0o644)
	sha, files := r.commit(t)
	if sha == "" || !reflect.DeepEqual(files, []string{"a.go"}) {
		t.Errorf("sha=%q files=%v", sha, files)
	}
	if got := git(t, r.wt, "show", "-s", "--format=%an %s", sha); got != "fixer fix: 直す" {
		t.Errorf("commit = %q", got)
	}
	if parent := git(t, r.wt, "rev-parse", sha+"^"); parent != r.head {
		t.Errorf("parent = %s, want %s", parent, r.head)
	}
}

func TestCommitListsRenameSources(t *testing.T) {
	r := newRepo(t)
	os.Rename(filepath.Join(r.wt, ".github", "workflows", "x.yml"), filepath.Join(r.wt, "x.yml"))
	_, files := r.commit(t)
	if !reflect.DeepEqual(files, []string{".github/workflows/x.yml", "x.yml"}) {
		t.Errorf("files = %v, want both sides of the rename", files)
	}
}

func TestCommitIgnoresHooks(t *testing.T) {
	r := newRepo(t)
	mark := filepath.Join(t.TempDir(), "hook-ran")
	hooks := filepath.Join(r.common, "hooks")
	os.MkdirAll(hooks, 0o755)
	os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\ntouch "+mark+"\nexit 1\n"), 0o755)
	os.WriteFile(filepath.Join(hooks, "post-commit"), []byte("#!/bin/sh\ntouch "+mark+"\n"), 0o755)
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // fixed\n"), 0o644)
	if sha, _ := r.commit(t); sha == "" {
		t.Fatal("no commit")
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a hook ran")
	}
}

// エージェントがワークスペースの .git を書き換えても、控えた git ディレクトリに commit する。
func TestCommitUsesRecordedGitDir(t *testing.T) {
	r := newRepo(t)
	other := t.TempDir()
	git(t, other, "init", "-q")
	os.WriteFile(filepath.Join(r.wt, ".git"), []byte("gitdir: "+filepath.Join(other, ".git")+"\n"), 0o644)
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // fixed\n"), 0o644)
	sha, _ := r.commit(t)
	if parent := git(t, r.src, "rev-parse", sha+"^"); parent != r.head {
		t.Errorf("commit is not on the recorded repository: parent %s", parent)
	}
	if out, err := exec.Command("git", "-C", other, "rev-parse", "--verify", "-q", "HEAD").CombinedOutput(); err == nil {
		t.Errorf("the other repository got a commit: %s", out)
	}
}

func TestPushFastForward(t *testing.T) {
	r := newRepo(t)
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // fixed\n"), 0o644)
	sha, _ := r.commit(t)
	if err := (Git{GitDir: r.common}).Push(context.Background(), r.remote, "fixer", "tkn", sha, "feat"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, r.remote, "rev-parse", "refs/heads/feat"); got != sha {
		t.Errorf("remote feat = %s, want %s", got, sha)
	}
}

// 確認と push の間に人が push していたら、force しないので拒否される。
func TestPushRejectsMovedHead(t *testing.T) {
	r := newRepo(t)
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // fixed\n"), 0o644)
	sha, _ := r.commit(t)
	os.WriteFile(filepath.Join(r.src, "b.go"), []byte("package a\n"), 0o644)
	git(t, r.src, "add", ".")
	git(t, r.src, "commit", "-qm", "human")
	git(t, r.src, "push", "-q", "origin", "HEAD:refs/heads/feat")
	human := git(t, r.src, "rev-parse", "HEAD")
	if err := (Git{GitDir: r.common}).Push(context.Background(), r.remote, "fixer", "tkn", sha, "feat"); err == nil {
		t.Fatal("push succeeded over a moved head")
	}
	if got := git(t, r.remote, "rev-parse", "refs/heads/feat"); got != human {
		t.Errorf("remote feat = %s, want the human's %s", got, human)
	}
}

func TestPushDoesNotPutTokenInArgs(t *testing.T) {
	args, env := Git{GitDir: "/g"}.pushCommand("https://f/o/r.git", "fixer", "s3cret", "abc", "feat")
	if strings.Contains(strings.Join(args, " "), "s3cret") {
		t.Errorf("token in args: %v", args)
	}
	if !strings.Contains(strings.Join(env, "\n"), "GIT_CONFIG_VALUE_0=Authorization: Basic ") {
		t.Errorf("no auth header in env: %v", env)
	}
}

// Rewritten は Stage のあとに変更・削除された追跡中のファイルだけを返す。
func TestRewritten(t *testing.T) {
	r := newRepo(t)
	ctx := context.Background()
	os.WriteFile(filepath.Join(r.wt, "new.go"), []byte("package a\n"), 0o644)
	if _, err := r.g.Stage(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := r.g.Rewritten(ctx); err != nil || len(got) != 0 {
		t.Errorf("no rewrites: %v, %v", got, err)
	}
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // formatted\n"), 0o644)
	os.Remove(filepath.Join(r.wt, ".github", "workflows", "x.yml"))
	os.WriteFile(filepath.Join(r.wt, "out.js"), []byte("x"), 0o644)
	if got, err := r.g.Rewritten(ctx); err != nil || !reflect.DeepEqual(got, []string{".github/workflows/x.yml", "a.go"}) {
		t.Errorf("Rewritten = %v, %v", got, err)
	}
}

func TestStageRestore(t *testing.T) {
	r := newRepo(t)
	ctx := context.Background()
	if changed, err := r.g.Stage(ctx); err != nil || changed {
		t.Fatalf("no changes: changed=%v err=%v", changed, err)
	}
	// エージェントの変更
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // fixed\n"), 0o644)
	os.WriteFile(filepath.Join(r.wt, "new.go"), []byte("package a\n"), 0o644)
	os.MkdirAll(filepath.Join(r.wt, ".fix"), 0o755)
	os.WriteFile(filepath.Join(r.wt, ".fix", "check.log"), []byte("x"), 0o644)
	if changed, err := r.g.Stage(ctx); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	// 確認コマンドが書いたもの
	os.WriteFile(filepath.Join(r.wt, "a.go"), []byte("package a // formatted\n"), 0o644)
	os.MkdirAll(filepath.Join(r.wt, "gen"), 0o755)
	os.WriteFile(filepath.Join(r.wt, "gen", "out.js"), []byte("x"), 0o644)
	if err := r.g.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(r.wt, "a.go")); string(b) != "package a // fixed\n" {
		t.Errorf("a.go = %q", b)
	}
	for _, p := range []string{"new.go", ".fix/check.log"} {
		if _, err := os.Stat(filepath.Join(r.wt, p)); err != nil {
			t.Errorf("%s removed: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(r.wt, "gen")); err == nil {
		t.Error("gen/ is left")
	}
	_, files := r.commit(t)
	if !reflect.DeepEqual(files, []string{"a.go", "new.go"}) {
		t.Errorf("files = %v", files)
	}
}
