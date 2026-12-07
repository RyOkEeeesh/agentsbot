// Package pipeline は 1 件のレビュー依頼を「PR 取得 → diff 取得 → 前処理 → レビュー → 投稿」の順に処理する。
//
// 今は最小版で、エージェントは呼ばずに固定文のレビューを投稿する（手順 4 で runner に置き換える）。
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/prep"
	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/webhook"
)

// maxAttempts は、処理の途中で head が動いたときにやり直す回数の上限。
const maxAttempts = 3

// ErrHeadMoved は何度やり直しても head が落ち着かなかったときに返す。
var ErrHeadMoved = errors.New("head moved during review")

// maxRememberedDeliveries は、重複排除のために覚えておく配信 ID の数。
const maxRememberedDeliveries = 1000

type Pipeline struct {
	Forge forge.Client
	Log   *slog.Logger
	Prep  prep.Options // 除外パターンとサイズ上限

	// done は投稿まで終えた配信 ID（X-Forgejo-Delivery）。同じ配信の再送だけを弾く。
	// 人が再依頼したときは配信 ID が変わるので、head が同じでもレビューし直す。
	// 手順 5 で SQLite に移す。
	mu        sync.Mutex
	done      map[string]bool
	doneOrder []string
}

func New(fc forge.Client, log *slog.Logger, opts prep.Options) *Pipeline {
	return &Pipeline{Forge: fc, Log: log, Prep: opts, done: map[string]bool{}}
}

// Handle は queue から呼ばれる。ctx は同じ PR に新しい依頼が来るとキャンセルされる。
func (p *Pipeline) Handle(ctx context.Context, ev webhook.Event) {
	log := p.Log.With("pr", ev.Ref, "delivery", ev.Delivery)
	if p.isDone(ev.Delivery) {
		log.Info("skip: delivery already handled")
		return
	}
	err := p.run(ctx, ev.Ref, log)
	switch {
	case err == nil:
		p.markDone(ev.Delivery)
	case errors.Is(err, context.Canceled):
		log.Info("review canceled (superseded or shutting down)")
	default:
		log.Error("review failed", "err", err)
	}
}

func (p *Pipeline) run(ctx context.Context, ref forge.PRRef, log *slog.Logger) error {
	for attempt := 1; ; attempt++ {
		pr, err := p.Forge.GetPullRequest(ctx, ref)
		if err != nil {
			return fmt.Errorf("get pull request: %w", err)
		}
		if pr.State != "open" || pr.Draft {
			log.Info("skip: pull request is not open or is draft", "state", pr.State, "draft", pr.Draft)
			return nil
		}
		diff, err := p.Forge.GetDiff(ctx, ref)
		if err != nil {
			return fmt.Errorf("get diff: %w", err)
		}
		files, err := prep.Parse(diff)
		if err != nil {
			return fmt.Errorf("parse diff: %w", err)
		}

		opts, err := p.prepOptions(ctx, ref, pr.BaseSHA)
		if err != nil {
			return err
		}
		prepared := prep.Prepare(files, opts)
		prepared.Deps = p.depsSummary(ctx, ref, pr, files, prepared.Skipped, log)
		log.Debug("diff prepared", "files", len(prepared.Files), "skipped", len(prepared.Skipped), "bytes", len(prepared.Text))

		review := fixedReview(pr, prepared, len(diff))

		// diff の取得中に push されていたら、古い head へのレビューになるのでやり直す。
		latest, err := p.Forge.GetPullRequest(ctx, ref)
		if err != nil {
			return fmt.Errorf("recheck pull request: %w", err)
		}
		if latest.HeadSHA != pr.HeadSHA {
			if attempt >= maxAttempts {
				return ErrHeadMoved
			}
			log.Info("head moved, retrying", "from", pr.HeadSHA, "to", latest.HeadSHA)
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := p.Forge.PostReview(ctx, ref, review); err != nil {
			return fmt.Errorf("post review: %w", err)
		}
		log.Info("review posted", "head", pr.HeadSHA, "files", len(prepared.Files), "skipped", len(prepared.Skipped), "comments", len(review.Comments))
		return nil
	}
}

// prepOptions は bot 全体の設定に、リポジトリの除外ファイルのパターンを足す。
// 除外ファイルは base 側から読む。PR の中で除外ファイルを書き換えて、自分の変更を外せないようにするため。
func (p *Pipeline) prepOptions(ctx context.Context, ref forge.PRRef, baseSHA string) (prep.Options, error) {
	opts := p.Prep
	data, err := p.Forge.GetFile(ctx, ref, baseSHA, prep.IgnoreFile)
	if errors.Is(err, forge.ErrNotFound) {
		return opts, nil
	}
	if err != nil {
		return opts, fmt.Errorf("get %s: %w", prep.IgnoreFile, err)
	}
	base := opts.Exclude
	if base == nil {
		base = prep.DefaultExclude
	}
	opts.Exclude = append(append([]string{}, base...), prep.ParseIgnore(data)...)
	return opts, nil
}

// depsSummary は除外した lock ファイルについて、依存の変更一覧を作る。
// lock ファイルの差分は大きく読みにくいので、分岐点と head の中身を比べて要約する。
// 要約できなくてもレビューは続ける（一覧に書いて知らせる）。
func (p *Pipeline) depsSummary(ctx context.Context, ref forge.PRRef, pr forge.PullRequest, files []prep.File, skipped []prep.Skipped, log *slog.Logger) string {
	excluded := map[string]bool{}
	for _, s := range skipped {
		if s.Reason == prep.SkipExcluded {
			excluded[s.Path] = true
		}
	}
	base := pr.MergeBase
	if base == "" {
		base = pr.BaseSHA
	}
	var b strings.Builder
	for _, f := range files {
		if !excluded[f.Path()] || !prep.LockSupported(f.Path()) {
			continue
		}
		out, err := p.lockDiff(ctx, ref, f, base, pr.HeadSHA)
		if err != nil {
			if ctx.Err() != nil {
				return b.String()
			}
			log.Warn("summarize lock file", "path", f.Path(), "err", err)
			fmt.Fprintf(&b, "=== %s (依存の変更を要約できませんでした) ===\n\n", f.Path())
			continue
		}
		b.WriteString(out)
	}
	return b.String()
}

func (p *Pipeline) lockDiff(ctx context.Context, ref forge.PRRef, f prep.File, baseSHA, headSHA string) (string, error) {
	load := func(commit, path string) (prep.Lockfile, error) {
		var data []byte
		if path != "" {
			var err error
			data, err = p.Forge.GetFile(ctx, ref, commit, path)
			if err != nil && !errors.Is(err, forge.ErrNotFound) {
				return prep.Lockfile{}, err
			}
		}
		return prep.ParseLock(f.Path(), data)
	}
	before, err := load(baseSHA, f.OldPath)
	if err != nil {
		return "", err
	}
	after, err := load(headSHA, f.NewPath)
	if err != nil {
		return "", err
	}
	return prep.RenderDeps(f.Path(), prep.DiffLock(before, after), prep.DefaultMaxDepLines), nil
}

// Verdict はレビューの判定（手順 4 でエージェントが返す）。
type Verdict string

const (
	VerdictApprove        Verdict = "approve"
	VerdictComment        Verdict = "comment"
	VerdictRequestChanges Verdict = "request_changes"
)

// EventFor は判定を投稿の種類に変える。
// COMMENT だと Forgejo でレビュー依頼が完了扱いにならないので、request_changes 以外は承認にする
// （軽い指摘は行コメントとして付けたまま承認する）。
func EventFor(v Verdict) forge.ReviewEvent {
	if v == VerdictRequestChanges {
		return forge.EventRequestChanges
	}
	return forge.EventApprove
}

// fixedReview は最小版の固定文レビュー。前処理の結果を書き、
// 本文に載せた最初の追加行に、行番号の位置確認用のコメントを 1 件付ける。
func fixedReview(pr forge.PullRequest, prepared prep.Prepared, diffBytes int) forge.Review {
	var b strings.Builder
	fmt.Fprintf(&b, "reviewbot（最小版）: diff を取得しました。\n\n- head: `%s`\n- diff のサイズ: %d バイト\n- レビュー対象: %d ファイル（%d バイト）\n",
		pr.HeadSHA, diffBytes, len(prepared.Files), len(prepared.Text))
	if len(prepared.Skipped) > 0 {
		fmt.Fprintf(&b, "\n本文に載せなかったファイル（%d 件）:\n\n", len(prepared.Skipped))
		for _, s := range prepared.Skipped {
			fmt.Fprintf(&b, "- `%s`: %s\n", s.Path, skipLabel(s))
		}
	}
	if prepared.Deps != "" {
		fmt.Fprintf(&b, "\n依存の変更（lock ファイルの要約）:\n\n```\n%s```\n", prepared.Deps)
	}
	r := forge.Review{CommitID: pr.HeadSHA, Event: EventFor(VerdictComment), Body: b.String()}
	if path, line, ok := prep.FirstAddedLine(prepared.Files); ok {
		r.Comments = append(r.Comments, forge.ReviewComment{
			Path: path,
			Line: line,
			Body: fmt.Sprintf("位置確認用のコメントです。この行は `%s` の新しいファイル側の %d 行目のはずです。", path, line),
		})
	}
	return r
}

func skipLabel(s prep.Skipped) string {
	switch s.Reason {
	case prep.SkipExcluded:
		return fmt.Sprintf("除外パターン `%s`", s.Pattern)
	case prep.SkipBinary:
		return "バイナリ"
	case prep.SkipLimit:
		return "サイズかファイル数の上限"
	}
	return string(s.Reason)
}

func (p *Pipeline) isDone(delivery string) bool {
	if delivery == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done[delivery]
}

func (p *Pipeline) markDone(delivery string) {
	if delivery == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done[delivery] {
		return
	}
	p.done[delivery] = true
	p.doneOrder = append(p.doneOrder, delivery)
	if len(p.doneOrder) > maxRememberedDeliveries {
		delete(p.done, p.doneOrder[0])
		p.doneOrder = p.doneOrder[1:]
	}
}
