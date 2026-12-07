// Package webhook は forge からの webhook を検証し、レビュー依頼のイベントに正規化する。
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"forgejo.kaji.fyi/kaji-dev/reviewbot/internal/forge"
)

// maxBodyBytes を超える webhook は受け付けない。
const maxBodyBytes = 5 << 20

// Event は「bot にレビューが依頼された」ことを表す正規化済みのイベント。
type Event struct {
	Delivery string
	Ref      forge.PRRef
	HeadSHA  string
}

// ErrIgnored は検証は通ったが、レビュー対象ではないイベント。
type ErrIgnored struct{ Reason string }

func (e ErrIgnored) Error() string { return "ignored: " + e.Reason }

// VerifySignature は X-Forgejo-Signature（本文の HMAC-SHA256 の hex）を検証する。
func VerifySignature(secret, body []byte, signature string) bool {
	want, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil || len(want) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

type forgejoPayload struct {
	Action            string `json:"action"`
	Number            int64  `json:"number"`
	RequestedReviewer *struct {
		Login string `json:"login"`
	} `json:"requested_reviewer"`
	PullRequest *struct {
		State string `json:"state"`
		Draft bool   `json:"draft"`
		Head  struct {
			SHA string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"repository"`
}

// ParseForgejo は検証済みの本文を Event に変換する。対象外なら ErrIgnored を返す。
//
// Forgejo はレビュー依頼を X-Forgejo-Event: pull_request（X-Forgejo-Event-Type: pull_request_review_request）で送る。
// action が review_requested で、requested_reviewer が reviewer のものだけを拾う。
func ParseForgejo(eventHeader string, body []byte, reviewer string) (Event, error) {
	if eventHeader != "pull_request" {
		return Event{}, ErrIgnored{Reason: "event " + eventHeader}
	}
	var p forgejoPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return Event{}, fmt.Errorf("decode payload: %w", err)
	}
	if p.Action != "review_requested" {
		return Event{}, ErrIgnored{Reason: "action " + p.Action}
	}
	if p.RequestedReviewer == nil || !strings.EqualFold(p.RequestedReviewer.Login, reviewer) {
		return Event{}, ErrIgnored{Reason: "requested reviewer is not " + reviewer}
	}
	if p.PullRequest == nil {
		return Event{}, errors.New("payload has no pull_request")
	}
	if p.PullRequest.State != "open" {
		return Event{}, ErrIgnored{Reason: "pull request is " + p.PullRequest.State}
	}
	if p.PullRequest.Draft {
		return Event{}, ErrIgnored{Reason: "pull request is draft"}
	}
	if p.Repository.Owner.Login == "" || p.Repository.Name == "" || p.Number <= 0 {
		return Event{}, errors.New("payload has no repository or number")
	}
	return Event{
		Ref: forge.PRRef{
			Forge:  "forgejo",
			Owner:  p.Repository.Owner.Login,
			Repo:   p.Repository.Name,
			Number: p.Number,
		},
		HeadSHA: p.PullRequest.Head.SHA,
	}, nil
}

// ForgejoHandler は Forgejo の webhook を受ける http.Handler。
// 検証して対象のイベントだけ Enqueue に渡し、処理の完了は待たずにすぐ応答する。
type ForgejoHandler struct {
	Secret   []byte
	Reviewer string
	Enqueue  func(Event)
	Log      *slog.Logger
}

func (h *ForgejoHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !VerifySignature(h.Secret, body, r.Header.Get("X-Forgejo-Signature")) {
		h.Log.Warn("webhook signature mismatch", "remote", r.RemoteAddr)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	delivery := r.Header.Get("X-Forgejo-Delivery")
	ev, err := ParseForgejo(r.Header.Get("X-Forgejo-Event"), body, h.Reviewer)
	var ign ErrIgnored
	switch {
	case errors.As(err, &ign):
		h.Log.Debug("webhook ignored", "delivery", delivery, "reason", ign.Reason,
			"event_type", r.Header.Get("X-Forgejo-Event-Type"))
		w.WriteHeader(http.StatusNoContent)
		return
	case err != nil:
		h.Log.Warn("webhook payload invalid", "delivery", delivery, "err", err)
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	ev.Delivery = delivery
	h.Log.Info("review requested", "pr", ev.Ref, "head", ev.HeadSHA, "delivery", delivery)
	h.Enqueue(ev)
	w.WriteHeader(http.StatusAccepted)
}
