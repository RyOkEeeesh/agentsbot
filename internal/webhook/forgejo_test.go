package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"forgejo.kaji.fyi/kaji-dev/agentsbot/internal/status"
)

func sign(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

const reviewRequested = `{
  "action": "review_requested",
  "number": 12,
  "requested_reviewer": {"login": "reviewer"},
  "pull_request": {"state": "open", "draft": false, "head": {"sha": "abc123"}},
  "repository": {"name": "kakebo", "owner": {"login": "kaji-dev"}}
}`

func TestParseForgejo(t *testing.T) {
	ev, err := ParseForgejo("pull_request", []byte(reviewRequested), "Reviewer", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Ref.Key() != "forgejo:kaji-dev/kakebo#12" || ev.HeadSHA != "abc123" {
		t.Errorf("unexpected event: %+v", ev)
	}
}

func TestParseForgejoOpened(t *testing.T) {
	opened := strings.Replace(reviewRequested, "review_requested", "opened", 1)
	opened = strings.Replace(opened, `"state": "open",`, `"state": "open", "user": {"login": "Kaji"},`, 1)
	ev, err := ParseForgejo("pull_request", []byte(opened), "reviewer", []string{"kaji"})
	if err != nil || ev.Ref.Key() != "forgejo:kaji-dev/kakebo#12" {
		t.Fatalf("want event, got %+v, %v", ev, err)
	}
	for name, authors := range map[string][]string{"other author": {"someone"}, "no authors": nil} {
		_, err := ParseForgejo("pull_request", []byte(opened), "reviewer", authors)
		var ign ErrIgnored
		if !errors.As(err, &ign) {
			t.Errorf("%s: want ErrIgnored, got %v", name, err)
		}
	}
}

func TestParseForgejoIgnored(t *testing.T) {
	cases := map[string]struct {
		event string
		body  string
	}{
		"other event":    {"push", reviewRequested},
		"other action":   {"pull_request", strings.Replace(reviewRequested, "review_requested", "opened", 1)},
		"other reviewer": {"pull_request", strings.Replace(reviewRequested, `"login": "reviewer"`, `"login": "someone"`, 1)},
		"draft":          {"pull_request", strings.Replace(reviewRequested, `"draft": false`, `"draft": true`, 1)},
		"closed":         {"pull_request", strings.Replace(reviewRequested, `"state": "open"`, `"state": "closed"`, 1)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseForgejo(c.event, []byte(c.body), "reviewer", nil)
			var ign ErrIgnored
			if !errors.As(err, &ign) {
				t.Fatalf("want ErrIgnored, got %v", err)
			}
		})
	}
}

func TestForgejoHandler(t *testing.T) {
	var got []Event
	h := &ForgejoHandler{
		Secret:  []byte("s3cret"),
		Parse:   func(h string, b []byte) (Event, error) { return ParseForgejo(h, b, "reviewer", nil) },
		Enqueue: func(e Event) { got = append(got, e) },
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	send := func(sig string) int {
		req := httptest.NewRequest(http.MethodPost, "/webhook/forgejo", strings.NewReader(reviewRequested))
		req.Header.Set("X-Forgejo-Event", "pull_request")
		req.Header.Set("X-Forgejo-Delivery", "d-1")
		req.Header.Set("X-Forgejo-Signature", sig)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := send(sign("wrong", reviewRequested)); code != http.StatusUnauthorized {
		t.Errorf("bad signature: code = %d", code)
	}
	if len(got) != 0 {
		t.Fatal("enqueued despite bad signature")
	}
	if code := send(sign("s3cret", reviewRequested)); code != http.StatusAccepted {
		t.Errorf("good signature: code = %d", code)
	}
	if len(got) != 1 || got[0].Delivery != "d-1" {
		t.Errorf("unexpected enqueued: %+v", got)
	}
}

// 画面に出すための値（誰が・何をして始まったか、PR の題名と URL）。
func TestEventTrigger(t *testing.T) {
	const display = `"pull_request": {"title": "題名", "html_url": "https://f/kaji-dev/kakebo/pulls/12", `
	review := func(event, body string) (Event, error) {
		return ParseForgejo(event, []byte(body), "reviewer", []string{"kaji"})
	}
	fix := func(event, body string) (Event, error) { return ParseForgejoFix(event, []byte(body), "fixer") }
	for _, c := range []struct {
		name, event, body string
		parse             func(event, body string) (Event, error)
		trigger           string
	}{
		{"opened", "pull_request", strings.NewReplacer("review_requested", "opened", `"state": "open",`, `"state": "open", "user": {"login": "kaji"},`).Replace(reviewRequested), review, status.TriggerOpened},
		{"review requested", "pull_request", reviewRequested, review, status.TriggerReviewRequested},
		{"assigned", "pull_request", assigned, fix, status.TriggerAssigned},
		{"changes requested", "pull_request_rejected", rejected, fix, status.TriggerChangesRequested},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := strings.Replace(c.body, `"pull_request": {`, display, 1)
			body = strings.Replace(body, `"sender": {"login": "Reviewer"},`, "", 1)
			body = strings.Replace(body, `"repository"`, `"sender": {"login": "someone"}, "repository"`, 1)
			ev, err := c.parse(c.event, body)
			if err != nil {
				t.Fatal(err)
			}
			got := ev.Job()
			want := status.Job{
				Repo: "kaji-dev/kakebo", Number: ev.Ref.Number, Title: "題名", URL: "https://f/kaji-dev/kakebo/pulls/12",
				Trigger: status.Trigger{Kind: c.trigger, By: "someone"},
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Job = %+v, want %+v", got, want)
			}
		})
	}
}
