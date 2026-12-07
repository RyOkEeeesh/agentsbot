// Package pipeline は 1 件のレビュー依頼を「PR 取得 → diff 取得 → 前処理 → レビュー → 投稿」の順に処理する。
//
// 今は最小版で、エージェントは呼ばずに固定文のレビューを投稿する（手順 4 で runner に置き換える）。
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

	// done は投稿まで終えた配信 ID（X-Forgejo-Delivery）。同じ配信の再送だけを弾く。
	// 人が再依頼したときは配信 ID が変わるので、head が同じでもレビューし直す。
	// 手順 5 で SQLite に移す。
	mu        sync.Mutex
	done      map[string]bool
	doneOrder []string
}

func New(fc forge.Client, log *slog.Logger) *Pipeline {
	return &Pipeline{Forge: fc, Log: log, done: map[string]bool{}}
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

		review := fixedReview(pr, files, len(diff))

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
		log.Info("review posted", "head", pr.HeadSHA, "files", len(files), "comments", len(review.Comments))
		return nil
	}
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

// fixedReview は最小版の固定文レビュー。最初の追加行に、行番号の位置確認用のコメントを 1 件付ける。
func fixedReview(pr forge.PullRequest, files []prep.File, diffBytes int) forge.Review {
	body := fmt.Sprintf("reviewbot（最小版）: diff を取得しました。\n\n- head: `%s`\n- ファイル数: %d\n- diff のサイズ: %d バイト",
		pr.HeadSHA, len(files), diffBytes)
	r := forge.Review{CommitID: pr.HeadSHA, Event: EventFor(VerdictComment), Body: body}
	if path, line, ok := prep.FirstAddedLine(files); ok {
		r.Comments = append(r.Comments, forge.ReviewComment{
			Path: path,
			Line: line,
			Body: fmt.Sprintf("位置確認用のコメントです。この行は `%s` の新しいファイル側の %d 行目のはずです。", path, line),
		})
	}
	return r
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
