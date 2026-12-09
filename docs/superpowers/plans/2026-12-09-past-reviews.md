# 過去のレビューを渡す（手順 5）Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 再レビューで、前回の指摘と返信を踏まえて判定する。

**Architecture:** `forge` が Forgejo から過去のレビューを取り、`pipeline` が `runner.Request` に入れ、`runner.Input` が `input.md` に載せる。エージェントは未解消を `unresolved` で返し、`buildReview` が 1 件でもあれば変更要求にする。

**Tech Stack:** Go（標準ライブラリのみ）、Forgejo REST API v1

**Spec:** `docs/superpowers/specs/2026-12-09-past-reviews-design.md`

## Global Constraints

- テストは `mise exec go -- go test ./...`。依存は足さない
- ブランチは `feat/past-reviews`（main に直接 commit しない）
- コミットには `Co-Authored-By: Claude Sonnet 5.5 <noreply@anthropic.com>` を付ける
- `docs/superpowers/specs/2026-12-09-agent-permissions-design.md` は未承認の別件なので commit しない
- 過去のレビューは合計 100 KB まで
- 取得に失敗したらレビューも失敗にする（投稿しない）
- resolve の操作、SQLite、会話タブのコメントは扱わない

## Review Focus

- 3 回目以降: 未解消は出し直さないので、前回の総評の「未解消」一覧も引き継がれること（Task 3 のプロンプトとテスト）
- 一番新しいレビューだけで 100 KB を超える: 丸ごと落とさず、切り詰めて載せる（Task 3）
- サーバーが 1 ページの件数を 50 より少なくする: 空のページまで読む（Task 2）
- 退会したユーザー（`user: null`）や resolve されていないコメント（`resolver: null`）で落ちない（Task 2）
- 返信の中の ``` や指示文: 囲みが閉じず、指示として扱われない（Task 3）

---

### Task 1: 実機で API の返り方を確かめる

**Files:** なし（結果が下の前提と違えば、実装せず設計に戻る）

前提（公開の swagger で項目名は確認済み）: `…/reviews/{id}/comments` は `path` `position` `original_position` `body` `user` `resolver` を返す。

- [x] **Step 1:** ユーザーに、bot の行コメントがある PR で「返信を 1 つ」「別のスレッドを resolve」してもらう
- [x] **Step 2:** ユーザーの許可を得て、`~/.config/reviewbot/env` の bot のトークンで `GET …/pulls/{n}/reviews` と各 `…/comments` を読む（GET のみ。トークンは出力しない）
- [x] **Step 3:** 確認する。返信がいずれかのレビューの comments に同じ `path` と `position` で出る。resolve したコメントの `resolver` が null でない

### Task 2: `forge.ListReviews`

**Files:**
- Modify: `internal/forge/forge.go`, `internal/forge/forgejo.go`, `internal/pipeline/pipeline_test.go`（fakeForge）
- Test: `internal/forge/forgejo_test.go`

**Interfaces（Produces）:**

```go
type PastReview struct {
	Author, State, CommitID, Body string
	Comments []PastComment
}
type PastComment struct {
	Author, Path, Body string
	Line     int  // position。0 なら original_position
	Resolved bool // resolver が null でない
}
// Client に追加。API の順（古い順）で返す
ListReviews(ctx context.Context, ref PRRef) ([]PastReview, error)
```

- [ ] **Step 1: 失敗するテスト `TestForgejoListReviews`** — httptest で次を返す
  - `?page=1`: id 1（`REQUEST_CHANGES`、comments_count 2）と id 2（`PENDING`）。`?page=2`: id 3（`REQUEST_REVIEW`）と id 4（`COMMENT`、`user: null`、comments_count 0）。`?page=3`: `[]`
  - id 1 の comments: 1 件目は `position: 3, resolver: null`、2 件目は `position: 0, original_position: 7, resolver: {"login":"u"}`
  - 検証: 返るのは id 1 と 4 の順に 2 件。`Comments[0]` は `Line 3, Resolved false`、`Comments[1]` は `Line 7, Resolved true`。2 件目の `Author == ""`。id 2・3・4 の comments は呼ばれない
- [ ] **Step 2:** `mise exec go -- go test ./internal/forge/` → FAIL（`ListReviews` がない）
- [ ] **Step 3:** 実装。`?limit=50&page=N` を空のページまで読む。`PENDING` と `REQUEST_REVIEW` は除く。fakeForge には `reviews []forge.PastReview` と `reviewsErr error` を返す `ListReviews` を足す
- [ ] **Step 4:** `mise exec go -- go test ./...` → PASS
- [ ] **Step 5:** `git commit -m "feat: PR の過去のレビューを取得する"`

### Task 3: 過去のレビューを渡し、未解消なら変更要求にする

渡すことと `unresolved` の判定は、片方だけだと承認の抜けができるので 1 つにする。

**Files:**
- Modify: `internal/runner/runner.go`, `internal/pipeline/pipeline.go`, `cmd/reviewbot/`（Reviewer の受け渡し）, `README.md`
- Test: `internal/runner/runner_test.go`, `internal/pipeline/pipeline_test.go`

**Interfaces:**
- Consumes: Task 2 の `ListReviews`, `PastReview`
- Produces: `runner.Request{PR, Prepared, Past []forge.PastReview, Reviewer string}`、`runner.Result.Unresolved []string`（`json:"unresolved"`）、`Pipeline.Reviewer string`（`REVIEWBOT_REVIEWER` の値）

- [ ] **Step 1: 失敗するテスト（runner）**
  - `TestParseResult` に追加: `"unresolved":["a.go:3 nil"]` が読める。`"unresolved":[" "]` はエラー
  - `TestInputPastReviews`: `Past` が空なら `## 過去のレビュー` がない。あれば、投稿者・State・CommitID・本文・`a.go:3`・コメントの投稿者・`resolve 済み`・`bot のログイン名: reviewer` が出る
  - 本文の `<details><summary>reviewbot の前処理</summary>…</details>` は出ない。その前の `### 未解消の指摘` の一覧は残る
  - 100 KB 超: 古いレビューが消えて `古いレビューを省略しました` が出る。1 件だけで超える場合は、先頭が残り `utf8.ValidString` が true
  - `TestInputFence` に追加: 行コメントの本文に ```` ```` ```` があると、囲みがそれより長くなる
- [ ] **Step 2: 失敗するテスト（pipeline）**
  - verdict `approve`、comments なし、`Unresolved: ["a.go:3 nil"]` → `EventRequestChanges`、Body に `### 未解消の指摘` と `- a.go:3 nil`
  - `fakeForge.reviews` が `fr.got[0].Past` に入り、`Reviewer` も入る
  - `reviewsErr` あり → runner を呼ばず、投稿せず、`isDone("d1") == false`
- [ ] **Step 3:** `mise exec go -- go test ./...` → FAIL
- [ ] **Step 4: 実装**
  - `pipeline.run`: ループの中で `ListReviews` を呼ぶ（head が動いてやり直すときも取り直す）
  - `buildReview`: `Unresolved` があれば `EventRequestChanges`。総評の直後に `### 未解消の指摘` の箇条書き
  - `Input`: `## diff` の前に `## 過去のレビュー`。上限は `const maxPastBytes = 100 << 10`。新しい方から詰めて、古い順に出す。中身は `fenceFor` の対象にする
  - `Input` の「守ること」の 3 つ目に「過去のレビュー」も含める。JSON の例に `"unresolved": ["path:line と指摘の要約"]` を足し、verdict の説明を「新規の指摘か未解消が 1 つでもあれば request_changes」にする
  - `Past` があるときだけ、次の指示を節の頭に書く

```
bot のログイン名: <Reviewer>
bot の前の指摘（行コメント、総評、「未解消の指摘」の一覧）を、今のコードと返信の中身で分ける。人のコメントは判断の材料にする。

- コードが直っている: 解消
- 直っておらず、返信がない: 未解消
- 理由の返信があり、コードと照らして妥当: 取り下げ
- 理由が妥当でない、コードと食い違う: 未解消（理由を summary に書く）
- 「後で直す」「別の PR でやる」という返信: 保留。🔴 でも承認を止めない
- resolve 済み: 終わり

未解消は comments に出し直さず、unresolved に入れる。解消・取り下げ・保留は、理由と一緒に summary に書く。
```

  - README: 冒頭を手順 1〜5 にする。`forge` の説明、エージェントの手順 3・4（過去のレビュー、`unresolved`）、方針の承認条件を直す
  - `pipeline.go` の「手順 5 で SQLite に移す。」を消す
- [ ] **Step 5:** `mise exec go -- go test ./...` と `mise exec go -- go vet ./...` → PASS
- [ ] **Step 6:** `git commit -m "feat: 再レビューで過去のレビューを渡し、未解消があれば変更を要求する"`（spec とこの計画も含める）

実機の再レビュー確認と、常駐中の bot の入れ替え・PR 作成は、実装後にユーザーに確認してから行う。
