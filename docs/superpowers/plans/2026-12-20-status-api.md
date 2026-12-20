# 状態を返す API Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** reviewbot と fixbot が、実行中・待ち・最近の結果を `GET /status`（JSON）と `GET /status/events`（SSE）で返す。

**Architecture:** 新しい `internal/status` の `Board` が状態を持つ。`Board.Submit` が queue への登録と待ち・実行中・終了の記録をまとめて行い、処理の途中の段階は ctx に載せた 1 件分の記録に `status.Update` で書く（`Runner`・`Agent` のインターフェースは変えない）。変化は「今の状態まるごと」を SSE で送る。

**Tech Stack:** Go 1.27、標準ライブラリだけ

**Spec:** `docs/superpowers/specs/2026-12-19-status-api-design.md`

## Global Constraints

- 外部の依存を足さない（`go.mod` に require を増やさない）
- 返すのは種類と番号。日本語の文言は画面側が持つ。例外はエラー文・直さなかった理由・指摘の 1 行目（そのまま返す）
- 最近の結果は bot ごとに新しい順で 50 件。メモリだけ（再起動で消える）
- 状態の記録や進み具合の読み取りに失敗しても、レビューと修正は続ける。見ている人が遅くても待たせない
- `agent` が fixbot かセッションかは推測しない。`sender` のログイン名をそのまま返す
- コメントとコミットメッセージは既存にならって日本語
- 作業場所は `/home/orca/projects/agentsbot-status`（ブランチ `feat/status-api`）。go は `mise exec go -- go`

## Review Focus

1. 実行中の PR に再依頼が来る: 古い方は「中断」になり、新しい方が待ち → 実行中に移る。どちらも残り続けない（Task 1）
2. ほぼ同時に届いた同じ PR の 2 つの依頼: 待ちに幽霊が残らない（Task 1）
3. `.review/progress` が空・`5`・長い文章・symlink: 無視してレビューは最後まで進む（Task 3）
4. 画面を開いたまま bot を止める・画面の側が切れる: 停止もジョブも待たされない（Task 2）
5. Claude が落ちて agy に切り替わる: やり直しの回数と AI の名前が前のまま残らない（Task 4）

## File Structure

- Create `internal/status/status.go`: 型と `Board`（`Submit`・`Update`・`Snapshot`）
- Create `internal/runner/usage.go`: `stream-json` の出力からトークンを数える
- Create `internal/status/http.go`: `Board.Register`（JSON と SSE）
- Modify `internal/webhook/forgejo.go`: 送信者・きっかけ・題名・URL と `Event.Job`
- Modify `internal/pipeline/pipeline.go`, `internal/runner/orca.go`, `internal/runner/runner.go`: レビューの段階と観点
- Modify `internal/fix/pipeline.go`, `internal/fix/orca.go`: 修正の段階と指摘
- Modify `cmd/reviewbot/main.go`, `cmd/fixbot/main.go`, `README.md`: つなぎ込みと説明

---

### Task 1: Board

**Files:**
- Create: `internal/status/status.go`
- Test: `internal/status/status_test.go`

**Interfaces:**
- Consumes: `queue.Queue.Submit(key string, job queue.Job)`
- Produces:

```go
const (
	TriggerOpened           = "opened"
	TriggerReviewRequested  = "review_requested"
	TriggerChangesRequested = "changes_requested"
	TriggerAssigned         = "assigned"

	StagePrepare = "prepare"
	StageAI      = "ai"
	StageCheck   = "check"
	StagePush    = "push"
	StageReply   = "reply"
	StagePost    = "post"

	ResultApproved         = "approved"
	ResultChangesRequested = "changes_requested"
	ResultPushed           = "pushed"
	ResultNotPushed        = "not_pushed"
	ResultFailed           = "failed"
	ResultCanceled         = "canceled"
)

type Trigger struct {
	Kind      string `json:"kind"`
	By        string `json:"by"`
	Round     int    `json:"round,omitempty"`     // reviewer bot の変更要求で自動に直すときの、今が何回目か
	MaxRounds int    `json:"maxRounds,omitempty"`
}

type Finding struct {
	Path   string `json:"path,omitempty"` // 空ならレビュー本文
	Line   int    `json:"line,omitempty"`
	Author string `json:"author"`
	Text   string `json:"text"`
}

type Result struct {
	Kind     string `json:"kind"`
	Comments int    `json:"comments,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Text     string `json:"text,omitempty"`
}

type Job struct {
	Repo       string    `json:"repo"` // owner/name
	Number     int64     `json:"number"`
	Title      string    `json:"title"`
	URL        string    `json:"url"`
	Trigger    Trigger   `json:"trigger"`
	QueuedAt   time.Time `json:"queuedAt"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
	Stage      string    `json:"stage,omitempty"`
	Retry      int       `json:"retry,omitempty"`      // 0 は最初の 1 回
	MaxRetries int       `json:"maxRetries,omitempty"`
	Viewpoint  int       `json:"viewpoint,omitempty"`  // 1〜4。0 は不明
	Agent      string    `json:"agent,omitempty"`      // "claude" / "agy"（修正だけ）
	HasCheck   bool      `json:"hasCheck,omitempty"`
	Findings   []Finding `json:"findings,omitempty"`
	Result     *Result   `json:"result,omitempty"`
}

type Snapshot struct {
	Bot     string    `json:"bot"`
	Workers int       `json:"workers"`
	Now     time.Time `json:"now"`
	Running []Job     `json:"running"` // 始まった順
	Waiting []Job     `json:"waiting"` // 走る順
	Recent  []Job     `json:"recent"`  // 新しい順
}

func New(bot string, workers int) *Board
func (b *Board) Submit(q *queue.Queue, key string, job Job, run func(ctx context.Context))
func (b *Board) Snapshot() (Snapshot, <-chan struct{}) // channel は次の変化で閉じる
func Update(ctx context.Context, f func(*Job))         // Board を通らない ctx では何もしない
func Clip(s string, n int) string                      // 前後の空白を除いた 1 行目を n 文字（rune）まで。切ったら末尾に「…」
```

決めごと:

- `Submit` は専用の mutex を持ったまま「待ちへの記録」と `q.Submit` を続けて行う（Review Focus 2。分かれると、queue が捨てた方が待ちに残る）
- 待ちは同じ `Repo`+`Number` があれば同じ位置で置き換える。始まったジョブは、**自分自身の記録**（ポインタ）が待ちにあるときだけ取り除く
- 始まるときに `StartedAt` と `Stage = StagePrepare` を入れる。終わったとき `Result == nil` なら最近の結果に載せない（再送や対象外で何もしなかったもの）
- `Update` は変更の前後が同じなら通知しない。`Snapshot` の 3 つの一覧は空でも `[]`（`null` にしない）。返した値を後の `Update` が書き換えないよう、Job は値でコピーする（`Findings` は差し替えるだけで中身を書き換えない）

- [ ] **Step 1: 設計書と計画を commit する**

```bash
git add docs && git commit -m "docs: 状態を返す API の設計と計画"
```

- [ ] **Step 2: 失敗するテストを書く**（`queue.New()` を本物のまま使い、ジョブは channel で止める。待ち合わせは `Snapshot` の channel を使う `waitUntil(t, b, func(Snapshot) bool)` を作る）

- `TestBoardLifecycle`: Workers 1 で A、B を Submit。Running=[A]（Stage `prepare`、StartedAt あり）、Waiting=[B]。A の中で `Update` して Stage=`ai` と Result=`approved` を入れて終える → Recent[0] が A（FinishedAt あり）、Running=[B]
- `TestBoardReplacesWaiting`: 実行中 X、待ち A・B のところに A を別の Title で Submit → Waiting は [A(新), B]
- `TestBoardSupersedesRunning`: 実行中 A（ctx が切れたら Result=`canceled` を入れて終わる）に A を Submit → Recent=[A canceled]、Running=[A(新)]、Waiting=[]
- `TestBoardConcurrentSubmit`: 同じ PR を 50 個の goroutine から Submit（`run` はすぐ終わる）→ 最後は Running と Waiting が空
- `TestBoardIgnoresJobWithoutResult`: Result を入れずに終わる → Recent は空
- `TestBoardKeepsLatest50`: 60 件終える → `len(Recent) == 50`、先頭が最後に終わったもの
- `TestUpdateWithoutBoard`: `Update(context.Background(), …)` が落ちず、関数も呼ばれない
- `TestUpdateSkipsNoChange`: 同じ値の `Update` では `Snapshot` の channel が閉じない
- `TestClip`: `Clip(" あいう\nえ", 2) == "あい…"`、`Clip("あい\nえ", 2) == "あい"`

- [ ] **Step 3: 落ちることを確かめる** — `mise exec go -- go test ./internal/status` → コンパイルエラー
- [ ] **Step 4: `status.go` を書く**
- [ ] **Step 5: 通ることを確かめる** — `mise exec go -- go test -race -count=5 ./internal/status` → PASS
- [ ] **Step 6: Commit** — `feat: 実行中・待ち・最近の結果を持つ status.Board を足す`

### Task 2: JSON と SSE

**Files:**
- Create: `internal/status/http.go`
- Test: `internal/status/http_test.go`

**Interfaces:**
- Consumes: `Board.Snapshot`
- Produces: `func (b *Board) Register(mux *http.ServeMux)` — `GET /status` と `GET /status/events` を足す

決めごと:

- どちらも `Cache-Control: no-store`。CORS のヘッダは付けない（ほかのサイトから読ませない）
- SSE は `data: <Snapshot の JSON 1 行>\n\n`。つないだ直後に 1 回、その後は変化のたび。15 秒変化がなければ `: ping\n\n`（間隔は非公開のパッケージ変数にして、テストで縮める）
- 書くたびに `http.ResponseController` で書き込み期限を 30 秒先に延ばして Flush する（サーバーの `WriteTimeout` で切られず、固まった相手は切れる）。書けなければ終わる
- `r.Context()` が切れたら終わる（main で `BaseContext` を停止の ctx にする。Task 6）

- [ ] **Step 1: 失敗するテストを書く**

- `TestStatusJSON`: `Content-Type: application/json`、本文が `"running":[]`・`"waiting":[]`・`"recent":[]` を含む
- `TestEvents`: `httptest.NewUnstartedServer` の `Config.WriteTimeout = 100ms` で起動。つないだ直後に 1 件届く。**300ms 待ってから** Title が `"<b>a\nb</b>"` のジョブを Submit → 次の `data:` 行 1 本を JSON として読めて、Title が元の文字列と同じ
- `TestEventsPing`: 間隔を 10ms にすると `: ping` が届く
- `TestEventsStopsWithServer`: `BaseContext` に cancel できる ctx を入れ、つないだまま cancel → `Config.Shutdown` が 1 秒以内に nil を返す
- `TestEventsSlowClientDoesNotBlockJobs`: つないだまま読まないクライアントがいても、100 件の Submit が全部終わる

- [ ] **Step 2: 落ちることを確かめる** — `mise exec go -- go test ./internal/status`
- [ ] **Step 3: `http.go` を書く**
- [ ] **Step 4: 通ることを確かめる** — `mise exec go -- go test -race ./internal/status` → PASS
- [ ] **Step 5: Commit** — `feat: 状態を JSON と SSE で返す`

### Task 3: レビューのトリガー・段階・観点

**Files:**
- Modify: `internal/webhook/forgejo.go`（`Event`・`forgejoPayload`・`ParseForgejo`・`ParseForgejoFix`・`openPR`）
- Modify: `internal/pipeline/pipeline.go`（`Handle`・`run`）
- Modify: `internal/runner/orca.go`（`Review`・`Wait`）、`internal/runner/runner.go`（`Input`）
- Test: `internal/webhook/forgejo_test.go`, `internal/webhook/assign_test.go`, `internal/pipeline/pipeline_test.go`, `internal/runner/runner_test.go`

**Interfaces:**
- Consumes: Task 1 の型、`status.Update`、`status.Clip`
- Produces: `webhook.Event` に `Sender`, `Trigger`（`status.Trigger*` の値）, `Title`, `URL string` を足す。`func (e Event) Job() status.Job`（`Repo` は `Owner/Repo`）。`runner.ProgressFile = ".review/progress"`

決めごと:

- payload から `pull_request.title`・`pull_request.html_url`・`sender.login` を読む。どれかが空でもイベントは受け付ける（表示のためだけの値）。`RequestedBy` と既存の判定は変えない
- `pipeline.run` の各周の先頭で `Stage=prepare, Viewpoint=0`、2 周目からは `Retry` を 1 ずつ増やす（head が動いたときも、#46 の壊れた結果のやり直しも数える。`attempt` は壊れた結果のとき戻されるので使わない。上限が 2 種類あるので `MaxRetries` は入れない）。`PostReview` の直前で `StagePost`
- 結果: 投稿できたら、投稿した `review.Event` に合わせて `approved` か `changes_requested`（Comments は `len(result.Comments)`）。`Handle` でキャンセルは `canceled`、その他のエラーは `failed`（Text は `Clip(err.Error(), 500)`）。skip では Result を入れない
- `Orca.Review` は `Launch` が成功したら `StageAI`
- `Wait` は周回ごとに `filepath.Join(filepath.Dir(exitPath), "progress")` を `readRegular` で読み、前後の空白を除いて `1`〜`4` のどれかなら `Viewpoint` に入れる。読めない・それ以外は無視する
- `Input` の「レビューの観点」の 4 項目の直後に、次の文をそのまま足す:

> 観点を見始めるときに、その番号（1〜4）だけを .review/progress に書く（例: echo 2 > .review/progress）。進み具合を画面に出すためのもので、書けなくてもレビューは続ける。サブエージェントで並行して見るときは書かない。

- [ ] **Step 1: 失敗するテストを書く**

- webhook: `opened`・`review_requested`・`assigned`・`pull_request_rejected` の 4 つで、`Trigger` がそれぞれ `opened`・`review_requested`・`assigned`・`changes_requested`、`Sender`・`Title`・`URL` が payload の値。`Event.Job()` の `Repo == "kaji-dev/kakebo"`, `Number == 12`。sender・title がない既存の payload でも今までどおり通る
- pipeline（`status.Board` と `queue` を通して `Handle` を走らせる）: 承認 → Recent[0].Result.Kind `approved`。指摘 2 件 → `changes_requested`, Comments 2。runner のエラー → `failed` で Text にエラー文。キャンセル → `canceled`。draft → Recent は空。head が動いたときは、2 周目の fakeRunner の中で見た `Retry == 1`。`ErrBadResult` のあとも `Retry == 1`
- runner `TestOrcaReviewReportsViewpoint`: `onLaunch` が progress に `2\n` を書き、Board の `Viewpoint == 2`・`Stage == "ai"` になるのを待ってから結果を書く → レビューは成功
- runner `TestOrcaReviewIgnoresBadProgress`: 空、`5`、1MB の文字列、外のファイル（中身 `3`）への symlink のそれぞれで `Viewpoint == 0` のまま、レビューは成功
- runner `TestInput` に `.review/progress` を含むことを足す

- [ ] **Step 2: 落ちることを確かめる** — `mise exec go -- go test ./internal/webhook ./internal/pipeline ./internal/runner`
- [ ] **Step 3: 実装する**
- [ ] **Step 4: 通ることを確かめる** — `mise exec go -- go test -race ./...` → PASS
- [ ] **Step 5: Commit** — `feat: レビューのトリガー・段階・観点を記録する`

### Task 4: 修正の段階と指摘

**Files:**
- Modify: `internal/fix/pipeline.go`（`Handle`・`run`・`reply`・`failed`）
- Modify: `internal/fix/orca.go`（`OrcaAgent.Fix`）
- Test: `internal/fix/pipeline_test.go`, Create: `internal/fix/orca_test.go`

**Interfaces:**
- Consumes: Task 1 の型、`status.Update`、`status.Clip`
- Produces: `func findings(pending []forge.PastReview) []status.Finding`（非公開）

決めごと:

- `findings`: レビューごとに、本文が空でなければ `{Author, Text}`、行コメントは `path:line` ごとに**最初の 1 件**（後の返信は載せない）。Text は `Clip(body, 200)`。並びは `pending` の順
- `byBot` で回数を数えられたら `Trigger.Round = n+1, MaxRounds = maxAutoRounds`。上限に達して直さないときは入れない
- 「fix started」のところで `Findings` と `HasCheck = len(check) > 0`
- `OrcaAgent.Fix` の先頭で `Stage=prepare, Agent="claude"|"agy", Retry=0, MaxRetries=0`（agy への切り替えもここを通るので、前の回数が残らない）。最初の `launch` が成功したら `StageAI`、`runCheck` の直前で `StageCheck`、直させ直すときは `StageAI, Retry=retry+1, MaxRetries=maxCheckRetries`
- `Pusher.Push` の直前で `StagePush`、`reply` の先頭と、`Handle` の `CreateComment` の直前で `StageReply`
- 結果: push できたら `pushed`（Commit）。`failed()` は ctx が切れていれば `canceled`、そうでなければ `failed`（Text は `Clip(what+": "+err.Error(), 500)`）。PR を取れなかったときも `failed`。どれも入っていなければ `Handle` が `not_pushed`（Text はコメントの 1 行目を `Clip(…, 500)`）。担当でないときの skip では入れない

- [ ] **Step 1: 失敗するテストを書く**

- pipeline（Board と queue を通す）: push → `pushed` と Commit。指摘なし → `not_pushed` で Text が `直す指摘がありません` で始まる。agent のエラー → `failed`。キャンセル → `canceled`。担当でない → Recent は空
- pipeline: reviewer の変更要求で、目印付きコメントが 1 つある → fakeAgent の中で見た `Trigger.Round == 2, MaxRounds == 3`。人の変更要求 → どちらも 0
- `TestFindings`: 本文 1 つ、同じ path:line のコメント 2 つ（指摘と返信）、別の行 1 つ → 3 件。2 件目の Text は指摘の 1 行目
- `orca_test.go` `TestOrcaAgentStages`: `newRepo` のリポジトリと、`orca`・`claude` の代わりのシェルスクリプトで `OrcaAgent.Fix` を本当に走らせる。`orca` 役は `repo show`・`worktree create`（本当に `git worktree add` する）・`terminal create`（`--command` をバックグラウンドの `sh -c` で、worktree の中で走らせる）・`worktree rm` に答える。`claude` 役は `a.go` を書き換えて `.fix/result.json` を書く。remote に `refs/pull/1/head` を作り、`Orca.Poll = 10ms`。確認コマンドは「目印のファイルができるまで待ち、1 回目だけ失敗する」もの。`check`（Retry 0）→ `ai`/`check`（Retry 1, MaxRetries 2）と移り、`Agent == "claude"`、commit ができること
- `TestFallbackResetsStage`: 同じ仕掛けで、`claude` 役の 1 人目が確認に落ちたあと結果を書かずに終わる → fallback（`Claude == ""` の `OrcaAgent` の代わりに、`Claude` を別スクリプトにした `OrcaAgent`）に入ったとき `Retry == 0`

- [ ] **Step 2: 落ちることを確かめる** — `mise exec go -- go test ./internal/fix`
- [ ] **Step 3: 実装する**
- [ ] **Step 4: 通ることを確かめる** — `mise exec go -- go test -race -count=3 ./internal/fix` → PASS
- [ ] **Step 5: Commit** — `feat: 修正の段階と直している指摘を記録する`

### Task 5: 使用トークン

**Files:**
- Create: `internal/runner/usage.go`, Test: `internal/runner/usage_test.go`
- Modify: `internal/status/status.go`, `internal/runner/agy.go`（`agyCommand`・`WithExitFile`）, `internal/runner/orca.go`（`Wait`）, `internal/fix/orca.go`（`claudeCommand`）, `internal/pipeline/pipeline.go`・`internal/fix/pipeline.go`（ログ）
- Test: `internal/runner/runner_test.go`, `internal/fix/fix_test.go`, `internal/fix/orca_test.go`

**Interfaces:**
- Consumes: `status.Update`
- Produces:

```go
// status
type Usage struct {
	Input     int64 `json:"input"`     // キャッシュから読んだ分を除く。キャッシュに書いた分は含む
	CacheRead int64 `json:"cacheRead"`
	Output    int64 `json:"output"`    // 思考の分を含む
}
// Job に Usage *Usage `json:"usage,omitempty"` を足す（nil は不明）
func UsageOf(ctx context.Context) *Usage // ログ用。Board を通らない ctx では nil

// runner
const UsageFile = "usage.jsonl" // 終了コードのファイルと同じディレクトリ
func parseUsage(r io.Reader) (u status.Usage, finished int) // finished は result 行の数
```

決めごと:

- `agyCommand` に `--output-format stream-json`、`claudeCommand` に `--output-format stream-json --verbose` を足す
- `WithExitFile` は今のコマンド列の全体を `{ …; } | tee -a <exitFile と同じディレクトリの usage.jsonl>` で包む（stderr は端末にだけ出す）。終了コードは `{ }` の中で書くので、パイプにしても AI 自身のコードのまま。`-a` なので直させ直しの分は後ろに足される
- `parseUsage` は 1 行ずつ JSON として読み、読めない行は飛ばす。合計 = すべての `result` 行の合計 + 最後の `result` より後の途中の行の合計
  - agy: 途中は `.event=="step_update"` の `.step_update.usage`、最後は `.event=="result"` の `.result.usage`。`input_tokens`→Input、`cache_read_tokens`→CacheRead、`output_tokens`→Output（思考の分は含まれている）
  - Claude Code: 途中は `.type=="assistant"` の `.message.usage`（同じ `.message.id` が続いたら最後の 1 つだけ数える）で、`input_tokens + cache_creation_input_tokens`→Input。最後は `.type=="result"` の `.modelUsage` の全モデルの合計で、`inputTokens + cacheCreationInputTokens`→Input
  - 1 行が長いことがある（読んだファイルの中身が入る）ので `bufio.Scanner` の既定の上限に頼らない
- `Wait` は、始まったときの `Job.Usage` を土台にして「土台 + このファイルの合計」を周回ごとに入れる。土台は最初の `launch` のときだけ取り直す（直させ直しは同じファイルに足されるので、二重に数えない。agy への切り替えは別のワークスペースなので土台になる）
- `Wait` は結果を読めたあと、終了コードが書かれるまで最大 `Orca.ExitGrace`（既定 30 秒）待ち、`Usage` を入れ直してから返る。ctx が切れたら待たずに、読めた結果を返す。`newTestOrca` は `ExitGrace = 10ms`
- ログ: `review posted` と `fix finished` に `tokens_in`・`tokens_cached`・`tokens_out`（不明なら書かない）

- [ ] **Step 1: 失敗するテストを書く**

- `TestParseUsageAgy`: 手順の行 `13066/0/109` と `2336/10870/35`（Input/CacheRead/Output）だけ → `{15402, 10870, 144}`, finished 0。`result` 行（`15402/10870/144`）を足しても同じ値で finished 1
- `TestParseUsageClaude`: assistant 2 行（`2+616/5640/17` と `2+83/6256/4`）だけ → `{703, 11896, 21}`。`modelUsage` に 2 モデルある `result` を足すと、2 モデルの合計に置き換わる
- `TestParseUsageRetry`: `result` 2 つと、その後の途中の 1 行 → 3 つの合計
- `TestParseUsageBroken`: 空、JSON でない行、途中で切れた最後の行、2MB の行が混ざっても、読める行だけを数える
- `TestWithExitFileKeepsExitCode`: `sh -c` で `WithExitFile("echo out; exit_with() { return 3; }; exit_with", …)` を走らせる → exit ファイルは `3`、`usage.jsonl` は `out`
- runner: `onLaunch` が途中の行を書く → Board の `Usage` に出る → 結果を書き、その後に `result` 行と終了コードを書く → 返ったあとの `Usage` は `result` の値。終了コードが来ない → `ExitGrace` のあと、途中までの値でレビューは成功。usage ファイルがない → `Usage == nil` でレビューは成功
- `orca_test.go`: 直させ直しと fallback を通したあとの `Usage` が、全部の回の合計（`claude` 役に `result` 行を出させる）
- 既存の `TestAgyCommandQuotes`・`TestClaudeCommand` に新しいオプションを足す

- [ ] **Step 2: 落ちることを確かめる** — `mise exec go -- go test ./internal/runner ./internal/fix`
- [ ] **Step 3: 実装する**
- [ ] **Step 4: 通ることを確かめる** — `mise exec go -- go test -race -count=3 ./...` → PASS
- [ ] **Step 5: 起動オプションを変えたので、制限が効いたままかを実物で確かめる** — `mise exec go -- go test -tags live -run Live -v ./internal/runner ./internal/fix` → PASS（agy と claude を実際に動かす）
- [ ] **Step 6: Commit** — `feat: 使用トークンを記録する`

### Task 6: つなぎ込みと説明

**Files:**
- Modify: `cmd/reviewbot/main.go`, `cmd/fixbot/main.go`, `README.md`

**Interfaces:**
- Consumes: `status.New`, `Board.Submit`, `Board.Register`, `Event.Job`

- [ ] **Step 1: 両方の main を変える** — `status.New("reviewbot", cfg.Workers)`・`status.New("fixbot", 1)`。`Enqueue` は `board.Submit(q, ev.Ref.Key(), ev.Job(), func(ctx context.Context) { pl.Handle(ctx, ev) })`。`board.Register(mux)`。`http.Server` に `BaseContext: func(net.Listener) context.Context { return ctx }`（停止で SSE を終わらせる。webhook の受け付けは `r.Context()` を使っていないので影響しない）
- [ ] **Step 2: README に「状態の API」を足す** — 2 つのパス、JSON の例 1 つ（実行中・待ち・最近の結果が 1 件ずつ）、種類の値の一覧、`omitempty` で出ない項目があること、`viewpoint` は自己申告であること、`usage` は実行中は途中の数であること、再起動で消えること。あわせて Caddy の設定:

```caddy
@bots host bots.kaji.fyi
handle @bots {
    @reviewbotStatus path /api/reviewbot/status /api/reviewbot/status/events
    handle @reviewbotStatus {
        uri strip_prefix /api/reviewbot
        reverse_proxy 192.168.0.203:8080
    }
    @fixbotStatus path /api/fixbot/status /api/fixbot/status/events
    handle @fixbotStatus {
        uri strip_prefix /api/fixbot
        reverse_proxy 192.168.0.203:8081
    }
    respond 404
}
```

ログインがないので家のネットワークの外に出さないこと、`reviewbot.kaji.fyi` と `fixbot.kaji.fyi` は `/webhook/` だけのままにすることを書く。Caddy は `Content-Type: text/event-stream` をためずに流すので、追加の設定は要らない（2026-12-20 に公式ドキュメントで確認済み）
- [ ] **Step 3: 手元で動かして確かめる** — 偽のトークンと空いているポート（`REVIEWBOT_LISTEN=127.0.0.1:18080`、`FIXBOT_LISTEN=127.0.0.1:18081`、`REVIEWBOT_FORGEJO_URL`・`FIXBOT_FORGEJO_URL` は `http://127.0.0.1:1`）で両方を起動。`curl -sN …/status/events` をつないだまま、署名付きの webhook を送る → `failed` の結果が届く。つないだまま SIGTERM → 数秒で終わる。常駐中の 8080・8081 には触らない
- [ ] **Step 4: 全体の確認** — `mise exec go -- go vet ./... && mise exec go -- go test -race ./... && git diff origin/main -- go.mod`（差分なし）
- [ ] **Step 5: Commit** — `feat: reviewbot と fixbot に状態の API を足す`

### Task 7: 実機での確認（ユーザーの OK をもらってから）

- [ ] **Step 1:** ブランチを push して PR を作る（`--repo kaji-dev/agentsbot`）
- [ ] **Step 2:** `/status` に当たるものがまだないので、両方のログで実行中のものがないことを見てから、今のバイナリを `.bak-pre<PR番号>` に残して入れ替え・再起動する
- [ ] **Step 3:** テスト PR でレビュー → 変更要求 → 修正 → 再レビューを 1 往復。`curl -sN http://127.0.0.1:8080/status/events` と `:8081` の記録を残し、トリガー・段階・指摘・結果がログと合うこと、`viewpoint` が 1〜4 と進むこと、`usage` が増えて最後に確定すること、結果ができてから AI が終わるまでの秒数、レビューの時間が今まで（1〜2 分半）から大きく延びないことを見る。`.review/usage.jsonl` で、観点を書き出す手順に使ったトークンも測り、レビュー全体に対して多ければ報告して、書き出しをやめるか相談する
- [ ] **Step 4:** テスト PR とブランチを片付け、結果を報告する。だめなら `.bak-pre<PR番号>` に戻す
