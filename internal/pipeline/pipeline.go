// Package pipeline は 1 件のレビュー依頼を「PR 取得 → diff 取得 → 前処理 → レビュー → 投稿」の順に処理する。
//
// レビューの判断だけを runner（エージェント）に任せ、行番号の検証と投稿はここで行う。
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/prep"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/runner"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/webhook"
)

// maxAttempts は、処理の途中で head が動いたときにやり直す回数の上限。
const maxAttempts = 3

// ErrHeadMoved は何度やり直しても head が落ち着かなかったときに返す。
var ErrHeadMoved = errors.New("head moved during review")

// maxRememberedDeliveries は、重複排除のために覚えておく配信 ID の数。
const maxRememberedDeliveries = 1000

type Pipeline struct {
	Forge  forge.Client
	Runner runner.Runner
	Log    *slog.Logger
	Prep   prep.Options // 除外パターンとサイズ上限
	// Reviewer は bot のログイン名。過去のレビューのうち、どれが bot の指摘かをエージェントに伝える。
	Reviewer string

	// done は投稿まで終えた配信 ID（X-Forgejo-Delivery）。同じ配信の再送だけを弾く。
	// 人が再依頼したときは配信 ID が変わるので、head が同じでもレビューし直す。
	mu        sync.Mutex
	done      map[string]bool
	doneOrder []string
}

func New(fc forge.Client, rn runner.Runner, log *slog.Logger, opts prep.Options) *Pipeline {
	return &Pipeline{Forge: fc, Runner: rn, Log: log, Prep: opts, done: map[string]bool{}}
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
		setResult(ctx, status.Result{Kind: status.ResultCanceled})
	default:
		log.Error("review failed", "err", err)
		setResult(ctx, status.Result{Kind: status.ResultFailed, Text: status.Clip(err.Error(), 500)})
	}
}

func setResult(ctx context.Context, r status.Result) {
	status.Update(ctx, func(j *status.Job) { j.Result = &r })
}

func (p *Pipeline) run(ctx context.Context, ref forge.PRRef, log *slog.Logger) error {
	badResult := false
	runs := 0 // attempt と違い、壊れた結果のやり直しも数える（画面に出す）
	for attempt := 1; ; attempt++ {
		status.Update(ctx, func(j *status.Job) { j.Stage, j.Viewpoint, j.Retry = status.StagePrepare, 0, runs })
		runs++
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

		// 知らないまま承認しないよう、取れなければレビューしない
		past, err := p.Forge.ListReviews(ctx, ref)
		if err != nil {
			return fmt.Errorf("list reviews: %w", err)
		}

		log.Info("review started", "head", pr.HeadSHA, "files", len(prepared.Files), "skipped", len(prepared.Skipped))
		result, err := p.Runner.Review(ctx, runner.Request{PR: pr, Prepared: prepared, Past: past, Reviewer: p.Reviewer})
		if errors.Is(err, runner.ErrBadResult) && !badResult {
			// キャンセルされていたら、やり直さずにキャンセルとして抜ける
			if err := ctx.Err(); err != nil {
				return err
			}
			badResult = true
			attempt-- // head が動いたときのやり直しの回数には数えない
			log.Warn("bad agent result, retrying", "err", err)
			continue
		}
		if err != nil {
			return fmt.Errorf("run review: %w", err)
		}
		review := buildReview(pr, prepared, result, prep.ValidLines(files))

		// レビューの間に push されていたら、古い head へのレビューになるのでやり直す。
		latest, err := p.Forge.GetPullRequest(ctx, ref)
		if err != nil {
			return fmt.Errorf("recheck pull request: %w", err)
		}
		if latest.State != "open" || latest.Draft {
			log.Info("skip: pull request was closed or turned draft during review", "state", latest.State, "draft", latest.Draft)
			return nil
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

		status.Update(ctx, func(j *status.Job) { j.Stage = status.StagePost })
		if err := p.Forge.PostReview(ctx, ref, review); err != nil {
			return fmt.Errorf("post review: %w", err)
		}
		log.Info("review posted", "head", pr.HeadSHA, "verdict", result.Verdict, "event", review.Event, "comments", len(review.Comments), status.UsageAttr(ctx))
		// レビューは投稿済みなので、解決できなくても失敗にしない。次の再レビューでまた試す
		if ids := threadsToResolve(past, result.Resolved, p.Reviewer); len(ids) > 0 {
			if err := p.Forge.ResolveComments(ctx, ref, ids); err != nil {
				log.Warn("resolve comments", "ids", ids, "err", err)
			} else {
				log.Info("comments resolved", "ids", ids)
			}
		}
		// 直っていない前の指摘は行コメントに出し直さないので、別に数える
		done := status.Result{Kind: status.ResultChangesRequested, Comments: len(result.Comments) + len(result.Unresolved)}
		if review.Event == forge.EventApprove {
			done.Kind = status.ResultApproved
		}
		setResult(ctx, done)
		return nil
	}
}

// threadsToResolve は、エージェントが解消とした行コメントのスレッドの先頭の ID を返す（Forgejo は先頭で解決済みかを決める）。
// bot が始めた未解決のスレッドだけにし、人の指摘や知らない ID は無視する。
func threadsToResolve(past []forge.PastReview, resolved []int64, reviewer string) []int64 {
	var out []int64
	for _, r := range past {
		for _, c := range r.Comments {
			// ID が応答に無いと 0 になるので、0 では照合も送信もしない
			if c.ID <= 0 || !slices.Contains(resolved, c.ID) {
				continue
			}
			head := r.Comments[slices.IndexFunc(r.Comments, c.SameThread)]
			if head.ID > 0 && strings.EqualFold(head.Author, reviewer) && !head.Resolved && !slices.Contains(out, head.ID) {
				out = append(out, head.ID)
			}
		}
	}
	return out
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
// COMMENT だと Forgejo でレビュー依頼が完了扱いにならないので、approve（LGTM）以外は変更を要求する。
func EventFor(v Verdict) forge.ReviewEvent {
	if v == VerdictApprove {
		return forge.EventApprove
	}
	return forge.EventRequestChanges
}

// buildReview はエージェントの結果を投稿の形にする。
// diff に出ていない行への指摘は Forgejo に弾かれるので、行コメントにせず総評の後ろに書く。
// 載せなかったファイルと依存の変更は、人にも見えるよう折りたたんで付ける。
func buildReview(pr forge.PullRequest, prepared prep.Prepared, res runner.Result, valid map[string]map[int]bool) forge.Review {
	r := forge.Review{CommitID: pr.HeadSHA, Event: EventFor(Verdict(res.Verdict))}
	if len(res.Comments) > 0 {
		r.Event = forge.EventRequestChanges // 指摘があれば verdict が approve でも LGTM ではない
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(res.Summary))
	b.WriteString("\n")
	if len(res.Unresolved) > 0 {
		r.Event = forge.EventRequestChanges
		b.WriteString("\n### 未解消の指摘\n\n")
		for _, u := range res.Unresolved {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(u))
		}
	}
	var stray []runner.Comment
	for _, c := range res.Comments {
		if valid[c.Path][c.Line] {
			r.Comments = append(r.Comments, forge.ReviewComment{Path: c.Path, Line: c.Line, Body: c.Body})
		} else {
			stray = append(stray, c)
		}
	}
	if len(stray) > 0 {
		b.WriteString("\n### diff の外への指摘\n")
		for _, c := range stray {
			fmt.Fprintf(&b, "\n**`%s:%d`**\n\n%s\n", c.Path, c.Line, strings.TrimSpace(c.Body))
		}
	}
	if len(prepared.Skipped) > 0 || prepared.Deps != "" {
		b.WriteString("\n<details><summary>reviewbot の前処理</summary>\n\n")
		if len(prepared.Skipped) > 0 {
			fmt.Fprintf(&b, "diff に載せなかったファイル（%d 件）:\n\n", len(prepared.Skipped))
			for _, s := range prepared.Skipped {
				fmt.Fprintf(&b, "- `%s`: %s\n", s.Path, skipLabel(s))
			}
		}
		if prepared.Deps != "" {
			fmt.Fprintf(&b, "\n依存の変更（lock ファイルの要約）:\n\n```\n%s```\n", prepared.Deps)
		}
		b.WriteString("\n</details>\n")
	}
	r.Body = b.String()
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
