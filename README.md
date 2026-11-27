# Utakata

Utakata（泡沫）は、アカウント登録なしで1ファイルを期限付きの URL で共有できるセルフホスト型サービスです。

共有データは、ファイルシステム上の `STORAGE_ROOT` に保存します。永続ストレージの選択とマウントは運用環境側で行います。

## Docker Compose で起動する

リポジトリのルートで実行し、ブラウザーで `http://127.0.0.1:8080` を開きます。

```sh
docker compose up --build -d
```

共有データは、コンテナの `/data` にマウントされる Docker の名前付きボリュームに保存されます。`docker compose down` で停止したあとも、次回の起動で同じデータを利用できます。

公開ポートは `UTAKATA_PORT` で変更できます。この Compose 設定では、アップロードの最大時間は15分、掃除の猶予時間は2時間です。`UPLOAD_TIMEOUT` と `GC_GRACE_PERIOD` で上書きできます。

## Go で直接起動する

Go 1.25 以上が必要です。リポジトリのルートで以下を実行してください。

```powershell
$env:LISTEN_ADDR = '127.0.0.1:8080'
$env:UPLOAD_TIMEOUT = '15m'
$env:GC_GRACE_PERIOD = '2h'
go run .
```

ブラウザーで `http://127.0.0.1:8080` を開きます。ファイルと有効期限の日時を指定すると、`/{token}` 形式の共有 URL が発行されます。有効期限はブラウザーのタイムゾーンで入力します。削除パスワードを設定する場合は4文字以上を指定してください。

- 保存先は既定で、起動時のカレントディレクトリ直下の `data/` です。`STORAGE_ROOT` で読み書き可能な保存先に変更できます。`BASE_URL` には、利用者に表示する公開 URL のオリジンを設定できます。
- `UPLOAD_TIMEOUT` と `GC_GRACE_PERIOD` は起動時に指定します。上記はローカルで試すための例です。`GC_GRACE_PERIOD` は `UPLOAD_TIMEOUT` より十分長く設定してください。
- `MAX_FILE_SIZE` と `MAX_REQUEST_SIZE` はバイト単位です。この実装の暫定値はそれぞれ 32 MiB と 33 MiB です。フォームの有効期限の初期値と公開時点からの上限は `DEFAULT_TTL` と `MAX_TTL`、掃除周期は `GC_INTERVAL` で変更できます。

サービス仕様と実行環境の条件は [SPEC.md](SPEC.md) を参照してください。

## ライセンス

[MIT License](LICENSE)
