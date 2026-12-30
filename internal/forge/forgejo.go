package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
)

// MaxDiffBytes を超える diff は読み込まない（メモリを守るための上限。レビュー対象の上限は prep 側で決める）。
const MaxDiffBytes = 20 << 20

// MaxFileBytes を超えるファイルは GetFile で読み込まない（メモリを守るための上限。lock ファイルも読むので大きめ）。
const MaxFileBytes = 16 << 20

// ErrDiffTooLarge は diff が MaxDiffBytes を超えたときに返す。
var ErrDiffTooLarge = errors.New("diff too large")

// Forgejo は Forgejo の REST API (v1) のクライアント。
type Forgejo struct {
	baseURL string // 例: https://forgejo.kaji.fyi
	token   string
	http    *http.Client

	// Login と Password は ResolveComments だけが使う（Web のログイン）。
	Login, Password string
}

func NewForgejo(baseURL, token string, httpClient *http.Client) *Forgejo {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Forgejo{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: httpClient}
}

var _ Client = (*Forgejo)(nil)

func (f *Forgejo) repoPath(ref PRRef) string {
	return fmt.Sprintf("/api/v1/repos/%s/%s/pulls/%d", url.PathEscape(ref.Owner), url.PathEscape(ref.Repo), ref.Number)
}

func (f *Forgejo) do(ctx context.Context, method, path string, body any, accept string) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, f.baseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+f.token)
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("forgejo %s %s: %w", method, path, ErrNotFound)
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("forgejo %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

type forgejoPR struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA  string       `json:"sha"`
		Ref  string       `json:"ref"`
		Repo *forgejoRepo `json:"repo"`
	} `json:"head"`
	Base struct {
		SHA  string       `json:"sha"`
		Repo *forgejoRepo `json:"repo"`
	} `json:"base"`
	MergeBase string        `json:"merge_base"`
	HTMLURL   string        `json:"html_url"`
	Assignees []forgejoUser `json:"assignees"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

type forgejoRepo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

func (f *Forgejo) GetPullRequest(ctx context.Context, ref PRRef) (PullRequest, error) {
	resp, err := f.do(ctx, http.MethodGet, f.repoPath(ref), nil, "application/json")
	if err != nil {
		return PullRequest{}, err
	}
	defer resp.Body.Close()
	var p forgejoPR
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		return PullRequest{}, fmt.Errorf("decode pull request: %w", err)
	}
	pr := PullRequest{
		Ref:       ref,
		Title:     p.Title,
		Body:      p.Body,
		Author:    p.User.Login,
		HeadSHA:   p.Head.SHA,
		BaseSHA:   p.Base.SHA,
		MergeBase: p.MergeBase,
		State:     p.State,
		Draft:     p.Draft,
		URL:       p.HTMLURL,

		HeadBranch: p.Head.Ref,
	}
	if p.Head.Repo != nil {
		pr.HeadRepo = p.Head.Repo.FullName
	}
	if p.Base.Repo != nil {
		pr.BaseRepo, pr.DefaultBranch = p.Base.Repo.FullName, p.Base.Repo.DefaultBranch
	}
	for _, a := range p.Assignees {
		pr.Assignees = append(pr.Assignees, a.Login)
	}
	for _, l := range p.Labels {
		pr.Labels = append(pr.Labels, l.Name)
	}
	return pr, nil
}

func (f *Forgejo) GetDiff(ctx context.Context, ref PRRef) (string, error) {
	resp, err := f.do(ctx, http.MethodGet, f.repoPath(ref)+".diff", nil, "text/plain")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxDiffBytes+1))
	if err != nil {
		return "", fmt.Errorf("read diff: %w", err)
	}
	if len(b) > MaxDiffBytes {
		return "", ErrDiffTooLarge
	}
	return string(b), nil
}

func (f *Forgejo) GetFile(ctx context.Context, ref PRRef, commit, path string) ([]byte, error) {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	p := fmt.Sprintf("/api/v1/repos/%s/%s/raw/%s?ref=%s",
		url.PathEscape(ref.Owner), url.PathEscape(ref.Repo), strings.Join(segs, "/"), url.QueryEscape(commit))
	resp, err := f.do(ctx, http.MethodGet, p, nil, "*/*")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(b) > MaxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, MaxFileBytes)
	}
	return b, nil
}

type forgejoUser struct {
	Login string `json:"login"`
}

func (f *Forgejo) getJSON(ctx context.Context, path string, out any) error {
	resp, err := f.do(ctx, http.MethodGet, path, nil, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func (f *Forgejo) ListReviews(ctx context.Context, ref PRRef) ([]PastReview, error) {
	var reviews []PastReview
	// サーバーが 1 ページの件数を減らすことがあるので、空のページまで読む
	for page := 1; ; page++ {
		var list []struct {
			ID            int64       `json:"id"`
			State         string      `json:"state"`
			CommitID      string      `json:"commit_id"`
			Body          string      `json:"body"`
			CommentsCount int         `json:"comments_count"`
			User          forgejoUser `json:"user"`
		}
		if err := f.getJSON(ctx, fmt.Sprintf("%s/reviews?limit=50&page=%d", f.repoPath(ref), page), &list); err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return reviews, nil
		}
		for _, r := range list {
			if r.State == "PENDING" || r.State == "REQUEST_REVIEW" {
				continue
			}
			past := PastReview{ID: r.ID, Author: r.User.Login, State: r.State, CommitID: r.CommitID, Body: r.Body}
			if r.CommentsCount > 0 {
				var comments []struct {
					ID               int64        `json:"id"`
					Path             string       `json:"path"`
					Body             string       `json:"body"`
					Position         int          `json:"position"`
					OriginalPosition int          `json:"original_position"`
					Resolver         *forgejoUser `json:"resolver"`
					User             forgejoUser  `json:"user"`
				}
				if err := f.getJSON(ctx, fmt.Sprintf("%s/reviews/%d/comments", f.repoPath(ref), r.ID), &comments); err != nil {
					return nil, err
				}
				for _, c := range comments {
					line, old := c.Position, false
					if line == 0 {
						line, old = c.OriginalPosition, true
					}
					past.Comments = append(past.Comments, PastComment{ID: c.ID, Author: c.User.Login, Path: c.Path, Body: c.Body, Line: line, Old: old, Resolved: c.Resolver != nil})
				}
			}
			reviews = append(reviews, past)
		}
	}
}

type forgejoReviewComment struct {
	Path        string `json:"path"`
	Body        string `json:"body"`
	NewPosition int64  `json:"new_position"`
}

type forgejoCreateReview struct {
	Event    string                 `json:"event"`
	Body     string                 `json:"body"`
	CommitID string                 `json:"commit_id"`
	Comments []forgejoReviewComment `json:"comments"`
}

func (f *Forgejo) PostReview(ctx context.Context, ref PRRef, review Review) error {
	if !review.Event.Valid() {
		return fmt.Errorf("review event %q is not allowed", review.Event)
	}
	if review.CommitID == "" {
		return errors.New("review commit id is required")
	}
	req := forgejoCreateReview{
		Event:    string(review.Event),
		Body:     review.Body,
		CommitID: review.CommitID,
		Comments: make([]forgejoReviewComment, 0, len(review.Comments)),
	}
	for _, c := range review.Comments {
		if c.Line <= 0 {
			return fmt.Errorf("comment on %s has invalid line %d", c.Path, c.Line)
		}
		req.Comments = append(req.Comments, forgejoReviewComment{Path: c.Path, Body: c.Body, NewPosition: int64(c.Line)})
	}
	resp, err := f.do(ctx, http.MethodPost, f.repoPath(ref)+"/reviews", req, "application/json")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// ReplyComment は reviewID のレビューの path:line の行コメントのスレッドに返信する（Web の「返信」と同じ）。
func (f *Forgejo) ReplyComment(ctx context.Context, ref PRRef, reviewID int64, c PastComment, body string) error {
	req := map[string]any{"path": c.Path, "body": body}
	if c.Old {
		req["old_position"] = c.Line
	} else {
		req["new_position"] = c.Line
	}
	return f.send(ctx, http.MethodPost, fmt.Sprintf("%s/reviews/%d/comments", f.repoPath(ref), reviewID), req)
}

// ResolveComments は Web の「会話を解決」と同じルートを使う。API には解決がなく、このルートはトークンを受け付けないので、
// パスワードでログインする。2 段階認証が有効なユーザーでは使えない。
// shortcut: 公開 API ではないので Forgejo の更新で壊れうる。API に解決が入ったら置き換える。
func (f *Forgejo) ResolveComments(ctx context.Context, ref PRRef, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if f.Login == "" || f.Password == "" {
		return errors.New("forgejo login or password is not set")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	web := *f.http
	web.Jar = jar
	// ログインしていないと 200 のログイン画面へ転送されるので、追わずに失敗と分かるようにする
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	post := func(path string, form url.Values, want int) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL+path, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := web.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		if loc := resp.Header.Get("Location"); resp.StatusCode != want || strings.Contains(loc, "/user/two_factor") || strings.Contains(loc, "/user/webauthn") {
			return fmt.Errorf("forgejo POST %s: %s (location %q)", path, resp.Status, loc)
		}
		return nil
	}
	// 失敗したログインは 200 でログイン画面を返す
	if err := post("/user/login", url.Values{"user_name": {f.Login}, "password": {f.Password}}, http.StatusSeeOther); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	path := fmt.Sprintf("/%s/%s/issues/resolve_conversation", url.PathEscape(ref.Owner), url.PathEscape(ref.Repo))
	var errs []error
	for _, id := range ids {
		form := url.Values{"origin": {"timeline"}, "action": {"Resolve"}, "comment_id": {strconv.FormatInt(id, 10)}}
		if err := post(path, form, http.StatusOK); err != nil {
			errs = append(errs, fmt.Errorf("resolve comment %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (f *Forgejo) issuePath(ref PRRef) string {
	return fmt.Sprintf("/api/v1/repos/%s/%s/issues/%d", url.PathEscape(ref.Owner), url.PathEscape(ref.Repo), ref.Number)
}

func (f *Forgejo) send(ctx context.Context, method, path string, body any) error {
	resp, err := f.do(ctx, method, path, body, "application/json")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// CreateComment は PR に普通のコメントを付ける。
func (f *Forgejo) CreateComment(ctx context.Context, ref PRRef, body string) error {
	return f.send(ctx, http.MethodPost, f.issuePath(ref)+"/comments", map[string]string{"body": body})
}

// Unassign は担当者から login を外す。Forgejo には 1 人だけ外す API がないので、残りの一覧で上書きする。
// shortcut: 取得と上書きの間に人が担当者を変えると、その変更を消しうる。困ったら Web UI のルートを使う。
func (f *Forgejo) Unassign(ctx context.Context, ref PRRef, login string) error {
	var issue struct {
		Assignees []forgejoUser `json:"assignees"`
	}
	if err := f.getJSON(ctx, f.issuePath(ref), &issue); err != nil {
		return err
	}
	rest := []string{} // 空でも null ではなく [] を送る（null だと変更なし扱い）
	found := false
	for _, a := range issue.Assignees {
		if strings.EqualFold(a.Login, login) {
			found = true
			continue
		}
		rest = append(rest, a.Login)
	}
	if !found {
		return nil
	}
	return f.send(ctx, http.MethodPatch, f.issuePath(ref), map[string][]string{"assignees": rest})
}

// Comment は PR に付いた普通のコメント。
type Comment struct {
	Author, Body string
}

// ListComments は PR の普通のコメントを古い順に返す。
func (f *Forgejo) ListComments(ctx context.Context, ref PRRef) ([]Comment, error) {
	// この API は page と limit を無視して全件を返す。ページを送ると同じ中身が返り続けて終わらない
	var list []struct {
		Body string      `json:"body"`
		User forgejoUser `json:"user"`
	}
	if err := f.getJSON(ctx, f.issuePath(ref)+"/comments", &list); err != nil {
		return nil, err
	}
	out := make([]Comment, 0, len(list))
	for _, c := range list {
		out = append(out, Comment{Author: c.User.Login, Body: c.Body})
	}
	return out, nil
}

// RequestReview は login に PR のレビューを依頼する（済んだレビューの依頼し直しにもなる）。
func (f *Forgejo) RequestReview(ctx context.Context, ref PRRef, login string) error {
	return f.send(ctx, http.MethodPost, f.repoPath(ref)+"/requested_reviewers", map[string][]string{"reviewers": {login}})
}
