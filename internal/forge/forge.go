// Package forge は Forgejo / GitHub などのホスティングとのやり取り（PR の取得・diff の取得・レビューの投稿）をまとめる。
package forge

import (
	"context"
	"fmt"
)

// PRRef は forge をまたいで PR を一意に指す識別子。
type PRRef struct {
	Forge  string // "forgejo" / "github"
	Owner  string
	Repo   string
	Number int64
}

// Key はジョブの直列化や重複排除に使うキー。
func (r PRRef) Key() string {
	return fmt.Sprintf("%s:%s/%s#%d", r.Forge, r.Owner, r.Repo, r.Number)
}

func (r PRRef) String() string { return r.Key() }

// PullRequest はレビューに必要な PR の情報。
type PullRequest struct {
	Ref     PRRef
	Title   string
	Body    string
	Author  string
	HeadSHA string
	BaseSHA string
	State   string // "open" / "closed"
	Draft   bool
}

// ReviewEvent はレビューの種類。bot は承認しない方針なので APPROVE は定義しない。
type ReviewEvent string

const (
	EventComment        ReviewEvent = "COMMENT"
	EventRequestChanges ReviewEvent = "REQUEST_CHANGES"
)

func (e ReviewEvent) Valid() bool {
	return e == EventComment || e == EventRequestChanges
}

// ReviewComment は行コメント。Line は新ファイル側の行番号。
type ReviewComment struct {
	Path string
	Line int
	Body string
}

// Review は 1 回分のレビュー。
type Review struct {
	CommitID string
	Event    ReviewEvent
	Body     string
	Comments []ReviewComment
}

// Client は forge ごとの実装が満たす interface。
type Client interface {
	GetPullRequest(ctx context.Context, ref PRRef) (PullRequest, error)
	GetDiff(ctx context.Context, ref PRRef) (string, error)
	PostReview(ctx context.Context, ref PRRef, review Review) error
}
