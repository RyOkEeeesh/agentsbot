# 自動修正 bot とリポジトリ改名（設計メモ）

状態: 承認済み（2026-12-09）。同日、修正役を Claude Code の Sonnet に変更（ユーザー決定、下の「権限」）

進める順番: 改名 → 修正 bot → 実装 bot（2026-12-09 ユーザー決定）

## 目的

レビュー指摘の修正を、人の合図 1 つで任せる。あとで自動実装 bot も足す。

- やる: 修正 bot（`fixbot`）の追加、リポジトリ名を `agentsbot` に変更
- やらない: 自動実装 bot（`implbot`、別の設計メモにする）、自動マージ、テストの実行
- 2026-12-09 追加（ユーザー決定）: `agent` が作った PR に `reviewer` が変更要求を付けたら、自動で直して再レビューを依頼する（下の「自動の往復」）
- 失敗とみなす: 人が push した変更を壊す、指定の PR のブランチ以外に push する、今のレビューが止まる

## 方式

| 案 | 内容 | 結果 |
|---|---|---|
| A | reviewbot のプロセスに足す | 不採用。修正側の再起動や障害でレビューも止まる |
| **B** | 1 リポジトリに入口を分け、別々に常駐する | **採用（ユーザー決定）** |
| C | Forgejo Actions で動かす | 不採用。Orca で様子が見えず、流用も少ない |

```
cmd/reviewbot/  :8080  Forgejo ユーザー reviewer（今のまま）
cmd/fixbot/     :8081  Forgejo ユーザー fixer
cmd/implbot/    :8082  Forgejo ユーザー implementer（今回は作らない）
internal/       共有
```

3 つとも `orca` ユーザーで動くので、分かれるのは障害と設定だけ。トークンは互いに読める。

## 改名

変えるのはリポジトリ名だけ。レビュー bot の名前（バイナリ・ユニット・`REVIEWBOT_*`・設定とログの場所・`reviewbot.kaji.fyi`・`reviewer`）は変えない。

進行中のブランチ（今は issue #20 の `fix/issue-20-review-dir`）をすべてマージしてから、修正 bot より先に、単独の PR で行う。

- Forgejo のリポジトリ名（組織 webhook は変更不要）
- `go.mod` の module と import、README、ユニットの `Documentation=`
- remote の URL、ローカルのディレクトリ名
- Orca のリポジトリ登録名（bot は Forgejo と同じ名前で探すので、ずれるとこのリポジトリのレビューが失敗する）
- Claude のメモリ（ディレクトリ名がパスから決まるので移す）

## 修正 bot の動き

1. 人が PR の担当者に `fixer` を追加する
2. webhook を検証し、open で draft でない PR だけ受ける。fork からの PR は断る
3. `forge.ListReviews` で過去のレビュー本文と行コメントを取り、`Resolved` のものを除く。対象がなければ、その旨をコメントして終わる
4. head に `.fix` があれば、起動せずに断る（結果の置き場所なので、消すと削除が差分に出る）
5. PR の head から Orca のワークスペースを作り、エージェントに修正させる
6. エージェントは編集して `.fix/result.json`（直した内容、直さなかった指摘と理由）を書くだけ
7. プログラムが commit し（`.fix/` は含めない）、PR の head ブランチに push する（force はしない）
8. 結果を PR にコメントし、`fixer` を担当者から外す（もう一度追加すればやり直せる）

担当者の追加で頼んだときの再レビューは人が依頼する。

### 自動の往復（2026-12-09 ユーザー決定）

修正 bot の Forgejo ユーザーは `fixer` ではなく `agent`（`FIXBOT_FIXER=agent`）。

1. `agent` が作った PR に、`reviewer`（`FIXBOT_REVIEWER`）が変更要求を付けたら（`X-Forgejo-Event: pull_request_rejected`）、担当者の追加なしで上の 3〜8 を行う。人の PR や人の変更要求では動かない
2. push したら、`reviewer` に再レビューを依頼する。承認されれば終わり、また変更要求なら 1 に戻る
3. 自動の修正は 1 つの PR につき 3 回まで。回数は、自動のときに付けたコメントの目印（`<!-- fixbot:auto -->`）を数える。上限に達したら「人に任せる」とコメントして止める
4. 変更がない・push しなかった・失敗したときは再レビューを頼まない（reviewer は bot のコメントを読まないので、同じ指摘が返るだけ）

運用: `agent` の PR を出したセッションは、変更要求への対応を fixbot に任せて手を出さない（同時に直すと、後から push した側が拒否される）。


### push の前の確認

次のどれかに当たったら push せず、理由をコメントする。

- 途中で head が動いた（やり直さない。人の push を優先する）
- head ブランチが default ブランチ
- `.forgejo/` `.gitea/` `.github/`、agy の設定フォルダ（`.agents` など）、`.claude/`、`.mcp.json` を変更している（どの階層でも。名前そのものの symlink も含む）
- 変更がない

エージェントが触ったワークスペースで git を動かすので、hooks は無効にし（`core.hooksPath=/dev/null`）、git ディレクトリはエージェント起動前に控えたものを指定する。

### 失敗したとき

タイムアウト・結果なし・push 失敗は、PR にコメントして担当者を外す。ワークスペースは今と同じく必ず消す。

## 権限（受け入れるリスク）

修正役は Claude Code の Sonnet（`claude -p --model sonnet`）で動かす（2026-12-09 ユーザー決定）。レビュー役は agy のまま。

| 案 | 内容 | 結果 |
|---|---|---|
| 1 | レビュー役と同じ agy の設定（モデルだけ替えられる） | 2026-12-09 にいったん採用し、Claude Code にしたいとのことで置き換え |
| **B1** | Claude Code。シェルを渡さず、ファイルの道具をワークスペースの中に閉じ込める | **採用** |
| B2 | Claude Code のサンドボックスでシェルも使わせる | 不採用。bubblewrap と socat が入っておらず sudo もない。テストを実行しないのでシェルは要らない |

起動: `claude -p --model sonnet --restricted --safe-mode --strict-mcp-config --tools Read,Grep,Glob,Edit,Write --permission-mode acceptEdits --permission-prompts none --no-session-persistence '<prompt>' < /dev/null`（作業ディレクトリはワークスペース）

- `--restricted`: シェルと WebFetch を外し、ファイルの道具を作業ディレクトリの中に閉じ込める。user・project・local の設定ファイルを読まない
- `--safe-mode`: CLAUDE.md・skills・プラグイン・hooks・MCP などを読まない
- `--strict-mcp-config`: PR の `.mcp.json` を読まない
- `--permission-prompts none`: 確認が要る操作は待たずに拒否する

2026-12-09 に手元で確かめたこと（claude 2.1.339）: ワークスペースの編集と新規作成は通る。外のファイルの読み書きと grep、外を指す symlink（ファイル・ディレクトリ）を経由した読み取りは拒否される。PR の `.claude/settings.json` の hooks、`.mcp.json` の MCP、`CLAUDE.md` の指示は動かない。live テスト（`internal/fix/claude_live_test.go`）にして、claude を更新したら流す。

受け入れるリスク:

- 対象は kaji-dev の private リポジトリで、身内が書いた PR だけ
- PR の本文やレビューの文章による指示の乗っ取りは防げない。被害はワークスペースの中の編集に限られ、push の前の確認と人のレビューで止める

## 共有するもの

- `webhook` の署名検証、`queue`、`forge`、Orca のワークスペース作成・起動・待機・削除
- `runner/orca.go` の `Review` はレビュー専用の形（fetch → `worktree create` → `cleanWorkspace` → 設定ファイル → `terminal create` → `wait` → `remove`）なので、ワークスペース作成・起動・待機・削除を分けて両方から使う
- 過去のレビューの取得は `forge.ListReviews`（#17 でマージ済み、行コメントの `Resolved` 付き）

## 配置

`deploy/fixbot.service`、`~/.config/fixbot/env`（`FIXBOT_*`）、`fixbot.kaji.fyi` → `192.168.0.203:8081`（DNS・Caddy・ファイアウォール）、組織 webhook を 1 つ追加（PR の担当者変更だけ）、Forgejo ユーザー `fixer`（repository と issue の読み書き）。

## テスト

- `webhook`: 担当者が `fixer` の追加だけ受ける。自分で外したときは反応しない
- push の前の確認: 上の条件ごとに push しない（一時リポジトリで）
- 指摘の収集: resolve 済みを除く
- 既存のレビューのテストがそのまま通る

## 実装の最初に確かめること

1. 担当者を追加したときの webhook の形が、組織 webhook で届くか
2. `fixer` が push できるか（組織の権限とブランチ保護）
3. Claude Code の制限が効くか（上の「権限」。確認済み、live テストあり）

（行コメントの resolve 済みが取れることは #17 で確認済み）

## 実装者に任せること

パッケージの分け方、プロンプトの文面、commit メッセージ、タイムアウトの既定値。
