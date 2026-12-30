# agentsbot

Forgejo の PR を扱う bot をまとめたリポジトリ。レビュー bot（`reviewbot`）と修正 bot（`fixbot`、下の「fixbot」）が別々に常駐する。

## reviewbot

Forgejo で `reviewer` がレビュアーに指定された PR を自動でレビューする bot。
diff の取得とレビューの投稿はプログラムが行い、エージェントにはレビューの判断だけをさせる。

現在は **手順 1〜5**: webhook を受けて署名を検証し、diff を取得・前処理して、Orca の端末で動かす agy（antigravity。使えないときは Claude Code）にレビューさせ、結果を投稿する。
再レビューでは過去のレビューと返信を渡し、前の指摘が直ったかを確かめる（下の「再レビュー」）。

## 構成

```
cmd/reviewbot/      エントリポイント（HTTP サーバー・設定）
cmd/fixbot/         修正 bot のエントリポイント
internal/webhook/   署名検証・イベントの正規化（review_requested かつ reviewer 指定、または fixer の担当者への追加）
internal/forge/     Forgejo クライアント（PR 取得・diff 取得・過去のレビュー取得・レビュー投稿）
internal/prep/      diff の解析・除外・行番号付きの本文・サイズ上限
internal/runner/    エージェントにレビューを頼み、結果の JSON を受け取る（Orca 経由）
internal/queue/     ジョブの並列実行（別の PR は REVIEWBOT_WORKERS・FIXBOT_WORKERS 本まで並列、同じ PR は直列。同じ PR の新しい依頼が来たら、reviewbot は実行中のものをキャンセルし、fixbot は終わるのを待つ）
internal/pipeline/  1 件の依頼の処理（途中で head が動いたらやり直す）
internal/status/    今なにをしているか（実行中・待ち・最近の結果）を持ち、JSON と SSE で返す
internal/fix/       修正 bot の処理（直す指摘の選び出し・commit・push 前の確認・push）
```

## 方針

- レビューは `APPROVED` か `REQUEST_CHANGES` で投稿する。新規の指摘か未解消の指摘が 1 つでもあれば変更を要求し、どちらもない（LGTM）ときだけ承認する
  - Forgejo では `COMMENT` だとレビュー依頼が完了扱いにならず、再依頼の webhook も飛ばなくなるため
  - bot の承認をマージ条件に数えさせないよう、各リポジトリのブランチ保護で「承認を制限する」を有効にし、許可するユーザーに `reviewer` を入れない
- 再レビューは、人がレビューを再依頼したときだけ行う
- 同じ PR に新しい依頼が来たら、実行中のレビューはキャンセルしてやり直す。投稿の直前にも head_sha が変わっていないか確かめる
- エージェントに渡す diff は前処理する（下の「diff の前処理」）
- 重複は配信 ID（`X-Forgejo-Delivery`）で判定する。同じ配信の再送は無視し、人が再依頼したときは head が同じでもレビューし直す（今はメモリ上で管理。再起動で消える）

## 設定（環境変数）

| 変数                       | 既定値                     | 説明                                                    |
| -------------------------- | -------------------------- | ------------------------------------------------------- |
| `REVIEWBOT_FORGEJO_TOKEN`  | （必須）                   | `reviewer` ユーザーのトークン（権限は下の「トークン」） |
| `REVIEWBOT_FORGEJO_PASSWORD` | （空）                   | `reviewer` のログインのパスワード。直った指摘のスレッドを解決するのに使う（下の「再レビュー」）。空なら解決しない |
| `REVIEWBOT_WEBHOOK_SECRET` | （必須）                   | webhook の secret（16 文字以上）                        |
| `REVIEWBOT_LISTEN`         | `:8080`                    | 待ち受けアドレス                                        |
| `REVIEWBOT_FORGEJO_URL`    | `https://forgejo.kaji.fyi` | Forgejo の URL                                          |
| `REVIEWBOT_REVIEWER`       | `reviewer`                 | 反応するレビュアーのログイン名                          |
| `REVIEWBOT_LOG_LEVEL`      | `info`                     | `debug` にすると無視した webhook も記録する             |
| `REVIEWBOT_ORCA_BIN`       | `orca`                     | orca コマンド（systemd のユニットでは絶対パスを指定）   |
| `REVIEWBOT_MODEL`          | （エージェントの既定）     | モデル（`agy models` で一覧）。ユニットでは `gemini-helium-high` |
| `REVIEWBOT_CLAUDE_BIN`     | `claude`                   | フォールバックに使う Claude Code（systemd のユニットでは絶対パスを指定） |
| `REVIEWBOT_FALLBACK_MODEL` | `claude-sonnet-5-6`        | agy が結果を書かずに終了したときに使う Claude Code の `--model`（空文字で無効） |
| `REVIEWBOT_FALLBACK_EFFORT` | `medium`                  | フォールバックの `--effort`                             |
| `REVIEWBOT_REVIEW_TIMEOUT` | `20m`                      | エージェント 1 回の起動にかけてよい時間（フォールバックすると agy と claude で別々に数える） |
| `REVIEWBOT_WORKERS`        | `1`                        | 同時にレビューする PR の数（同じ PR は常に 1 件ずつ）。CPU に合わせて決める |
| `REVIEWBOT_AUTO_AUTHORS`   | （空）                     | 依頼なしで、PR を開いた時点でレビューする作者のログイン名（カンマ区切り）。webhook に「Pull Request」イベントが要る |
| `REVIEWBOT_EXCLUDE`        | （下の既定のパターン）     | 組み込みの除外パターン（カンマ区切り）。指定すると既定を置き換える。空文字なら既定では何も外さない |
| `REVIEWBOT_MAX_DIFF_BYTES` | `204800`（200KB）          | 本文に載せる diff の上限（行番号付きの本文のバイト数）  |
| `REVIEWBOT_MAX_FILES`      | `100`                      | 本文に載せるファイル数の上限                            |

### エージェント（Orca）

レビューの判断は、Orca の端末で動かす agy にさせる（結果を書かずに終わったときは Claude Code。下の箇条書き）。1 件ごとに次のように動く。

1. Orca に登録したリポジトリ（Forgejo と**同じ名前**で登録しておく）で `git fetch origin refs/pull/<番号>/head`
2. `orca worktree create` で PR の head からワークスペースを作る。setup（`pnpm install` など）は走らせない。PR を `--reference` で紐付ける
3. 材料（PR の説明・コミット一覧・前処理した diff・依存の変更・過去のレビュー）を `.review/input.md` に書き、`orca terminal create` で権限を絞った `agy -p` を起動する
4. エージェントが `.review/result.json` に書いた JSON（`verdict` / `summary` / `comments` / `unresolved` / `resolved`）を読む
5. 終わったら（失敗・キャンセル・タイムアウトでも）`orca worktree rm` でワークスペースを消す

- ワークスペースは Orca の画面で、そのリポジトリのプロジェクトの下に `review-<repo>-<番号>-<head>-<時刻>`（claude は `review-claude-…`）として出る。端末には agy か claude の出力（1 行 1 つの JSON、`--output-format stream-json`）がそのまま流れる。同じものを `.review/usage.jsonl` にも書き、使用トークンを読む
- 観点は Claude Code の pr-review-toolkit に合わせる（バグ・型設計／エラー処理・セキュリティ／テスト／簡素化・ドキュメント）。指摘には 🔴 Critical / 🟡 Warning / 🔵 Suggestion を付ける。プロンプトは `internal/runner/runner.go` の `Input`
- 🔴 / 🟡 / 🔵 のどれかがあれば `request_changes`（変更を要求）、指摘も未解消もなければ承認として投稿する
- agy が結果を書かずに終わったら（利用制限・起動の失敗も含む）、タイムアウトを待たずに打ち切る。終了はシェルが `.review/exit` に書く
- そのときは新しいワークスペース（`review-claude-…`）を作り、Claude Code でレビューし直す。道具は Read・Grep・Glob・Write だけで、シェルはなく、ワークスペースの外は読めない。下の「権限」は agy の分
- 結果が読めなければ（JSON が壊れているなど）、1 回だけ最初からレビューし直す。2 回目も読めなければ失敗にする（ログに残るだけなので、人が再依頼する）
- diff に出ていない行への指摘は行コメントにできないので、総評の後ろに書く
- `orca agent launch` は権限の指定を渡せないので、`terminal create` でコマンドを実行している

#### 権限

kaji-dev は private で PR を書くのは身内だけ、という前提の制限。**外部の人の PR を受けるなら、別ユーザーやコンテナでの隔離が先に必要**。

- コマンドはサンドボックス内だけ（grep は使える）。ネットワークと git は使えない。サンドボックスの外での実行は拒否される
- 読む道具は、ホーム直下のドットで始まるもの全部（`~/.config` `~/.ssh` `~/.fj-reviewer` など）と `~/projects` を読み書きできない。それ以外の場所は読めるが、ワークスペースの外には書けない。`/tmp` も読み書きできない
- Web アクセスと MCP は拒否する
- PR の `.agents` `.agent` `_agents` `_agent` は起動前に消す（中の hooks や MCP のコマンドが、制限の外で実行されるため）
- 設定はレビューごとに `--settings` で渡す。普段使う agy の設定は変えない（`internal/runner/agy.go`）

agy を更新したら、制限がまだ効くかを実機で確かめる（ダミーデータを使う。数分かかる）:

```sh
go test -tags live -run Live -v ./internal/runner
```

### 再レビュー

過去のレビュー本文と行コメント（人の返信を含む）を取得して渡す。取得に失敗したらレビューしない。会話タブのコメントは渡さない。上限は合計 100KB で、超えたら古いレビューから落とす。

エージェントは bot の前の指摘を次のように扱う。人の指摘は判断の材料にするだけで、承認は止めない。

| 状態 | 扱い |
|---|---|
| コードが直っている | 解消。スレッドを解決する |
| 直っておらず、返信がない／返信の理由が妥当でない | 未解消。総評に一覧で出し、変更を要求する（行コメントは出し直さない） |
| 理由の返信があり妥当 | 取り下げ。スレッドを解決する |
| 「後で直す」「別の PR でやる」という返信 | 保留。🔴 でも承認を止めない |
| 人が resolve した | 終わり |

解決するのは bot が始めたスレッドだけで、レビューの投稿の後に行う。Forgejo の API には解決がなく、画面と同じルート（`/<owner>/<repo>/issues/resolve_conversation`）はトークンを受け付けないので、`REVIEWBOT_FORGEJO_PASSWORD` でログインして呼ぶ。

- `reviewer` の 2 段階認証は無効にしておく
- 公開 API ではないので、Forgejo の更新で動かなくなることがある。失敗してもレビューは投稿済みで、ログに `resolve comments` の警告が残る

### diff の前処理

エージェントには、diff を次のように整えてから渡す。

1. 除外パターンに一致するファイルとバイナリを外す。旧パス・新パスのどちらかが除外されれば外す
2. 残りを diff の順に本文へ詰める。上限（バイト数・ファイル数）に入らないファイルは飛ばして次を試す
3. 本文の各行には新ファイル側の行番号を付ける（行コメントの位置をそのまま書けるように）。削除されたファイルは見出しだけ載せる

外したファイルは総評に理由付きで一覧にする。エージェントは checkout から読めるので、必要ならそちらを見る。

### 依存の変更（lock ファイルの要約）

除外した lock ファイルのうち `pnpm-lock.yaml` と `go.sum` は、生の差分の代わりに依存の変更一覧を作ってエージェントに渡す。
PR の分岐点（`merge_base`）と head の lock ファイルを取ってきて比べる（どの階層にあっても対象）。

```
=== pnpm-lock.yaml (依存の変更: 追加 1・更新 1・削除 1・⚠ 中身だけ変更 1) ===
⚠ バージョンは同じまま中身（integrity / ハッシュ）が変わった:
- tslib 2.6.0
追加:
- zod 3.23.8
更新:
- drizzle-orm 0.33.0 → 0.36.1（直接）
削除:
- lodash 4.17.21（直接）
```

- マニフェストに差分が出ない変更（間接依存や、範囲指定の中での更新）も拾う
- バージョンが同じまま integrity やハッシュだけ変わったものは、改ざんの疑いとして先頭に出す（件数の上限でも切らない）
- `（直接）` は pnpm の `importers` に載っている直接の依存。`go.sum` では区別しない
- 1 ファイルにつき 200 件まで載せ、残りは「ほか N 件」にする
- 取得や解析に失敗したら「要約できませんでした」と書いてレビューは続ける
- `.reviewbotignore` で `!pnpm-lock.yaml` のように除外を取り消すと、要約ではなく生の差分を載せる

### 除外パターン

既定ではロックファイルだけを外す。`package.json` や `go.mod` などのマニフェストは外さないので、依存の変更はそちらで見える。

```
*.lock  *.lockb  package-lock.json  pnpm-lock.yaml  go.sum
```

生成物などリポジトリごとに外したいものは、リポジトリのルートに `.reviewbotignore` を置いて書く。既定の後ろに足される。

```gitignore
# 生成物
drizzle/
src/paraglide/
# 既定の除外を取り消す
!go.sum
```

- `.reviewbotignore` は PR の **base 側**から読む。PR の中で書き換えても、その PR には効かない（変更を自分で外せないようにするため）。マージ後の PR から効く
- `REVIEWBOT_EXCLUDE` を指定すると、組み込みの既定を置き換える（`.reviewbotignore` はその後ろに足される）

パターンは `.gitignore` と同じ要領で当てる（`**` は使えない）。

- 一致した最後のパターンで決まる。`!` で始まるパターンは、それより前のパターンでの除外を取り消す
- `vendor/` のように末尾が `/` ならディレクトリに一致し、その下がすべて対象になる
- `src/paraglide/` のように途中に `/` があればリポジトリのルートから当てる。なければどの階層にも当てる
- `*` `?` `[...]` は `/` をまたがない

## 配置

```
Forgejo ─webhook─▶ Caddy (192.168.0.201, reviewbot.kaji.fyi) ─▶ reviewbot (192.168.0.203:8080)
```

bot の 8080 番は、ファイアウォールで Caddy（192.168.0.201）からの通信だけ通す。

### 手元での起動

設定は `.env`（git 管理外）に書き、読み込んでから起動する。常駐させるときは下の「常駐化」を使う。

```sh
go build -o reviewbot ./cmd/reviewbot
set -a && . ./.env && set +a && ./reviewbot
```

`.env` の例:

```sh
REVIEWBOT_FORGEJO_TOKEN=...    # reviewer のトークン
REVIEWBOT_WEBHOOK_SECRET=...   # openssl rand -hex 24 などで作る
```

### 常駐化（systemd のユーザーサービス）

192.168.0.203 の `orca` ユーザーのサービスとして動かす（sudo なし）。linger を有効にしてあるので、ログインしていなくても起動時に立ち上がる。
ユニットファイルは `deploy/reviewbot.service`。

| もの         | 置き場所                                     |
| ------------ | -------------------------------------------- |
| バイナリ     | `~/.local/bin/reviewbot`                     |
| 設定         | `~/.config/reviewbot/env`（`.env` と同じ書式、権限 600） |
| ユニット     | `~/.config/systemd/user/reviewbot.service`   |
| ログ         | `~/.local/state/reviewbot/reviewbot.log`     |

初回:

```sh
export XDG_RUNTIME_DIR=/run/user/$(id -u)   # シェルによっては未設定で systemctl --user が繋がらない
loginctl enable-linger                      # 済んでいれば不要（loginctl show-user $USER -p Linger）
mkdir -p ~/.local/bin ~/.config/reviewbot ~/.config/systemd/user ~/.local/state/reviewbot
install -m 600 .env ~/.config/reviewbot/env
cp deploy/reviewbot.service ~/.config/systemd/user/
go build -o ~/.local/bin/reviewbot ./cmd/reviewbot
systemctl --user daemon-reload
systemctl --user enable --now reviewbot
```

更新（main をマージした後）:

```sh
go build -o ~/.local/bin/reviewbot ./cmd/reviewbot
systemctl --user restart reviewbot
```

状態とログ:

```sh
systemctl --user status reviewbot
tail -f ~/.local/state/reviewbot/reviewbot.log
```

- 停止・再起動では実行中のレビューをキャンセルしてから終わる。キャンセルされた依頼は人が再依頼すればやり直せる
- ログはこのユーザーが journal を読めないためファイルに出している。ローテートはまだしていない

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

PR のレビュアーに `reviewer` を指定すると、Orca に `review-<repo>-<番号>-…` のワークスペースができて agy がレビューし、数分でレビューが付く（ワークスペースは終わると消える）。
`REVIEWBOT_LOG_LEVEL=debug` にすると、無視した webhook の理由もログに出る。

## fixbot

PR の担当者に `fixer`（`FIXBOT_FIXER`。kaji-dev では `agent`）を追加すると、未解消のレビューの指摘をエージェントに直させ、PR の head ブランチに push する。
終わったら（直せなかったとき・断ったときも）結果を PR にコメントし、担当者から外す。もう一度追加すればやり直せる。このときの再レビューは人が依頼する。

自動の往復: `fixer` が作った PR に誰か（`fixer` 自身を除く。`reviewer` でも人でも）が変更要求を付けると、担当者の追加なしで直して push し、変更要求を出した人に再レビューを依頼する。`reviewer` の変更要求で push しなかったときは再レビューを頼まずに止まる。人の変更要求のときは、push しなくても（もう直っている・直せなかったなど）結果を見てもらうために再レビューを依頼する。人の PR では動かない。
PR に `no-fix` ラベルを付けておくと、この自動の修正をしない（レビューは今までどおり付く）。人と相談しながら詰めている PR に使う。担当者に `fixer` を追加したとき（`fixer` が担当者に入ったままの変更要求を含む）はラベルがあっても直し、自動の修正の途中で付けたときは push しない。
`reviewer`（`FIXBOT_REVIEWER`）の変更要求で直すのは続けて 3 回まで（コメントの目印 `<!-- fixbot:auto 回数 head の SHA -->` で数える）。この自動の修正以外で head が動いたら（人の push、base の取り込み、担当者の追加や人の変更要求での修正）、新しい変更とみなして 0 から数え直す。人の変更要求は 1 回ずつ人が出すので数えない（bot の分が 3 回に達していても直す）。`FIXBOT_REVIEWER` が reviewbot の `REVIEWBOT_REVIEWER` とずれると bot の変更要求を人のものとして扱い、上限なしで往復し続けるので、必ず揃える（`reviewer` 以外の bot に変更要求を出させないのも同じ理由）。
前の修正が待機中のうちに変更要求が続けて届いたとき、修正は未解消の指摘をまとめて直すが、再レビューを依頼するのは最後に届いた変更要求の人だけ。
`fixer` の PR を出したエージェントのセッションは、変更要求への対応を fixbot に任せて手を出さない（同時に直すと、後から push した側が拒否される）。

- 直す対象: resolve されていない行コメント（スレッドのどれかが resolve 済みなら除く）と、承認以外のレビューの本文（`FIXBOT_REVIEWER` の本文は最新だけ。未解消の指摘は毎回書き直されるため）
- 断るもの: draft・closed の PR、fork からの PR、head ブランチが default ブランチの PR、head に `.fix` がある PR
- エージェントは Claude Code（既定は Sonnet 5.6・effort high）。シェルは渡さず、ファイルの道具（Read・Grep・Glob・Edit・Write）をワークスペースの中に閉じ込め、PR に入った設定・hooks・MCP・CLAUDE.md は読まない（`--restricted --safe-mode --strict-mcp-config`）。編集と `.fix/result.json` を書くだけで、commit と push はプログラムが行う（hooks は動かさず、force はしない）
- 利用制限・認証切れなどで Claude Code が結果を書かずに終了したときは、新しいワークスペースを作り直して agy（既定は `gemini-helium-high`、reviewbot と同じサンドボックスと権限の制限）へフォールバックする。PR に agy の設定フォルダ（`.agents` など）がある場合は agy を起動せず断る
- claude を更新したら `go test -tags live -run Live -v ./internal/fix` で制限を確かめ直す
- push しないとき: 変更がない、`.forgejo/` `.gitea/` `.github/` `.claude/` `.mcp.json` や agy の設定フォルダを変更した、修正の間に head が動いた（人の push を優先し、やり直さない）
- 修正中に別の人を担当者に足しても、実行中の修正は止めない

### push 前の確認（`.fixbot-check`）

リポジトリのルートに `.fixbot-check` を置くと、エージェントが直したあと commit・push の前に、そのコマンドをワークスペースで順に走らせる（1 行 1 コマンド、`sh -c`。`#` と空行は無視）。

```sh
pnpm install --frozen-lockfile --ignore-scripts
pnpm typecheck
```

- 落ちたら出力（末尾 8KB）を `.fix/check.log` に書いて同じワークスペースのエージェントに直させ、確認し直す。2 回直させても通らなければ push せず、出力を PR にコメントする
- 落ちたときに、確認コマンドが `.claude/` や `.github/` など修正役が触れないファイル（追跡中のもの）を書き換えていたら、直させずに止め、そのファイル名を PR にコメントする
- `.fixbot-check` は PR の **base 側**から読む（PR やエージェントはコマンドを書き換えられない）。なければ確認しない。エージェントが何も変えなかったときも走らせない
- 環境変数は `PATH`・`HOME`・`CI=1` だけ渡す（fixbot のトークンは見せない）。ただし PR のコード（設定ファイルや依存パッケージ）は orca ユーザーの権限で動く。private で PR を書くのが身内だけなので受け入れている
- 確認コマンドが作った・変えたファイルは commit に入れない（ignore されたもの、`node_modules` などは残す）
- 時間はエージェントと合わせて `FIXBOT_TIMEOUT` の中に収める

### 設定（環境変数）

| 変数 | 既定 | 内容 |
|---|---|---|
| `FIXBOT_LISTEN` | `:8081` | |
| `FIXBOT_FORGEJO_URL` | `https://forgejo.kaji.fyi` | API と push の宛先 |
| `FIXBOT_FORGEJO_TOKEN` | （必須） | `fixer` のトークン（repository と issue の読み書き） |
| `FIXBOT_WEBHOOK_SECRET` | （必須、16 文字以上） | |
| `FIXBOT_FIXER` | `fixer` | bot のログイン名。commit の author にもなる |
| `FIXBOT_REVIEWER` | `reviewer` | レビュー bot のログイン名。この bot の変更要求で続けて直す回数だけ 3 回までに抑える。`REVIEWBOT_REVIEWER` と揃える |
| `FIXBOT_ORCA_BIN` | `orca` | |
| `FIXBOT_CLAUDE_BIN` | `claude` | |
| `FIXBOT_MODEL` | `claude-sonnet-5-6` | claude の `--model` |
| `FIXBOT_EFFORT` | `high` | claude の `--effort`（low・medium・high・xhigh・max） |
| `FIXBOT_FALLBACK_MODEL` | `gemini-helium-high` | claude が結果を書かずに終了したときにフォールバックする agy の `--model`（空文字で無効） |
| `FIXBOT_TIMEOUT` | `30m` | 1 件の修正にかけてよい時間 |
| `FIXBOT_WORKERS` | `1` | 同時に直す PR の数（同じ PR は常に 1 件ずつ）。`.fixbot-check` も同時に走るので、CPU とメモリに合わせて決める |
| `FIXBOT_LOG_LEVEL` | `info` | |

### 配置

| もの | 場所 |
|---|---|
| バイナリ | `~/.local/bin/fixbot` |
| 設定 | `~/.config/fixbot/env`（権限 600） |
| ユニット | `~/.config/systemd/user/fixbot.service`（`deploy/fixbot.service`） |
| ログ | `~/.local/state/fixbot/fixbot.log` |
| 受け口 | `fixbot.kaji.fyi` → `192.168.0.203:8081`（DNS・Caddy・ファイアウォール） |

```sh
mkdir -p ~/.local/bin ~/.config/fixbot ~/.config/systemd/user ~/.local/state/fixbot
install -m 600 fixbot.env ~/.config/fixbot/env
cp deploy/fixbot.service ~/.config/systemd/user/
go build -o ~/.local/bin/fixbot ./cmd/fixbot
export XDG_RUNTIME_DIR=/run/user/999
systemctl --user daemon-reload
systemctl --user enable --now fixbot
```

Forgejo では、組織の webhook を 1 つ足す（送り先 `https://fixbot.kaji.fyi/webhook/forgejo`、シークレットは `FIXBOT_WEBHOOK_SECRET`、トリガーはカスタムイベントで「Pull Request Assigned」と「Pull Request Reviewed」）。
`fixer` には、対象のリポジトリへの書き込み（push・コメント・担当者の変更・レビューの依頼）が要る。

## 状態の API

reviewbot（8080）と fixbot（8081）は、今なにをしているかを同じ形で返す。画面は別のリポジトリで作る。

- `GET /status`: 今の状態の JSON
- `GET /status/events`: SSE。つないだ直後と状態が変わるたびに、`/status` と同じ JSON をまるごと `data:` で送る。変化がなければ 15 秒ごとに `: ping`

```json
{
  "bot": "fixbot",
  "workers": 1,
  "now": "2026-12-20T03:00:40Z",
  "running": [
    {
      "repo": "kaji-dev/kakebo", "number": 283, "title": "日付の入力", "url": "https://forgejo.kaji.fyi/kaji-dev/kakebo/pulls/283",
      "trigger": {"kind": "changes_requested", "by": "reviewer", "round": 2, "maxRounds": 3},
      "queuedAt": "2026-12-20T03:00:00Z", "startedAt": "2026-12-20T03:00:00Z",
      "stage": "check", "retry": 1, "maxRetries": 2, "agent": "claude", "hasCheck": true,
      "findings": [{"path": "src/date.ts", "line": 42, "author": "reviewer", "text": "🔴 Critical: 月末で日付がずれる"}],
      "usage": {"input": 1921, "cacheRead": 11896, "output": 91}
    }
  ],
  "waiting": [
    {
      "repo": "kaji-dev/kakebo", "number": 289, "title": "確認を CI とそろえる", "url": "https://forgejo.kaji.fyi/kaji-dev/kakebo/pulls/289",
      "trigger": {"kind": "assigned", "by": "kaji"}, "queuedAt": "2026-12-20T03:00:30Z"
    }
  ],
  "recent": [
    {
      "repo": "kaji-dev/kakebo", "number": 240, "title": "明細の行", "url": "https://forgejo.kaji.fyi/kaji-dev/kakebo/pulls/240",
      "trigger": {"kind": "assigned", "by": "kaji"},
      "queuedAt": "2026-12-20T02:50:00Z", "startedAt": "2026-12-20T02:50:00Z", "finishedAt": "2026-12-20T02:51:30Z",
      "stage": "reply", "agent": "claude",
      "findings": [{"path": "src/Row.tsx", "line": 12, "author": "reviewer", "text": "🟡 Warning: 見出しがない"}],
      "result": {"kind": "pushed", "commit": "cffce0035d35c40e3a9c1980e666783308dec511"}
    }
  ]
}
```

| 項目 | 値 |
|---|---|
| `trigger.kind` | `opened`（PR を作った）・`review_requested`・`changes_requested`・`assigned`。`by` は webhook を起こした人。fixbot も手元のセッションも `agent` なので、どちらかは分からない。`round` は reviewer bot の変更要求で自動に直すときだけ |
| `stage` | レビュー: `prepare` → `ai` → `post`。修正: `prepare` → `ai` → `check`（`hasCheck` のとき）→ `push` → `reply`。やり直すと前に戻り、`retry` が増える |
| `viewpoint` | レビュー中の観点 1〜4（`input.md` の「レビューの観点」の番号）。AI の自己申告なので、出ないことも順番が前後することもある |
| `agent` | レビュー・修正をしている AI（`claude` か `agy`）。reviewbot は `agy`、fixbot は `claude` で始め、切り替わるともう一方になる |
| `usage` | 使用トークン。実行中は途中の数で、AI が終わると合計になる。`input` はキャッシュに書いた分を含み、キャッシュから読んだ分（`cacheRead`）を含まない。`output` は思考の分を含む。やり直しとフォールバックの分も足す。時間切れや壊れた結果で終わった起動は、途中までの数になる |
| `result.kind` | `approved`・`changes_requested`（`comments` が件数。直っていない前の指摘も数える）・`pushed`（`commit`）・`not_pushed`・`failed`・`canceled`。`text` は push しなかった理由かエラー |

- `running` は始まった順、`waiting` は走る順、`recent` は新しい順で 50 件まで。メモリだけなので、再起動で消える（ログには残る。使用トークンも `review posted` と `fix finished` の `tokens.*` に出る）
- 値が空や 0 の項目は出ない（`title`・`url`・`trigger.by` と `usage` の中は、空や 0 でも出る）。時刻は RFC 3339 で、小数の秒と時差が付くことがある。経過時間は自分の時計ではなく `now` と比べる
- 文言は画面側が持つ。`title`・`text` は人や AI が書いた文章なので、HTML として扱わない

ログインはなく、private リポジトリの指摘が出るので、**家のネットワークの外に出さない**。`reviewbot.kaji.fyi` と `fixbot.kaji.fyi` は `/webhook/` だけのままにし、画面用のホスト名（DNS は 192.168.0.201）を分ける。画面と同じホスト名に置くので、CORS の設定は要らない。

```caddy
@bots host bots.kaji.fyi
handle @bots {
    @reviewbotStatus path /api/reviewbot/status /api/reviewbot/status/events
    handle @reviewbotStatus {
        uri strip_prefix /api/reviewbot
        reverse_proxy 192.168.0.203:8080
    }
    @fixbotStatus path /api/fixbot/status /api/fixbot/status/events
    handle @fixbotStatus {
        uri strip_prefix /api/fixbot
        reverse_proxy 192.168.0.203:8081
    }
    respond 404
}
```

## 開発

```sh
go test -race ./...
go vet ./...
go build ./cmd/reviewbot
```
