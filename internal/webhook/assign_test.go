package webhook

import (
	"errors"
	"strings"
	"testing"
)

const assigned = `{
  "action": "assigned",
  "number": 5,
  "pull_request": {"state": "open", "draft": false, "head": {"sha": "def456"}, "assignees": [{"login": "u"}, {"login": "Fixer"}]},
  "repository": {"name": "kakebo", "owner": {"login": "kaji-dev"}}
}`

func TestParseForgejoAssign(t *testing.T) {
	ev, err := ParseForgejoFix("pull_request", []byte(assigned), "fixer")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Ref.Key() != "forgejo:kaji-dev/kakebo#5" || ev.HeadSHA != "def456" || ev.Auto {
		t.Errorf("unexpected event: %+v", ev)
	}
}

func TestParseForgejoAssignIgnored(t *testing.T) {
	cases := map[string]struct{ event, body string }{
		"unassigned":   {"pull_request", strings.Replace(assigned, `"assigned"`, `"unassigned"`, 1)},
		"not assigned": {"pull_request", strings.Replace(assigned, `{"login": "Fixer"}`, `{"login": "v"}`, 1)},
		"closed":       {"pull_request", strings.Replace(assigned, `"state": "open"`, `"state": "closed"`, 1)},
		"draft":        {"pull_request", strings.Replace(assigned, `"draft": false`, `"draft": true`, 1)},
		"issues event": {"issues", assigned},
		// 担当者の変更以外の pull_request（レビュー依頼など）
		"review requested": {"pull_request", strings.Replace(assigned, `"assigned"`, `"review_requested"`, 1)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseForgejoFix(c.event, []byte(c.body), "fixer")
			var ign ErrIgnored
			if !errors.As(err, &ign) {
				t.Fatalf("want ErrIgnored, got %v", err)
			}
		})
	}
}

const rejected = `{
  "action": "reviewed",
  "number": 6,
  "pull_request": {"state": "open", "draft": false, "head": {"sha": "aaa111"}, "user": {"login": "Fixer"}},
  "review": {"type": "pull_request_review_rejected", "content": "直して"},
  "sender": {"login": "Reviewer"},
  "repository": {"name": "kakebo", "owner": {"login": "kaji-dev"}}
}`

func TestParseForgejoFixRejected(t *testing.T) {
	ev, err := ParseForgejoFix("pull_request_rejected", []byte(rejected), "fixer")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Ref.Key() != "forgejo:kaji-dev/kakebo#6" || ev.HeadSHA != "aaa111" || !ev.Auto || ev.RequestedBy != "Reviewer" {
		t.Errorf("unexpected event: %+v", ev)
	}
}

func TestParseForgejoFixRejectedByHuman(t *testing.T) {
	body := strings.Replace(rejected, `"login": "Reviewer"`, `"login": "someone"`, 1)
	ev, err := ParseForgejoFix("pull_request_rejected", []byte(body), "fixer")
	if err != nil {
		t.Fatal(err)
	}
	if !ev.Auto || ev.RequestedBy != "someone" {
		t.Errorf("unexpected event: %+v", ev)
	}
}

func TestParseForgejoFixRejectedNoSender(t *testing.T) {
	body := strings.Replace(rejected, `"login": "Reviewer"`, `"login": ""`, 1)
	_, err := ParseForgejoFix("pull_request_rejected", []byte(body), "fixer")
	var ign ErrIgnored
	if err == nil || errors.As(err, &ign) {
		t.Fatalf("want non-ignored error, got %v", err)
	}
}

func TestParseForgejoFixRejectedIgnored(t *testing.T) {
	cases := map[string]struct{ event, body string }{
		"approved":        {"pull_request_approved", rejected},
		"review comment":  {"pull_request_comment", rejected},
		"by fixer itself": {"pull_request_rejected", strings.Replace(rejected, `"login": "Reviewer"`, `"login": "fixer"`, 1)},
		"human pr author": {"pull_request_rejected", strings.Replace(rejected, `"login": "Fixer"`, `"login": "someone"`, 1)},
		"draft":           {"pull_request_rejected", strings.Replace(rejected, `"draft": false`, `"draft": true`, 1)},
		"closed":          {"pull_request_rejected", strings.Replace(rejected, `"state": "open"`, `"state": "closed"`, 1)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseForgejoFix(c.event, []byte(c.body), "fixer")
			var ign ErrIgnored
			if !errors.As(err, &ign) {
				t.Fatalf("want ErrIgnored, got %v", err)
			}
		})
	}
}
