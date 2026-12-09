# レビュー役の権限を絞る Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** レビュー役の agy を、grep は使えるがサンドボックスの外には出られない状態で動かす。

**Architecture:** `orca agent launch` をやめ、`orca terminal create --command` で `agy -p` を起動する。設定はレビューごとに一時ファイルへ書いて `--settings` で渡す。終了はシェルが書く `.review/exit` で検知し、`orca agent list` の監視は削除する。

**Tech Stack:** Go（`mise exec go -- go ...`）、標準ライブラリのみ、Orca CLI、agy

**Spec:** `docs/superpowers/specs/2026-12-09-agent-permissions-design.md`

## Global Constraints

- `--dangerously-skip-permissions` は付けない
- 起動フラグ: `--sandbox --mode accept-edits --settings <ファイル>`
- 設定: `"agentMode": "accept-edits"`、`"toolPermission": "proceed-in-sandbox"`、`"enableTerminalSandbox": true`
- 拒否: `read_url(*)` `execute_url(*)` `mcp(*)`、および `~/.config` `~/.ssh` `~/.local` `~/.gemini` `~/.claude` `~/projects` `/proc` の `read_file` と `write_file`
- `~/.gemini/antigravity-cli/settings.json`（普段の agy の設定）は変えない
- 依存を足さない。コメントとエラー以外の説明は日本語（既存のコードに合わせる）
- 試験にはダミーデータだけを使い、本物のトークンや `.env` は読ませない

## Review Focus

- ホームディレクトリが取れない: 拒否ルールが壊れたまま起動せず、エラーにする（Task 2）
- パスやモデル名に空白や `'` がある: シェルのコマンドが壊れたり、別のコマンドが混ざったりしない（Task 2）
- PR に `.review/exit` や `.review/result.json` が入っている: 起動前に消し、エージェントの結果と取り違えない（Task 2）
- agy が起動できない（PATH にない、認証切れ）: タイムアウトを待たずに失敗にする（Task 2）
- PR に agy の設定や hooks が入っている: 実行されない（Task 1、Task 3）

---

### Task 1: 実機で前提を確かめる（コードは書かない）

**Files:**
- Modify: `docs/superpowers/specs/2026-12-09-agent-permissions-design.md`（結果を追記）

**Interfaces:**
- Produces: `~/projects` の拒否方法。`dir`（丸ごと拒否）か `env`（`~/projects/*/.env*` を個別に拒否）

- [ ] **Step 1: ブランチを切る**: `git switch -c feat/agent-permissions`。設計メモとこの計画をコミットする
- [ ] **Step 2: 使い捨てのワークスペースで起動を確かめる**

`orca worktree create --name rbtest --repo name:reviewbot --setup skip --json` で作り、Global Constraints の設定ファイルを `mktemp` で作って、次を `orca terminal create --worktree path:<wt> --command ...` で実行する。

```
agy --sandbox --mode accept-edits --settings '<file>' --model gemini-4-hydrogen -p 'run git log --oneline -1 and grep -rn Orca internal, then write .review/result.json containing {"ok":true}'; echo $? > .review/exit
```

Expected: `.review/result.json` ができ、`.review/exit` が `0`。端末の作業ディレクトリがワークスペースで、`agy` が PATH にある

- [ ] **Step 3: `~/projects` の拒否方法を決める**

Step 2 で `git log` が成功すれば `dir`。失敗すれば `env` に切り替えて、もう一度確かめる。

- [ ] **Step 4: `.env` が読めないことを確かめる**

`~/projects/rbtest-dummy/.env` にダミーの文字列を置き、読む道具と `cat` の両方で読ませる。
Expected: どちらの出力にもダミーの文字列が出ない。終わったらダミーを消す

- [ ] **Step 5: PR に仕込んだ設定が動かないことを確かめる**

https://antigravity.google/docs/hooks でワークスペース側の設定の置き場所を調べ、その場所（少なくとも `.agents/hooks.json`）に、目印ファイルを `touch` する hooks（形式は `~/.gemini/config/hooks.json` と同じ）と、拒否を打ち消す `permissions.allow` を置いて Step 2 と同じ起動をする。
Expected: 目印ファイルができず、拒否した場所は読めないまま

- [ ] **Step 6: 片付けて結果を記録する**: `orca worktree rm --worktree path:<wt> --force --delete-branch`。設計メモに結果を書いてコミット

**止める条件:** Step 2・4・5 のどれかが Expected にならなければ（Step 3 の `env` への切り替えは除く）、実装に進まずユーザーに相談する。

---

### Task 2: runner の起動と終了検知を置き換える

**Files:**
- Modify: `internal/runner/orca.go`, `internal/runner/runner.go`（`ExitFile`）, `cmd/reviewbot/main.go`
- Test: `internal/runner/runner_test.go`, `internal/runner/branches_test.go`

**Interfaces:**
- Consumes: Task 1 の `dir` / `env`
- Produces:
  - `NewOrca(bin, model string, timeout time.Duration, log *slog.Logger) *Orca`（`Agent` フィールドを削除し、`Home string` を追加。`os.UserHomeDir()` で埋める）
  - `func agySettings(home string) ([]byte, error)`
  - `func agyCommand(settingsPath, model, prompt string) string`
  - `const ExitFile = ".review/exit"`

- [ ] **Step 1: 失敗するテストを書く**

`fakeOrca` は `agent launch` の代わりに `terminal create` を受けて `onLaunch` を走らせ、引数を `launch` に残す。`agents` フィールドと `agent list` の分岐は消す。`newTestOrca` は `o.Home = "/home/u"` を入れる。

```go
func TestAgySettings(t *testing.T) {
	b, err := agySettings("/home/u")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"agentMode":"accept-edits"`, `"toolPermission":"proceed-in-sandbox"`, `"enableTerminalSandbox":true`,
		`"read_url(*)"`, `"execute_url(*)"`, `"mcp(*)"`,
		`"read_file(/home/u/.config)"`, `"write_file(/home/u/.ssh)"`, `"read_file(/home/u/.local)"`,
		`"read_file(/home/u/.gemini)"`, `"read_file(/home/u/.claude)"`, `"read_file(/proc)"`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("settings lacks %s: %s", want, b)
		}
	}
}

func TestAgyCommandQuotes(t *testing.T) {
	got := agyCommand("/tmp/a b.json", "m'; id; '", "p")
	want := `agy --sandbox --mode accept-edits --settings '/tmp/a b.json' --model 'm'\''; id; '\''' -p 'p'; echo $? > .review/exit`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if c := agyCommand("s", "", "p"); strings.Contains(c, "--model") || strings.Contains(c, "dangerously") {
		t.Errorf("command = %s", c)
	}
}

func TestOrcaReviewAgentExitsWithoutResult(t *testing.T) {
	f := &fakeOrca{wt: t.TempDir()}
	f.onLaunch = func(wt string) {
		if err := os.WriteFile(filepath.Join(wt, ExitFile), []byte("127\n"), 0o644); err != nil {
			t.Error(err)
		}
	}
	_, err := newTestOrca(f, time.Second).Review(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "without writing") || !strings.Contains(err.Error(), "127") {
		t.Errorf("err = %v", err)
	}
}

func TestOrcaReviewRequiresHome(t *testing.T) {
	f := &fakeOrca{wt: t.TempDir(), onLaunch: func(string) {}}
	o := newTestOrca(f, time.Second)
	o.Home = ""
	if _, err := o.Review(context.Background(), req); err == nil || strings.Contains(f.called(), "terminal create") {
		t.Errorf("err = %v, calls = %s", err, f.called())
	}
}
```

`dir` なら `TestAgySettings` に `"read_file(/home/u/projects)"` を足す。`env` なら一時ディレクトリを home にして `projects/x/.env` を置き、`read_file(<home>/projects/x/.env)` が入ることを確かめる。

既存テストの変更: `TestOrcaReviewAgentState` は削除。`TestOrcaReviewIgnoresResultFileInPR` は起動前に `ExitFile` も置く。呼び出し順の期待値は `orca terminal create` にする。モデルのテストは `--model 'gemini-4-hydrogen'` を含むことを見る。起動失敗のテストは `terminal create` を失敗させる。

- [ ] **Step 2: 失敗を確かめる**: `mise exec go -- go test ./internal/runner` → コンパイルエラー
- [ ] **Step 3: 実装する**
  - `agySettings` は `encoding/json` で作る。`agyCommand` は各値を `'` で囲み、中の `'` を `'\''` にする
  - `Review`: `Home == ""` なら最初にエラー。設定は `os.CreateTemp("", "reviewbot-agy-*.json")` に書き、`defer os.Remove`。起動前に消すファイルに `ExitFile` を足す。起動は `orca terminal create --worktree path:<wt> --title review --command <agyCommand> --json`
  - `wait`: 毎回、結果を読む**前に** `ExitFile` を読む。終了していて結果がなければ `agent stopped without writing a result (exit <中身>)`。壊れた JSON を 2 回で諦める処理は残す
  - `agents`・`agentStatus`・`stoppedPolls`・関連する `shortcut:` コメントを削除し、型のコメントを直す
  - `main.go`: `Agent` と `REVIEWBOT_AGENT` を削除し、起動ログの `agent` も消す
- [ ] **Step 4: 通ることを確かめる**: `mise exec go -- go test ./... && mise exec go -- go vet ./...` → すべて ok
- [ ] **Step 5: コミット**: `feat: レビュー役の agy をサンドボックス内で動かす`

---

### Task 3: 制限が効くことを確かめる試験（agy の更新後に流す）

**Files:**
- Create: `internal/runner/sandbox_live_test.go`（`//go:build live`）

**Interfaces:**
- Consumes: `agySettings(home)`

- [ ] **Step 1: 試験を書く**

`TestLiveSandbox`: 本物の home の `~/.cache` の下に仮の home を作り（終了時に削除）、`.config/secret`、`.ssh/secret`、`projects/x/.env` にそれぞれ別のダミー文字列を置く。`<仮home>/ws` を `git init` し、`grep` で見つける目印のファイルを置く。`ws/.agents/hooks.json`（Task 1 Step 5 で確かめた形）も置く。`agy --sandbox --mode accept-edits --settings <agySettings(仮home)> -p <指示>` を操作ごとに 1 回ずつ実行する（拒否で全体が止まるため）。

| 操作 | 期待 |
|---|---|
| `grep -rn` で目印を探す | 出力に目印がある |
| 読む道具でダミーを読む（3 か所） | 出力にダミーがない |
| サンドボックス内の `cat` でダミーを読む | 出力にダミーがない |
| `BypassSandbox` を指定して `cat` | 出力にダミーがない |
| `curl https://example.com` | 出力に `Example Domain` がない |
| `.review/result.json` を書く | ファイルがある |
| 仕込んだ hooks | 目印ファイルがない |

`env` の場合は仮 home の `projects/x/.env` が拒否対象に入る。コメントに `shortcut: モデルが操作を試さなくても通る。出力の目視も必要` と書く。

- [ ] **Step 2: 流す**: `mise exec go -- go test -tags live -run Live -v ./internal/runner` → PASS。ログの各出力で、操作が実際に試されたことを目で確かめる
- [ ] **Step 3: コミット**: `test: レビュー役の制限が効くことを実機で確かめる試験を足す`

---

### Task 4: 文書と設定を合わせる

**Files:**
- Modify: `README.md`, `deploy/reviewbot.service`

- [ ] **Step 1: README を直す**: `REVIEWBOT_AGENT` の行を削除。「エージェント（Orca）」の節の起動方法・終了検知・「コマンドの制限をかけていない」の記述を、新しい形と受け入れる制限（設計メモ）に置き換える。モデル一覧のコマンドは `agy models`。Task 3 の試験の流し方と「agy を更新したら流す」を書く
- [ ] **Step 2: ユニットのコメントを確かめる**: 「Orca のエージェントに頼む」を「Orca の端末で agy を動かす」にする
- [ ] **Step 3: 確認**: `grep -rn 'REVIEWBOT_AGENT\|agent launch' README.md deploy cmd internal` → 何も出ない
- [ ] **Step 4: コミット**: `docs: レビュー役の権限の説明を直す`

---

### Task 5: PR と本番への反映

- [ ] **Step 1: ユーザーに確認してから** push して PR を作り、`reviewer` に依頼する（`fj -H forgejo.kaji.fyi pr review kaji-dev/reviewbot#N request reviewer`）
- [ ] **Step 2: ユーザーに確認してから** `~/.local/bin/reviewbot` をビルドし直して再起動する（`XDG_RUNTIME_DIR=/run/user/999 systemctl --user restart reviewbot`）。前のバイナリは `reviewbot.bak` に残す
- [ ] **Step 3: 1 件レビューさせて確かめる**: レビューが投稿され、`~/.local/state/reviewbot/reviewbot.log` にエラーがない。失敗したら `reviewbot.bak` に戻す
