# 人の変更要求でも fixbot が自動で直す Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** agent の PR に誰かが変更要求を付けたら fixbot が自動で直し、push できたらその人に再レビューを依頼する。

**Architecture:** webhook の入口で「sender が reviewer」の条件を外し、変更要求を出した人を `Event.RequestedBy` に載せる。pipeline は再レビュー依頼先をその人にし、回数の上限と目印は reviewer bot 起因のときだけ使う。

**Tech Stack:** Go（`mise exec go -- go test ./...`）

**Spec:** `docs/superpowers/specs/2026-12-11-fix-human-reviews-design.md`

## Global Constraints

- 自動の起動は「PR の作者が fixer」のときだけ（今のまま）
- 上限は `maxAutoRounds`（3）と `autoMark`（`<!-- fixbot:auto -->`）をそのまま使う
- 名前の比較は今までどおり `strings.EqualFold`

## Review Focus

- reviewer のログイン名の大文字小文字が違う（`Reviewer`）: bot 起因として上限を数える → Task 2 のテストで `RequestedBy: "Reviewer"` を使う
- fixer 自身が変更要求を出した: 無視する（自分で自分を往復させない） → Task 1
- 人の変更要求のとき、bot の分で上限に達していても直す → Task 2
- 人の変更要求で push しなかった: 再レビュー依頼なし、目印なし → Task 2

---

### Task 1: webhook で変更要求を出した人を載せる

**Files:**
- Modify: `internal/webhook/forgejo.go`（`Event`、`ParseForgejoFix`）
- Modify: `cmd/fixbot/main.go:116`（呼び出し）
- Test: `internal/webhook/assign_test.go`

**Interfaces:**
- Produces: `Event.RequestedBy string`（自動のときだけ入る。変更要求を出した人の login、payload の sender そのまま）。`ParseForgejoFix(eventHeader string, body []byte, fixer string) (Event, error)`（reviewer 引数を消す。sender の判定はもうしない）
- `Auto` は残す（`Auto == (RequestedBy != "")` だが、既存の読み手を変えないため）

- [ ] **Step 1: テストを直す/足す**
  - `TestParseForgejoFixRejected`: `ev.RequestedBy == "Reviewer"` も確かめる
  - 新 `TestParseForgejoFixRejectedByHuman`: sender を `someone` にした payload で `ev.Auto && ev.RequestedBy == "someone"`
  - `TestParseForgejoFixRejectedIgnored`: `"human reviewer"` ケースを消し、`"by fixer itself"`（sender を `fixer`）を足す
  - 全呼び出しから `"reviewer"` 引数を消す
- [ ] **Step 2:** `mise exec go -- go test ./internal/webhook/` → コンパイルエラー/FAIL
- [ ] **Step 3:** 実装。sender が fixer なら `ErrIgnored{Reason: "changes requested by fixer itself"}`。コメント（forgejo.go:27, :102）も「reviewer」→「誰か」に直す。`main.go` の呼び出しを合わせる
- [ ] **Step 4:** `mise exec go -- go test ./internal/webhook/ && mise exec go -- go build ./...` → PASS
- [ ] **Step 5:** commit `feat: 人の変更要求でも fixbot を自動で起動する`

### Task 2: pipeline の再レビュー依頼先と上限

**Files:**
- Modify: `internal/fix/pipeline.go`（`Handle`）
- Test: `internal/fix/pipeline_test.go`

**Interfaces:**
- Consumes: `ev.Auto`、`ev.RequestedBy`
- 判定: `byBot := strings.EqualFold(ev.RequestedBy, p.Reviewer)`。上限の確認と `autoMark` は `ev.Auto && byBot` のときだけ。push できたら `ev.RequestedBy` に `RequestReview`、コメントは `ev.RequestedBy + " に再レビューを依頼します。"`
- `Pipeline.Reviewer` のコメントを「bot の変更要求の回数を数えるのに使う」に直す

- [ ] **Step 1: テスト**
  - `runEvent` の `auto bool` を `requestedBy string` に変え、`Event{..., Auto: requestedBy != "", RequestedBy: requestedBy}`。既存の自動のテストは `"Reviewer"` を渡す（大文字小文字の確認を兼ねる）。`TestAutoPushesAndRequestsReview` の期待値は `f.reviewReq[0] == "Reviewer"`
  - 新 `TestHumanRequestPushesAndRequestsReviewFromHuman`: 上限ぶんの目印付きコメント（`TestAutoStopsAtLimit` と同じ existing）があり、`requestedBy="kaji"` → `a.calls==1`、`p.pushed` 1 件、`f.reviewReq == ["kaji"]`、コメントに `"kaji に再レビュー"` を含み `autoMark` を含まない、`f.unassign` は空
  - 新 `TestHumanRequestWithoutPushDoesNotRequestReview`: 変更なし（`Commit=""`）、`requestedBy="kaji"` → `f.reviewReq` 空、コメントに `autoMark` なし
- [ ] **Step 2:** `mise exec go -- go test ./internal/fix/` → FAIL
- [ ] **Step 3:** `Handle` を実装
- [ ] **Step 4:** `mise exec go -- go test ./... && mise exec go -- go vet ./...` → PASS
- [ ] **Step 5:** commit `feat: 人の変更要求で直したらその人に再レビューを依頼する`（spec と plan も含める）
