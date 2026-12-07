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

| 変数                       | 既定値                     | 説明                                                    |
| -------------------------- | -------------------------- | ------------------------------------------------------- |
| `REVIEWBOT_FORGEJO_TOKEN`  | （必須）                   | `reviewer` ユーザーのトークン（権限は下の「トークン」） |
| `REVIEWBOT_WEBHOOK_SECRET` | （必須）                   | webhook の secret（16 文字以上）                        |
| `REVIEWBOT_LISTEN`         | `:8080`                    | 待ち受けアドレス                                        |
| `REVIEWBOT_FORGEJO_URL`    | `https://forgejo.kaji.fyi` | Forgejo の URL                                          |
| `REVIEWBOT_REVIEWER`       | `reviewer`                 | 反応するレビュアーのログイン名                          |
| `REVIEWBOT_LOG_LEVEL`      | `info`                     | `debug` にすると無視した webhook も記録する             |

## 配置

```
Forgejo ─webhook─▶ Caddy (192.168.0.201, reviewbot.kaji.fyi) ─▶ reviewbot (192.168.0.203:8080)
```

bot の 8080 番は、ファイアウォールで Caddy（192.168.0.201）からの通信だけ通す。

### 起動

設定は `.env`（git 管理外）に書き、読み込んでから起動する。

```sh
go build -o reviewbot ./cmd/reviewbot
set -a && . ./.env && set +a && ./reviewbot
```

`.env` の例:

```sh
REVIEWBOT_FORGEJO_TOKEN=...    # reviewer のトークン
REVIEWBOT_WEBHOOK_SECRET=...   # openssl rand -hex 24 などで作る
```

### Caddy

`reviewbot.kaji.fyi` を bot に転送する。外に出すのは `/webhook/` だけにする。

```caddy
@reviewbot host reviewbot.kaji.fyi
handle @reviewbot {
    handle /webhook/* {
        reverse_proxy 192.168.0.203:8080
    }
    respond 404
}
```

設定を変えたら `caddy reload`（または `systemctl reload caddy`）で反映する。再起動は不要。

## Forgejo 側の設定

### webhook の送り先の許可（`app.ini`）

Forgejo は既定で外部の IP にしか webhook を送らない（`ALLOWED_HOST_LIST = external`）。
`reviewbot.kaji.fyi` はプライベート IP（Caddy の 192.168.0.201）に解決されるので、`app.ini` で許可する。

```ini
[webhook]
ALLOWED_HOST_LIST = external,192.168.0.201
```

変更したら Forgejo を再起動する。反映されたかはサイト管理 → 設定（`/admin/config`）の Webhook の項目で確かめられる。

### 組織の webhook

kaji-dev 組織の設定 → Webhooks → Forgejo で追加する（組織のオーナーのみ）。

- Target URL: `https://reviewbot.kaji.fyi/webhook/forgejo`
- Secret: `REVIEWBOT_WEBHOOK_SECRET` と同じ値
- Trigger: カスタムイベント → 「Pull Request Review Request」だけ有効にする

### トークン

| アカウント | 用途                         | 権限                                                                                         |
| ---------- | ---------------------------- | -------------------------------------------------------------------------------------------- |
| `reviewer` | bot が PR を読みレビューする | リポジトリと組織へのアクセス: すべて／repository: 読み取りと書き込み／それ以外: アクセスなし |

## 動作確認

```sh
curl https://reviewbot.kaji.fyi/webhook/forgejo -X POST -d '{}'   # 署名がないので 401 が返れば bot まで届いている
```

PR のレビュアーに `reviewer` を指定すると、固定文のレビューと位置確認用の行コメントが 1 件付く。
`REVIEWBOT_LOG_LEVEL=debug` にすると、無視した webhook の理由もログに出る。

## 開発

```sh
go test -race ./...
go vet ./...
go build ./cmd/reviewbot
```
