package fix

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/forge"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/webhook"
)

// Forge は修正に使う forge の操作。
type Forge interface {
	GetPullRequest(ctx context.Context, ref forge.PRRef) (forge.PullRequest, error)
	ListReviews(ctx context.Context, ref forge.PRRef) ([]forge.PastReview, error)
	CreateComment(ctx context.Context, ref forge.PRRef, body string) error
	Unassign(ctx context.Context, ref forge.PRRef, login string) error
	ListComments(ctx context.Context, ref forge.PRRef) ([]forge.Comment, error)
	RequestReview(ctx context.Context, ref forge.PRRef, login string) error
	ReplyComment(ctx context.Context, ref forge.PRRef, reviewID int64, c forge.PastComment, body string) error
	GetFile(ctx context.Context, ref forge.PRRef, commit, path string) ([]byte, error)
}

// maxAutoRounds は、reviewer bot の変更要求で続けて自動に直す回数の上限。fixbot の自動の修正以外で head が動いたら 0 から数え直す。
// 人の変更要求は数えない。
const maxAutoRounds = 3

// noFixLabel が付いた PR は、変更要求では直さない。担当者に fixer を足されたときは直す。
const noFixLabel = "no-fix"

// autoMark は自動で直したときのコメントの最後に付ける目印。何回目かと、終わったときの head の SHA を残す。
const autoMark = "<!-- fixbot:auto %d %s -->"

// エージェントの文が紛れ込んでも取り違えないよう、コメントの最後にあるものだけを目印とみなす。
var autoMarkRe = regexp.MustCompile(`<!-- fixbot:auto (\d+) (\w+) -->\s*$`)

// Agent はワークスペースで修正させ、commit まで済ませる。
type Agent interface {
	// check は push の前に走らせる確認コマンド（CheckFile）。空なら確認しない。
	Fix(ctx context.Context, pr forge.PullRequest, input string, check []string) (Change, error)
}

// Pusher は commit を PR の head ブランチに push する。
type Pusher interface {
	Push(ctx context.Context, gitDir string, pr forge.PullRequest, sha string) error
}

type Pipeline struct {
	Forge  Forge
	Agent  Agent
	Pusher Pusher
	Fixer  string // bot のログイン名
	// Reviewer はレビュー bot のログイン名。この bot の変更要求で直した回数だけ maxAutoRounds で止める。
	Reviewer string
	Log      *slog.Logger
}

// Handle は queue から呼ばれる。担当者の追加か、誰かの変更要求（ev.Auto）で動き、どう終わっても結果をコメントし、
// 担当なら外す。自動のときは変更要求を出した人に再レビューを依頼する（bot には push できたときだけ）。
func (p *Pipeline) Handle(ctx context.Context, ev webhook.Event) {
	log := p.Log.With("pr", ev.Ref, "delivery", ev.Delivery, "auto", ev.Auto)
	// 停止で待機中のまま呼ばれたときも、担当を残さないよう PR は止まっていない ctx で取る
	getCtx, getCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	pr, err := p.Forge.GetPullRequest(getCtx, ev.Ref)
	getCancel()
	if err != nil {
		log.Error("get pull request", "err", err)
		setResult(ctx, status.Result{Kind: status.ResultFailed, Text: status.Clip("get pull request: "+err.Error(), 500)})
		return
	}
	isAssigned := assigned(pr.Assignees, p.Fixer)
	// 再送や、外した後に届いた通知では何もしない
	if !ev.Auto && !isAssigned {
		log.Info("skip: fixer is not assigned")
		return
	}
	// 待機中の担当者の追加は後から来た変更要求に置き換わるので、担当なら人に頼まれたものとして直す
	stoppable := ev.Auto && !isAssigned
	if stoppable && slices.Contains(pr.Labels, noFixLabel) {
		log.Info("skip: pull request has " + noFixLabel + " label")
		return
	}

	var msg string
	pushed := false
	// 上限は bot 同士の往復を止めるためのもの。人の変更要求は人が 1 回ずつ出すので数えない
	byBot := ev.Auto && strings.EqualFold(ev.RequestedBy, p.Reviewer)
	var n int
	var countErr error
	if byBot {
		n, countErr = p.autoRounds(ctx, pr)
	}
	switch {
	case countErr != nil:
		msg = p.failed(ctx, log, "これまでの自動の修正の回数を数えられませんでした", countErr)
	case byBot && n >= maxAutoRounds:
		msg = fmt.Sprintf("自動の修正が %d 回に達したので、ここからは人に任せます。続けるなら、新しい変更を push して再レビューを依頼するか、担当者に %s を追加してください。", maxAutoRounds, p.Fixer)
	default:
		if byBot {
			status.Update(ctx, func(j *status.Job) { j.Trigger.Round, j.Trigger.MaxRounds = n+1, maxAutoRounds })
		}
		var commit string
		msg, commit = p.run(ctx, pr, stoppable, log)
		// エージェントの文などで終わるコメントが目印と取り違えられないよう、本物を付ける前に崩す
		msg = strings.ReplaceAll(msg, "<!-- fixbot:auto", "<!-- fixbot\u200b:auto")
		pushed = commit != ""
		switch {
		case askAgain(ev, byBot, pushed):
			msg += "\n" + ev.RequestedBy + " に再レビューを依頼します。\n"
		case pushed:
			msg += "\n再レビューは必要なら依頼してください。\n"
		}
		if byBot {
			head := pr.HeadSHA
			if pushed {
				head = commit
			}
			msg += "\n" + fmt.Sprintf(autoMark, n+1, head) + "\n"
		}
	}

	status.Update(ctx, func(j *status.Job) {
		j.Stage = status.StageReply
		if j.Result == nil { // push も失敗もしていなければ、直さなかった理由がコメントの 1 行目にある
			j.Result = &status.Result{Kind: status.ResultNotPushed, Text: status.Clip(msg, 500)}
		}
	})
	// どう終わったかをログだけで追えるよう、コメントの 1 行目を残す
	log.Info("fix finished", "pushed", pushed, "result", strings.SplitN(msg, "\n", 2)[0], status.UsageAttr(ctx))

	// 停止で ctx が切れていても、担当を残さないよう最後まで行う
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	// 目印を落とすと、push していた場合は次の回で head が動いたとみなして 0 から数え直すので、失敗したら 3 回まで試す。
	// 全部失敗すると数え直しになる。
	var commentErr error
	for range 3 {
		if commentErr = p.Forge.CreateComment(ctx, pr.Ref, msg); commentErr == nil {
			break
		}
	}
	if commentErr != nil {
		log.Error("comment", "err", commentErr)
	}
	if isAssigned {
		if err := p.Forge.Unassign(ctx, pr.Ref, p.Fixer); err != nil {
			log.Error("unassign", "err", err)
		}
	}
	if askAgain(ev, byBot, pushed) {
		if err := p.Forge.RequestReview(ctx, pr.Ref, ev.RequestedBy); err != nil {
			log.Error("request review", "err", err)
		}
	}
}

func setResult(ctx context.Context, r status.Result) {
	status.Update(ctx, func(j *status.Job) { j.Result = &r })
}

// headings は本文の先頭の見出し。「### 総評」だけでは中身が分からないので、画面には出さない。
// 4 スペース以上下げた行はコードなので、見出しにしない。
var headings = regexp.MustCompile(`^([ \t]*\r?\n)*( {0,3}#{1,6}([ \t]+.*)?(\r?\n|$)([ \t]*\r?\n)*)+`)

// findings は画面に出す「直している指摘」。行コメントは path:line ごとに最初の 1 件（後は返信）だけにする。
func findings(pending []forge.PastReview) []status.Finding {
	type key struct {
		path string
		line int
	}
	seen := map[key]bool{}
	var out []status.Finding
	for _, r := range pending {
		if text := status.Clip(headings.ReplaceAllString(r.Body, ""), 200); text != "" {
			out = append(out, status.Finding{Author: r.Author, Text: text})
		}
		for _, c := range r.Comments {
			if k := (key{c.Path, c.Line}); !seen[k] {
				seen[k] = true
				out = append(out, status.Finding{Path: c.Path, Line: c.Line, Author: c.Author, Text: status.Clip(c.Body, 200)})
			}
		}
	}
	return out
}

// askAgain は、変更要求を出した人に再レビューを依頼するか。bot には push したときだけ（同じ指摘で空回りしないよう）、
// 人には結果を見てもらうため push しなくても依頼する。
func askAgain(ev webhook.Event, byBot, pushed bool) bool {
	return ev.Auto && (pushed || !byBot)
}

// autoRounds は、今の head までに続けて自動で直そうとした回数を返す。最後の自動の修正が終わったときから
// head が動いていれば（人の push や、担当者の追加・人の変更要求での修正）、新しい変更とみなして 0 を返す。
func (p *Pipeline) autoRounds(ctx context.Context, pr forge.PullRequest) (int, error) {
	comments, err := p.Forge.ListComments(ctx, pr.Ref)
	if err != nil {
		return 0, err
	}
	for _, c := range slices.Backward(comments) {
		m := autoMarkRe.FindStringSubmatch(c.Body)
		if m == nil || !strings.EqualFold(c.Author, p.Fixer) {
			continue
		}
		if m[2] != pr.HeadSHA {
			return 0, nil
		}
		return strconv.Atoi(m[1])
	}
	return 0, nil
}

// run は修正して push し、PR に書くコメントと push した commit（しなければ空）を返す。
// stoppable なら、修正の間に noFixLabel が付いたときに push しない。
func (p *Pipeline) run(ctx context.Context, pr forge.PullRequest, stoppable bool, log *slog.Logger) (string, string) {
	switch {
	case pr.State != "open" || pr.Draft:
		return "PR が open でないか draft なので、直しません。", ""
	case pr.HeadRepo == "" || pr.HeadRepo != pr.BaseRepo:
		return "fork からの PR は直しません。", ""
	case pr.HeadBranch == pr.DefaultBranch:
		return fmt.Sprintf("head ブランチが default ブランチ（%s）なので、直しません。", pr.DefaultBranch), ""
	}
	past, err := p.Forge.ListReviews(ctx, pr.Ref)
	if err != nil {
		return p.failed(ctx, log, "過去のレビューを取れませんでした", err), ""
	}
	pending := Pending(past, p.Reviewer)
	if len(pending) == 0 {
		return "直す指摘がありません（未解消の行コメントも、変更要求の本文もありません）。", ""
	}

	// base 側から読むので、PR やエージェントは確認コマンドを書き換えられない
	var check []string
	data, err := p.Forge.GetFile(ctx, pr.Ref, pr.BaseSHA, CheckFile)
	switch {
	case err == nil:
		check = ParseCheck(data)
	case !errors.Is(err, forge.ErrNotFound):
		return p.failed(ctx, log, CheckFile+" を読めませんでした", err), ""
	}

	log.Info("fix started", "head", pr.HeadSHA, "reviews", len(pending), "checks", len(check))
	status.Update(ctx, func(j *status.Job) { j.Findings, j.HasCheck = findings(pending), len(check) > 0 })
	change, err := p.Agent.Fix(ctx, pr, Input(pr, pending), check)
	var refusal Refusal
	if errors.As(err, &refusal) {
		return refusal.Reason, ""
	}
	if err != nil {
		return p.failed(ctx, log, "修正に失敗しました", err), ""
	}
	if change.Commit == "" {
		return "変更がありません。\n" + report(change.Result, p.reply(ctx, log, pr.Ref, pending, change.Result.Replies)), ""
	}
	if bad := Forbidden(change.Files); len(bad) > 0 {
		return "次のファイルを変更したので、push しませんでした。\n\n- `" + strings.Join(bad, "`\n- `") + "`\n" + report(change.Result, change.Result.Replies), ""
	}

	// 人の push を優先する。確認と push の間に動いても、force しないので git が拒否する。
	latest, err := p.Forge.GetPullRequest(ctx, pr.Ref)
	if err != nil {
		return p.failed(ctx, log, "push の前の確認に失敗しました", err), ""
	}
	if latest.HeadSHA != pr.HeadSHA {
		return fmt.Sprintf("修正の間に head が %.8s から %.8s に動いたので、push しませんでした。もう一度担当者に追加すればやり直せます。", pr.HeadSHA, latest.HeadSHA), ""
	}
	if latest.State != "open" || latest.Draft {
		return "修正の間に PR が閉じられたか draft になったので、push しませんでした。", ""
	}
	// ほかの理由で push しないときと同じ扱いにする（bot の分は回数に数え、人には再レビューを依頼する）
	if stoppable && slices.Contains(latest.Labels, noFixLabel) {
		return "修正の間に `" + noFixLabel + "` ラベルが付いたので、push しませんでした。", ""
	}
	status.Update(ctx, func(j *status.Job) { j.Stage = status.StagePush })
	if err := p.Pusher.Push(ctx, change.GitDir, pr, change.Commit); err != nil {
		return p.failed(ctx, log, "push に失敗しました", err), ""
	}
	log.Info("fix pushed", "commit", change.Commit, "files", len(change.Files))
	setResult(ctx, status.Result{Kind: status.ResultPushed, Commit: change.Commit})
	left := p.reply(ctx, log, pr.Ref, pending, change.Result.Replies)
	return fmt.Sprintf("%s に push しました（%.8s）。\n%s", pr.HeadBranch, change.Commit, report(change.Result, left)), change.Commit
}

// reply はエージェントの返信を、同じ path:line の未解消の行コメントのうち一番新しいもののスレッドに付ける。
// 直した内容が届かない（push を断った・失敗した）ときは、返信が実際と食い違うので呼ばない。
// 付けられなかった返信を返す（PR のコメントに書いて、対応の記録を失わないようにする）。
func (p *Pipeline) reply(ctx context.Context, log *slog.Logger, ref forge.PRRef, pending []forge.PastReview, replies []Reply) []Reply {
	status.Update(ctx, func(j *status.Job) { j.Stage = status.StageReply })
	var left []Reply
	for _, r := range replies {
		var reviewID int64
		var target forge.PastComment
		for _, rev := range pending {
			for _, c := range rev.Comments {
				if c.Path == r.Path && c.Line == r.Line {
					reviewID, target = rev.ID, c
				}
			}
		}
		if reviewID == 0 {
			log.Warn("reply: no pending comment", "path", r.Path, "line", r.Line)
			left = append(left, r)
			continue
		}
		if err := p.Forge.ReplyComment(ctx, ref, reviewID, target, r.Body); err != nil {
			log.Error("reply", "path", r.Path, "line", r.Line, "err", err)
			left = append(left, r)
		}
	}
	return left
}

func (p *Pipeline) failed(ctx context.Context, log *slog.Logger, what string, err error) string {
	if ctx.Err() != nil {
		log.Info("fix canceled", "err", err)
		setResult(ctx, status.Result{Kind: status.ResultCanceled})
		return "中断しました。もう一度担当者に追加すればやり直せます。"
	}
	log.Error(what, "err", err)
	setResult(ctx, status.Result{Kind: status.ResultFailed, Text: status.Clip(what+": "+err.Error(), 500)})
	return fmt.Sprintf("%s。\n\n```\n%s\n```", what, err)
}

// report は PR のコメントに書く対応の一覧。行コメントへの対応はスレッドに返信するので、返信できなかった分（replies）だけ書く。
func report(r Result, replies []Reply) string {
	var b strings.Builder
	if len(replies) > 0 {
		b.WriteString("\n### 行コメントへの対応\n\n")
		for _, rp := range replies {
			fmt.Fprintf(&b, "- %s:%d: %s\n", rp.Path, rp.Line, rp.Body)
		}
	}
	if len(r.Fixed) > 0 {
		b.WriteString("\n### 直したもの\n\n")
		for _, f := range r.Fixed {
			b.WriteString("- " + f + "\n")
		}
	}
	if len(r.Skipped) > 0 {
		b.WriteString("\n### 直さなかったもの\n\n")
		for _, s := range r.Skipped {
			b.WriteString("- " + s.Item + ": " + s.Reason + "\n")
		}
	}
	return b.String()
}

func assigned(assignees []string, login string) bool {
	for _, a := range assignees {
		if strings.EqualFold(a, login) {
			return true
		}
	}
	return false
}
