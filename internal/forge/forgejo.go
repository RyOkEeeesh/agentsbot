package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
	} `json:"base"`
	MergeBase string `json:"merge_base"`
	HTMLURL   string `json:"html_url"`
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
	return PullRequest{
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
	}, nil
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
			past := PastReview{Author: r.User.Login, State: r.State, CommitID: r.CommitID, Body: r.Body}
			if r.CommentsCount > 0 {
				var comments []struct {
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
					line := c.Position
					if line == 0 {
						line = c.OriginalPosition
					}
					past.Comments = append(past.Comments, PastComment{Author: c.User.Login, Path: c.Path, Body: c.Body, Line: line, Resolved: c.Resolver != nil})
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
