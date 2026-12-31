# LLM Wiki

複数ホストで動くエージェントが共有するための、LLM Wiki 型の知識ベースです。
[Karpathy の LLM Wiki](https://gist.github.com/karpathy/442a6bf555914893e9891c11519de94f) の
「生ソース / Wiki / スキーマ」と ingest・query・lint の考え方を、Go の単一バイナリで実装しています。

サーバーは LLM を呼びません。エージェントが MCP / REST 経由で Wiki を読み書きし、サーバーは
保存・検索・履歴・リンク・楽観ロック・監査・Lint を提供します。人間は WebUI から同じ Wiki を編集できます。

## 主な機能

- プロジェクト単位の Wiki。プロジェクトごとにスキーマ（規約とワークフロー）を持つ
- ページの作成・部分更新・論理削除・復元・履歴・差分・差し戻し
- `[[slug]]` / `[[slug|表示名]]` の Wiki リンク、バックリンク、旧 slug のエイリアス解決
- Bleve + Kagome による日本語・英語の全文検索（プロジェクト・種別・タグ・ページ/ソースで絞り込み）
- 不変の生ソース（UTF-8 テキストは検索対象、バイナリは保存・ダウンロードのみ）
- 追記専用ログ、自動生成の index / log、決定的な Lint
- 複数ページをまとめて適用する原子的バッチ更新（`wiki_apply_changes`）
- MCP（Streamable HTTP / stdio ブリッジ）、REST API、サーバーサイドレンダリングの WebUI
- 単一管理者アカウントと、プロジェクト単位の read/write 権限を持つエージェントトークン
- SQLite を正本とし、Bleve 索引は再構築可能。Markdown vault への一方向エクスポートとバックアップ

## 構成

```
エージェント（MCP HTTP / stdio / REST） ─┐
管理者ブラウザ（WebUI） ─────────────────┼─> Go サーバー
                                          │     └─ wiki.Service
                                          │          ├─ SQLite（正本・履歴・リンク・ログ・トークン）
                                          │          ├─ BLOB ストア（生ソース、SHA-256 で内容アドレス）
                                          │          ├─ search_outbox ─> Bleve 索引（再構築可能）
                                          │          └─ Markdown エクスポート（派生）
```

- **SQLite**: ページ本文、メタデータ、履歴、リンク、タグ、出典、ログ、トークン、セッション、検索 outbox。
- **BLOB ストア**: `data/blobs/<sha256先頭2文字>/<残り>`。生ソースは不変。
- **Bleve**: ローカルディスクの全文索引。消えても DB から再構築できる。
- **単一プロセス・単一ライター**: データディレクトリのロックで二重起動を防ぐ。HA や複数インスタンスは対象外。

## 必要環境

- Go 1.26 以上（依存ライブラリの要件）
- Linux（データディレクトリの排他ロックに `flock` を使用）
- 本番運用では HTTPS を終端するリバースプロキシ（Caddy / Nginx など）
- Docker で運用する場合は Docker Engine と Docker Compose v2（任意）

## クイックスタート

```sh
go build -buildvcs=false -o bin/llm-wiki ./cmd/llm-wiki

# 管理者を作成（パスワードを対話入力）
./bin/llm-wiki admin init --data-dir ./data --username admin

# プロジェクトを作成
./bin/llm-wiki project create --data-dir ./data \
  --slug demo --name "Demo Wiki" --description "共有メモリ"

# エージェント用トークンを作成（値は一度だけ表示）
./bin/llm-wiki token create --data-dir ./data \
  --name agent-host-a --grant demo:write

# サーバーを起動
./bin/llm-wiki serve --data-dir ./data \
  --listen 127.0.0.1:8080 --public-url http://127.0.0.1:8080
```

`admin init` / `project create` / `token create` / `reindex` / `export` / `backup` / `doctor` は
オフラインコマンドです。データディレクトリのロックを取得するため、サーバー起動中は実行できません。
サーバー起動中の管理操作は WebUI から行えます。

ブラウザで `http://127.0.0.1:8080` を開き、作成した管理者でログインします。
プロジェクトを作成すると、エージェント記憶向けの既定スキーマが投入されます。

## Docker Compose で起動

`compose.yaml` は単一の `llm-wiki` サービスを起動し、永続化が必要なファイルを
ホストの `./data` に bind マウントします（コンテナ内では `/data`）。

```sh
# 必要なら設定をコピーして編集
cp .env.example .env

docker compose build

# 初回のみ: 管理者・プロジェクト・エージェントトークンを作成
docker compose run --rm -it llm-wiki admin init --data-dir /data --username admin
docker compose run --rm llm-wiki project create --data-dir /data \
  --slug demo --name "Demo Wiki" --description "共有メモリ"
docker compose run --rm llm-wiki token create --data-dir /data \
  --name agent-host-a --grant demo:write

docker compose up -d
docker compose ps
curl http://127.0.0.1:8080/readyz
```

`docker compose up -d` の前に上記の初期化を済ませてください。`admin init` はパスワードを対話入力するため
`-it` が必要です。トークンは発行時に一度だけ表示されます。

### データと権限

- `./data` がそのままコンテナの `/data` になり、SQLite（`wiki.db`）、生ソース BLOB、
  Bleve 索引、バックアップ、エクスポートがここに保存されます。
- コンテナは起動時に root で `./data` の所有者を `PUID:PGID` に変更し、アプリ本体は
  `PUID:PGID` の非 root ユーザーとして実行します。既定は `1000:1000` です。
  ホストのユーザーと異なる場合は `.env` の `PUID` / `PGID` を `id -u` / `id -g` に合わせてください。
- `./data` は `.gitignore` で除外されています。

### Compose の設定

`.env.example` を `.env` にコピーして調整できます。主な変数:

| 変数 | 既定値 | 説明 |
|---|---|---|
| `LLM_WIKI_BIND` | `127.0.0.1` | ホスト側の公開アドレス。リバースプロキシ経由なら localhost のまま。直接公開するなら `0.0.0.0` |
| `LLM_WIKI_PORT` | `8080` | ホスト側の公開ポート |
| `LLM_WIKI_PUBLIC_URL` | `http://localhost:8080` | Secure Cookie 判定に使う公開 URL。HTTPS 終端時は `https://wiki.example.com` |
| `LLM_WIKI_MAX_UPLOAD_BYTES` | `10485760` | 生ソースの最大サイズ |
| `LLM_WIKI_SESSION_TTL` | `168h` | Web セッションの有効期間 |
| `PUID` / `PGID` | `1000` | `./data` の所有者とアプリの実行 UID/GID |

リバースプロキシを使う場合、既定ではホストの `127.0.0.1:8080` にだけ公開されます。
Caddy などから `127.0.0.1:8080` へ転送し、`LLM_WIKI_PUBLIC_URL` を HTTPS の URL に設定してください。
複数ホストから直接接続する場合は `LLM_WIKI_BIND=0.0.0.0` に変更し、`LLM_WIKI_PUBLIC_URL` も
実際にアクセスする URL に合わせてください。

### Compose でのオフライン操作

`backup` / `export` / `doctor` / `reindex` と管理者・トークン操作はデータディレクトリのロックを取得するため、
サーバー起動中は実行できません。Compose ではサービスを停止してから実行します。

```sh
docker compose stop llm-wiki
docker compose run --rm llm-wiki doctor --data-dir /data
docker compose run --rm llm-wiki backup --data-dir /data --out /data/backups/2026-12-30
docker compose run --rm llm-wiki export --data-dir /data --project demo --out /data/exports/vault
docker compose start llm-wiki
```

バックアップやエクスポートを `./data` の外に置きたい場合は、`compose.yaml` に追加の bind マウントを
定義するか、`docker compose cp` でホストへ取り出してください。サーバー起動中の管理操作
（プロジェクト作成、スキーマ編集、トークン発行・失効、パスワード変更）は WebUI から行えます。

## エージェントからの接続

### MCP Streamable HTTP

エンドポイントは `https://<host>/mcp` です。`Authorization: Bearer <token>` を付けます。
トークンはプロジェクトごとに `read` または `write` を付与します。

```json
{
  "mcpServers": {
    "llm-wiki": {
      "type": "http",
      "url": "https://wiki.example.com/mcp",
      "headers": {
        "Authorization": "Bearer llmw_..."
      }
    }
  }
}
```

### stdio ブリッジ

stdio しか扱えない MCP クライアント向けに、リモートの `/mcp` へ転送するブリッジがあります。

```sh
./bin/llm-wiki mcp-stdio --server https://wiki.example.com --token llmw_...
```

環境変数 `LLM_WIKI_SERVER` / `LLM_WIKI_TOKEN` でも指定できます。

### MCP ツール

| ツール | 種別 | 概要 |
|---|---|---|
| `wiki_list_projects` | 読取 | 権限のあるプロジェクトと統計 |
| `wiki_get_schema` | 読取 | スキーマ、規約、既存 type 一覧 |
| `wiki_search` | 読取 | ページ・テキストソースの全文検索 |
| `wiki_list_pages` | 読取 | ページ一覧（summary 付き、index の構造化版） |
| `wiki_get_page` | 読取 | 本文、メタデータ、リンク、バックリンク、出典、過去リビジョン |
| `wiki_get_source` | 読取 | 生ソースのメタデータとテキスト（offset / limit 対応） |
| `wiki_history` | 読取 | リビジョン一覧と本文差分 |
| `wiki_read_log` | 読取 | 追記専用ログ |
| `wiki_lint` | 読取 | 未解決リンク、孤立ページ、未参照ソースなどの検査 |
| `wiki_create_page` | 書込 | ページ作成（slug 省略時はタイトルから生成） |
| `wiki_update_page` | 書込 | `expected_revision` 必須の部分更新 |
| `wiki_delete_page` | 書込 | 理由付きの論理削除 |
| `wiki_restore_page` | 書込 | 論理削除の復元 |
| `wiki_apply_changes` | 書込 | 複数ページの作成・更新・削除とログ追記を原子的に適用 |
| `wiki_add_source` | 書込 | UTF-8 テキストの生ソース追加 |
| `wiki_append_log` | 書込 | `ingest` / `query` / `lint` / `edit` / `note` のログ追記 |

更新・削除・復元は `expected_revision` が必須です。競合時は `revision_conflict` と現在のリビジョン・内容が返り、
黙って上書きされません。一覧・検索・取得の詳細は MCP のスキーマ（`tools/list`）を参照してください。

### エージェント運用

プロジェクト作成時に投入されるスキーマが、エージェント向けの標準ワークフローを定義します。

- **起動時**: `wiki_list_projects` → `wiki_get_schema` → `wiki_search` / `wiki_list_pages` → `wiki_get_page`
- **ingest**: 必要なら生ソースを追加 → 関連ページを検索 → 新規作成・既存更新・リンク・ログを
  `wiki_apply_changes` で一括適用
- **query**: 検索してページを読み、ページ slug とソース ID を根拠に回答。再利用価値のある回答は
  `synthesis` ページとして保存
- **lint**: `wiki_lint` で候補を取得し、修正をバッチ適用してログに残す

スキーマは WebUI のプロジェクト設定から編集できます。秘密情報・認証情報・トークンは保存しないでください。

## REST API

`/api/v1` 配下に JSON API があります。認証は MCP と同じ Bearer トークンです。

| メソッド | パス | 概要 |
|---|---|---|
| GET | `/api/v1/projects` | 権限のあるプロジェクト一覧 |
| GET | `/api/v1/projects/{project}/schema` | スキーマ |
| GET | `/api/v1/projects/{project}/search?q=...&kind=page` | 検索 |
| GET | `/api/v1/projects/{project}/pages` | ページ一覧 |
| POST | `/api/v1/projects/{project}/pages` | ページ作成 |
| GET | `/api/v1/projects/{project}/pages/{ref}?revision=N` | ページ取得（旧 slug 可） |
| PATCH | `/api/v1/projects/{project}/pages/{ref}` | 部分更新（`expected_revision` 必須） |
| DELETE | `/api/v1/projects/{project}/pages/{ref}?expected_revision=N&reason=...` | 論理削除 |
| POST | `/api/v1/projects/{project}/pages/{ref}/restore` | 復元 |
| POST | `/api/v1/projects/{project}/pages/{ref}/revert` | 過去リビジョンへの差し戻し |
| GET | `/api/v1/projects/{project}/pages/{ref}/history?from=1&to=2` | 履歴・差分 |
| POST | `/api/v1/projects/{project}/changes` | 原子的バッチ更新 |
| GET/POST | `/api/v1/projects/{project}/sources` | ソース一覧・追加（JSON テキストまたは multipart） |
| GET | `/api/v1/projects/{project}/sources/{id}` | ソースメタデータ・テキスト |
| GET | `/api/v1/projects/{project}/sources/{id}/content` | ソース内容（テキストは text/plain、それ以外は添付） |
| GET/POST | `/api/v1/projects/{project}/log` | ログ一覧・追記 |
| GET | `/api/v1/projects/{project}/lint` | Lint |

エラーは `{"error":{"code":"...","message":"...","details":{...}}}` 形式です。
主なコード: `not_found`, `revision_conflict`, `slug_conflict`, `validation_error`, `forbidden`,
`unauthenticated`, `source_too_large`, `index_unavailable`。

## WebUI

- ログイン、プロジェクト一覧・作成
- プロジェクト index（type 別）、全文検索、ページ閲覧
- Markdown 編集（サーバー側プレビュー、出典選択、タグ、変更メモ）
- 履歴・差分・過去リビジョンへの差し戻し、論理削除・復元
- 生ソースのアップロード・閲覧・ダウンロード
- ログ閲覧・追記、Lint レポート、スキーマ編集、プロジェクト設定
- エージェントトークンの発行・失効、パスワード変更

WebUI は Go の `html/template` と最小限の JavaScript で構成し、Node.js のビルドは不要です。
Markdown の生 HTML は無効化し、CSP などのセキュリティヘッダを付与します。

## 検索

- Bleve v2 と [ikawaha/bleveplugin](https://github.com/ikawaha/bleveplugin) の日本語解析プラグインを使用します。
  `bleve-kagome-tokenizer` という名称の現行パッケージではなく、Kagome を Bleve v2 に組み込むこのプラグインが実体です。
- 日本語用アナライザー: Kagome IPA 辞書、`base_form`、`stop_tags`、日本語ストップワード、小文字化、NFKC 正規化。
- 英語用アナライザー: Bleve の英語アナライザー（小文字化・ストップワード・Porter ステミング）。
- タイトル・summary・本文を日本語用と英語用のフィールドに分けて索引し、検索時は両方を OR で問い合わせます。
  タイトル、summary、タグを本文より重み付けします。
- フィルタ: プロジェクト必須、`kind`（page/source）、type、タグ（すべて一致）、並び順（関連度/更新日時/タイトル）。
- クエリ: 空は不可。既定は全語一致、`match=any` で緩和。二重引用符はフレーズ検索。
- 更新は SQLite の outbox に記録し、Bleve に反映します。検索前に outbox を同期フラッシュするため、
  書き込み直後の検索で反映漏れが起きにくい設計です。索引に失敗した場合、検索は 503 を返し、書き込みは保持されます。
- 索引のマッピング版が変わった場合や索引が欠損した場合は、起動時または `llm-wiki reindex` で再構築します。

### インデックスの再構築

```sh
./bin/llm-wiki reindex --data-dir ./data
```

## データとバックアップ

データディレクトリの構成:

```
data/
  wiki.db                  SQLite（正本）
  blobs/                   生ソース BLOB
  search.bleve/            Bleve 索引（再構築可能）
  search.bleve.mapping-version
  llm-wiki.lock
```

Docker Compose では、このデータディレクトリがホストの `./data` に bind されます。

バックアップはサーバー停止中に実行します。SQLite の一貫したスナップショットと BLOB を保存し、
Bleve 索引は含めません。

```sh
./bin/llm-wiki backup --data-dir ./data --out ./backup/2026-12-30
```

復元:

```sh
# サーバーを停止してから
rm -f ./data/wiki.db-wal ./data/wiki.db-shm
cp ./backup/2026-12-30/wiki.db ./data/wiki.db
rm -rf ./data/blobs
cp -r ./backup/2026-12-30/blobs ./data/blobs
./bin/llm-wiki reindex --data-dir ./data
./bin/llm-wiki doctor --data-dir ./data
```

`doctor` は SQLite の整合性、欠損 BLOB、未処理の検索 outbox、索引の件数差を検査します。

## Markdown エクスポート

読み取り専用の Markdown vault を出力します。SQLite が正本であり、書き戻しはしません。

```sh
./bin/llm-wiki export --data-dir ./data --project demo --out ./vault
```

`pages/<slug>.md`（frontmatter 付き）、`index.md`、`log.md`、`schema.md`、`raw/` を出力します。
Wiki リンクは現在の slug に解決して Markdown リンクに変換します。

## 運用

### リバースプロキシと TLS

サーバーは既定で `127.0.0.1:8080` にバインドします。HTTPS はリバースプロキシで終端し、
`--public-url https://wiki.example.com` を指定するとセッション Cookie に `Secure` が付きます。

Caddy の例:

```
wiki.example.com {
  reverse_proxy 127.0.0.1:8080
}
```

### 設定

フラグと環境変数:

| フラグ | 環境変数 | 既定値 |
|---|---|---|
| `--data-dir` | `LLM_WIKI_DATA_DIR` | `./data` |
| `--listen` | `LLM_WIKI_LISTEN` | `127.0.0.1:8080` |
| `--public-url` | `LLM_WIKI_PUBLIC_URL` | `http://localhost:8080` |
| `--max-upload-bytes` | `LLM_WIKI_MAX_UPLOAD_BYTES` | `10485760` (10 MiB) |
| `--session-ttl` | `LLM_WIKI_SESSION_TTL` | `168h` |

ヘルスチェックは `/healthz`（プロセス生存）と `/readyz`（DB と検索索引）です。

### 制限値

- ページ本文: 1 MiB
- 生ソース: 既定 10 MiB（`--max-upload-bytes` で変更可）
- タイトル: 200 文字、summary: 500 文字、タグ: 20 個（各 50 文字）
- 検索結果: 既定 20 件、最大 100 件
- ログ本文: 64 KiB

## 開発

```sh
go test ./...
go test -race ./internal/wiki ./internal/integration ./internal/ops
go vet ./...
```

テストは一時ディレクトリに実際の SQLite・Bleve 索引・HTTP サーバーを起動して検証します。
MCP の HTTP / stdio ブリッジ、WebUI のログイン・編集・競合表示、REST、バックアップ復元も含みます。

主なパッケージ:

```
cmd/llm-wiki/          サーバー、管理 CLI、stdio ブリッジ
internal/wiki/         ドメインサービス（ページ、履歴、リンク、ソース、ログ、Lint、バッチ）
internal/search/       Bleve マッピング・検索・再構築
internal/store/        SQLite とマイグレーション
internal/auth/         管理者、セッション、トークン
internal/markdown/     Markdown 描画、Wiki リンク抽出、差分
internal/httpapi/      REST API、認証ミドルウェア、セキュリティヘッダ
internal/mcp/          MCP サーバー、stdio ブリッジ
internal/tools/        MCP ツール定義
internal/web/          WebUI（テンプレート、ハンドラ、静的ファイル）
internal/export/       Markdown vault 出力
internal/ops/          backup / doctor
Dockerfile             マルチステージビルド
compose.yaml           Docker Compose 定義
docker-entrypoint.sh   データ所有者の調整と非 root 実行
```

## 現時点の制約

- 単一管理者・単一インスタンス。複数ユーザー、ロール、OIDC/SSO、ページ単位 ACL は対象外。
- サーバー側 LLM による自動要約・自動 ingest・ベクトル検索は対象外。LLM 処理は接続エージェントが行う。
- オフライン編集、Git 双方向同期、複数インスタンスの HA は対象外。
- URL 取得、PDF・画像・音声のテキスト抽出は対象外。バイナリは保存・ダウンロードのみ。
- ページは論理削除で、履歴と内容は保持される。物理削除・保持期限は対象外。
- 秘密情報の検出・マスキングは行わない。保存しない運用を前提とする。
- 検索の対象は日本語と英語を主対象とする。他の言語は保証しない。

## 参考

- [karpathy/llm-wiki.md](https://gist.github.com/karpathy/442a6bf555914893e9891c11519de94f)
- [ikawaha/bleveplugin](https://github.com/ikawaha/bleveplugin)
- [Model Context Protocol Go SDK](https://github.com/modelcontextprotocol/go-sdk)
