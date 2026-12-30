// Package forge は Forgejo / GitHub などのホスティングとのやり取り（PR の取得・diff の取得・レビューの投稿）をまとめる。
package forge

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotFound は GetFile でファイルがなかったときに返す。
var ErrNotFound = errors.New("not found")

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
	BaseSHA string // base ブランチの先端
	// MergeBase は base と head の分岐点。PR の diff はここからの差分になる。
	MergeBase string
	State     string // "open" / "closed"
	Draft     bool
	URL       string // ブラウザで開く PR のページ

	HeadBranch    string   // head のブランチ名
	HeadRepo      string   // head のリポジトリ（owner/name）。fork が消えていれば ""
	BaseRepo      string   // base のリポジトリ（owner/name）
	DefaultBranch string   // base のリポジトリの default ブランチ
	Assignees     []string // 担当者のログイン名
	Labels        []string // ラベルの名前
}

// ReviewEvent はレビューの種類。
//
// Forgejo では APPROVED か REQUEST_CHANGES で投稿したときだけレビュー依頼が完了扱いになる。
// COMMENT だと依頼が残り、再依頼の webhook も飛ばなくなるので、pipeline は COMMENT を使わない。
// bot の承認はブランチ保護の「承認を制限する」で reviewer を外し、マージ条件に数えさせない。
type ReviewEvent string

const (
	EventApprove        ReviewEvent = "APPROVED"
	EventRequestChanges ReviewEvent = "REQUEST_CHANGES"
	EventComment        ReviewEvent = "COMMENT"
)

func (e ReviewEvent) Valid() bool {
	return e == EventApprove || e == EventRequestChanges || e == EventComment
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

// PastReview は PR に投稿済みのレビュー。
type PastReview struct {
	ID                            int64
	Author, State, CommitID, Body string
	Comments                      []PastComment
}

// PastComment は投稿済みの行コメント。返信も同じ Path と Line のコメントとして入る。
type PastComment struct {
	ID                 int64
	Author, Path, Body string
	Line               int
	Old                bool // Line が旧ファイル側の行番号
	Resolved           bool
}

// SameThread は、同じレビューの中の d と同じスレッドか。Forgejo はレビューが違えば同じ行でも別のスレッドにする。
func (c PastComment) SameThread(d PastComment) bool {
	return c.Path == d.Path && c.Line == d.Line && c.Old == d.Old
}

// Client は forge ごとの実装が満たす interface。
type Client interface {
	GetPullRequest(ctx context.Context, ref PRRef) (PullRequest, error)
	GetDiff(ctx context.Context, ref PRRef) (string, error)
	// GetFile は commit 時点のファイルの中身を返す。ファイルがなければ ErrNotFound。
	GetFile(ctx context.Context, ref PRRef, commit, path string) ([]byte, error)
	// ListReviews は投稿済みのレビューを古い順に返す。
	ListReviews(ctx context.Context, ref PRRef) ([]PastReview, error)
	PostReview(ctx context.Context, ref PRRef, review Review) error
	// ResolveComments は行コメントのスレッドを解決済みにする。ids はスレッドの先頭のコメントの ID。
	ResolveComments(ctx context.Context, ref PRRef, ids []int64) error
}
