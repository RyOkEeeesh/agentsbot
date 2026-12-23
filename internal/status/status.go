// Package status は bot が今なにをしているか（実行中・待ち・最近の結果）を持ち、画面のために返す。
//
// 種類は決まった文字列で返し、日本語の文言は画面側が持つ。メモリだけなので、再起動すると消える。
package status

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/queue"
)

// maxRecent は最近の結果を残す件数。
const maxRecent = 50

// Trigger.Kind の値。
const (
	TriggerOpened           = "opened"            // PR を作った
	TriggerReviewRequested  = "review_requested"  // レビューを依頼した
	TriggerChangesRequested = "changes_requested" // 変更要求を出した
	TriggerAssigned         = "assigned"          // 担当者に足した
)

// Job.Stage の値。
const (
	StagePrepare = "prepare" // PR の取得とワークスペースの作成
	StageAI      = "ai"
	StageCheck   = "check" // push 前の確認コマンド
	StagePush    = "push"
	StageReply   = "reply" // スレッドへの返信と PR へのコメント
	StagePost    = "post"  // レビューの投稿
)

// Result.Kind の値。
const (
	ResultApproved         = "approved"
	ResultChangesRequested = "changes_requested"
	ResultPushed           = "pushed"
	ResultNotPushed        = "not_pushed"
	ResultFailed           = "failed"
	ResultCanceled         = "canceled"
)

// Trigger は処理が始まったきっかけ。By は webhook を起こした人のログイン名。
type Trigger struct {
	Kind string `json:"kind"`
	By   string `json:"by"`
	// Round は、reviewer bot の変更要求で自動に直すときの、今が何回目か。
	Round     int `json:"round,omitempty"`
	MaxRounds int `json:"maxRounds,omitempty"`
}

// Finding は直している指摘。Path が空ならレビューの本文。
type Finding struct {
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Author string `json:"author"`
	Text   string `json:"text"`
}

type Result struct {
	Kind     string `json:"kind"`
	Comments int    `json:"comments,omitempty"` // 指摘の件数（新しいものと、直っていない前の指摘）
	Commit   string `json:"commit,omitempty"`   // push した commit
	Text     string `json:"text,omitempty"`     // エラーか、push しなかった理由
}

// Usage は AI が使ったトークンの数。
type Usage struct {
	Input     int64 `json:"input"` // キャッシュから読んだ分を除く。キャッシュに書いた分は含む
	CacheRead int64 `json:"cacheRead"`
	Output    int64 `json:"output"` // 思考の分を含む
}

// Job は 1 件のレビューか修正。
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
	Retry      int       `json:"retry,omitempty"` // やり直しの回数。0 は最初の 1 回
	MaxRetries int       `json:"maxRetries,omitempty"`
	Viewpoint  int       `json:"viewpoint,omitempty"` // レビューの観点（1〜4）。AI の自己申告で、0 は不明
	Agent      string    `json:"agent,omitempty"`     // 今動いている AI（"claude" / "agy"）
	HasCheck   bool      `json:"hasCheck,omitempty"`  // push 前の確認コマンドがある
	Findings   []Finding `json:"findings,omitempty"`
	Usage      *Usage    `json:"usage,omitempty"` // 実行中は途中までの数。nil は不明
	Result     *Result   `json:"result,omitempty"`
	key        string    // queue に登録したキー。待ちの置き換えに使う
}

// Snapshot はある時点の状態。一覧は空でも null にしない。
type Snapshot struct {
	Bot     string    `json:"bot"`
	Workers int       `json:"workers"`
	Now     time.Time `json:"now"`
	Running []Job     `json:"running"` // 始まった順
	Waiting []Job     `json:"waiting"` // 走る順
	Recent  []Job     `json:"recent"`  // 新しい順
}

// Board は bot 1 つの状態を持つ。
type Board struct {
	bot     string
	workers int

	// submitMu は待ちへの記録と queue への登録を 1 つにまとめる。分かれると、同じ PR の依頼が同時に届いたとき、
	// queue が捨てた方が待ちに残り続ける。
	submitMu sync.Mutex

	mu      sync.Mutex
	running []*Job
	waiting []*Job
	recent  []Job
	changed chan struct{} // 次の変化で閉じる
}

func New(bot string, workers int) *Board {
	return &Board{bot: bot, workers: workers, changed: make(chan struct{})}
}

// Submit は job を待ちに載せ、run を q に登録する。run に渡す ctx で Update が使える。
// run が Result を入れずに終わったもの（再送や対象外で何もしなかったもの）は、最近の結果に残さない。
func (b *Board) Submit(q *queue.Queue, key string, job Job, run func(ctx context.Context)) {
	j := &job
	j.QueuedAt = time.Now()
	j.key = key

	b.submitMu.Lock()
	defer b.submitMu.Unlock()
	b.mu.Lock()
	// queue と同じく、同じキーの待ちは元の位置で置き換える
	if i := slices.IndexFunc(b.waiting, func(w *Job) bool { return w.key == key }); i >= 0 {
		b.waiting[i] = j
	} else {
		b.waiting = append(b.waiting, j)
	}
	b.notifyLocked()
	b.mu.Unlock()

	q.Submit(key, func(ctx context.Context) {
		b.start(j)
		defer b.finish(j)
		run(context.WithValue(ctx, ctxKey{}, entry{b, j}))
	})
}

func (b *Board) start(j *Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// 自分の記録だけを外す。もう新しい依頼に置き換わっていれば、待っているのはそちら
	b.waiting = slices.DeleteFunc(b.waiting, func(w *Job) bool { return w == j })
	j.StartedAt = time.Now()
	j.Stage = StagePrepare
	b.running = append(b.running, j)
	b.notifyLocked()
}

func (b *Board) finish(j *Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running = slices.DeleteFunc(b.running, func(r *Job) bool { return r == j })
	if j.Result != nil {
		j.FinishedAt = time.Now()
		b.recent = slices.Insert(b.recent, 0, *j)
		b.recent = b.recent[:min(len(b.recent), maxRecent)]
	}
	b.notifyLocked()
}

func (b *Board) notifyLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// Snapshot は今の状態と、次に変わったとき閉じる channel を返す。
func (b *Board) Snapshot() (Snapshot, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Snapshot{
		Bot: b.bot, Workers: b.workers, Now: time.Now(),
		Running: values(b.running), Waiting: values(b.waiting), Recent: append([]Job{}, b.recent...),
	}, b.changed
}

func values(jobs []*Job) []Job {
	out := make([]Job, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, *j)
	}
	return out
}

type ctxKey struct{}

type entry struct {
	board *Board
	job   *Job
}

// Update は ctx のジョブの記録を書き換える。Board を通らない ctx（テストなど）では何もしない。
// Findings や Result は中身を書き換えず、新しい値に差し替える（Snapshot が返したものと共有しているため）。
func Update(ctx context.Context, f func(*Job)) {
	e, ok := ctx.Value(ctxKey{}).(entry)
	if !ok {
		return
	}
	e.board.mu.Lock()
	defer e.board.mu.Unlock()
	before := *e.job
	f(e.job)
	if !reflect.DeepEqual(before, *e.job) {
		e.board.notifyLocked()
	}
}

// UsageSetter は AI の起動 1 回分のトークン数を入れる関数を返す。呼ぶたびに値を置き換え、それより前の起動の分に足す。
func UsageSetter(ctx context.Context) func(Usage) {
	var base Usage
	Update(ctx, func(j *Job) {
		if j.Usage != nil {
			base = *j.Usage
		}
	})
	return func(u Usage) {
		u = Usage{Input: base.Input + u.Input, CacheRead: base.CacheRead + u.CacheRead, Output: base.Output + u.Output}
		Update(ctx, func(j *Job) { j.Usage = &u })
	}
}

// UsageAttr はログに書くトークン数。不明なら空で、ログには何も出ない。
func UsageAttr(ctx context.Context) slog.Attr {
	var a slog.Attr
	Update(ctx, func(j *Job) {
		if u := j.Usage; u != nil {
			a = slog.Group("tokens", "in", u.Input, "cached", u.CacheRead, "out", u.Output)
		}
	})
	return a
}

// Clip は前後の空白を除いた s の 1 行目を n 文字までにする。
func Clip(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
