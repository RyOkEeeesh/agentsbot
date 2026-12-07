# reviewbot

Forgejo で `reviewer` がレビュアーに指定された PR を自動でレビューする bot。
diff の取得とレビューの投稿はプログラムが行い、エージェントにはレビューの判断だけをさせる。

現在は **最小版（手順 1・2）**: webhook を受けて署名を検証し、diff を取得して固定文のレビューを 1 件投稿する。
最初の追加行に、行番号の位置確認用の行コメントを 1 件付ける。

## 構成

```
cmd/reviewbot/      エントリポイント（HTTP サーバー・設定）
internal/webhook/   署名検証・イベントの正規化（review_requested かつ reviewer 指定のみ）
internal/forge/     Forgejo クライアント（PR 取得・diff 取得・レビュー投稿）
internal/prep/      diff の解析（新ファイル側の行番号・コメント可能な行の集合）
internal/queue/     ジョブの直列化（同じ PR の新しい依頼が来たら実行中のものをキャンセル）
internal/pipeline/  1 件の依頼の処理（途中で head が動いたらやり直す）
```

## 方針

- レビューは `APPROVED` か `REQUEST_CHANGES` で投稿する。指摘があれば変更を要求し、なければ承認する（軽い指摘は行コメントを付けたまま承認する）
  - Forgejo では `COMMENT` だとレビュー依頼が完了扱いにならず、再依頼の webhook も飛ばなくなるため
  - bot の承認をマージ条件に数えさせないよう、各リポジトリのブランチ保護で「承認を制限する」を有効にし、許可するユーザーに `reviewer` を入れない
- 再レビューは、人がレビューを再依頼したときだけ行う
- 同じ PR に新しい依頼が来たら、実行中のレビューはキャンセルしてやり直す。投稿の直前にも head_sha が変わっていないか確かめる
- 重複は配信 ID（`X-Forgejo-Delivery`）で判定する。同じ配信の再送は無視し、人が再依頼したときは head が同じでもレビューし直す（今はメモリ上で管理。再起動で消える）

## 設定（環境変数）

| 変数                       | 既定値                     | 説明                                                                          |
| -------------------------- | -------------------------- | ----------------------------------------------------------------------------- |
| `REVIEWBOT_FORGEJO_TOKEN`  | （必須）                   | `reviewer` ユーザーのトークン。scope は `read:repository`・`write:repository` |
| `REVIEWBOT_WEBHOOK_SECRET` | （必須）                   | webhook の secret（16 文字以上）                                              |
| `REVIEWBOT_LISTEN`         | `:8080`                    | 待ち受けアドレス                                                              |
| `REVIEWBOT_FORGEJO_URL`    | `https://forgejo.kaji.fyi` | Forgejo の URL                                                                |
| `REVIEWBOT_REVIEWER`       | `reviewer`                 | 反応するレビュアーのログイン名                                                |
| `REVIEWBOT_LOG_LEVEL`      | `info`                     | `debug` にすると無視した webhook も記録する                                   |

## Forgejo 側の設定

kaji-dev 組織の設定 → Webhooks → Forgejo で追加する。

- Target URL: `http://<reviewbot のホスト>:8080/webhook/forgejo`
- Secret: `REVIEWBOT_WEBHOOK_SECRET` と同じ値
- Trigger: カスタムイベント → 「Pull Request Review Request」だけ有効にする

## 開発

```sh
go test -race ./...
go vet ./...
go build ./cmd/reviewbot
```
