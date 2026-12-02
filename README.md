# 泡沫 - Utakata

Utakata は、アカウント登録不要で、一時的なファイル共有が可能なセルフホスト型サービスです。

![Demo](demo/video.webp)

| 原則 | 方針 |
| --- | --- |
| Accountless | 共有 URL を知っていればログインせずに閲覧・ダウンロードできます。 |
| Databaseless | ファイルとメタデータをファイルシステムに保存し、独立したデータベースなしで動作します。 |
| Ephemeral | すべての共有に有効期限があり、期限に達した時点で新規アクセスを止めます。 |
| Hard Delete | 期限切れや手動削除時は保存先から物理削除します。 |
| Single Binary | Web UI を含むアプリケーション全体を単一の実行ファイルとして配布できます。 |
| Minimal Dependencies | Go の標準ライブラリを優先し、外部依存を必要最小限に抑えます。 |

## Quickstart

[環境に応じたバイナリ](https://github.com/oshinko/utakata-proto/releases/latest)を入手してください。

Linux の場合、次の手順でサーバーを起動し、ブラウザーで `http://127.0.0.1:8080` を開きます。

```sh
arch=amd64
binary="utakata-linux-$arch"
curl -fL -o utakata "https://github.com/oshinko/utakata-proto/releases/latest/download/$binary"
chmod +x utakata
./utakata
```

Docker の場合、バイナリの入手は不要です。

```sh
docker run \
  --rm \
  --name utakata \
  -p 127.0.0.1:8080:8080 \
  -v utakata_data:/data \
  osh1nko/utakata-proto:latest
```

## 起動

### Docker Compose で起動する

リポジトリのルートで実行し、ブラウザーで `http://127.0.0.1:8080` を開きます。

```sh
docker compose up -d
```

共有データは、コンテナの `/data` にマウントされる Docker の名前付きボリュームに保存されます。`docker compose down` で停止したあとも、次回の起動で同じデータを利用できます。

公開ポートは `UTAKATA_PORT` で変更できます。コンテナの設定は [環境変数](#環境変数) を参照してください。

### Go で直接起動する

Go 1.27.4 以上が必要です。リポジトリのルートで以下を実行してください。

```sh
export LISTEN_ADDR="127.0.0.1:8080"
go run .
```

ブラウザーで `http://127.0.0.1:8080` を開き、ファイルと有効期限を指定して共有 URL を作成します。

### systemd で起動する

Linux ホストで、[GitHub Releases](https://github.com/oshinko/utakata-proto/releases/latest) の最新版から実行ファイルをインストールします。`arch` をホストに合わせて `amd64`、`arm64`、`386` のいずれかに変更してください。

```sh
arch=amd64
binary="utakata-linux-$arch"
curl -fL -o "$binary" "https://github.com/oshinko/utakata-proto/releases/latest/download/$binary" &&
  sudo install -m 0755 "$binary" /usr/local/bin/utakata &&
  rm $binary
```

systemd ユニットを配置し、サービスを有効にします。

```sh
sudo install -m 0644 /dev/stdin /etc/systemd/system/utakata.service <<'EOF'
[Unit]
Description=Utakata file sharing
After=network.target

[Service]
Type=exec
DynamicUser=yes
StateDirectory=utakata
StateDirectoryMode=0700
Environment=LISTEN_ADDR=:8080
Environment=DATA_DIR=/var/lib/utakata
ExecStart=/usr/local/bin/utakata
Restart=on-failure

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload
sudo systemctl enable --now utakata.service
```

この例では、Utakata がすべてのネットワークインターフェースのポート 8080 で待ち受けます。同じホストからアクセスするには、ブラウザーで `http://127.0.0.1:8080` を開きます。systemd が実行ユーザーと保存先の `/var/lib/utakata` を用意します。環境変数を変更する場合は、`sudo systemctl edit utakata.service` で `[Service]` の設定を上書きし、サービスを再起動します。

## 運用

共有データは、Utakata から読み書きできるファイルシステム上の `DATA_DIR` に保存します。永続ストレージの選択とマウントは運用環境で行い、保存先を Web から直接公開しないでください。Utakata は HTTP で待ち受けます。HTTPS で公開する場合はリバースプロキシで TLS を終端します。表示する共有 URL のオリジンは `BASE_URL` で指定できます。

共有 URL のパスには共有トークンを、セッション Cookie の値にはセッショントークンを使います。どちらも発行ごとに生成した32バイトの乱数をパディングなしの Base64URL にした43文字です。`DATA_DIR` 直下に、その32バイトの SHA-256 を小文字の16進数にした名前でディレクトリを作ります。`metadata.json` の `schema` は共有が `share/v0`、セッションが `session/v0` です。共有だけが実データを `content` に保存し、どちらも `expiresAt` に基づいて掃除します。

ダウンロードは添付ファイルとして配信します。共有 URL の漏えいを防ぐため、アクセス時に参照元 URL の送信を抑え、Utakata 本体のログに Token や削除パスワードを記録しません。リバースプロキシを使う場合は、アクセスログの設定によって Token を含むリクエストパスが記録されることがあります。匿名利用による負荷を抑えるため、アップロードの頻度と同時実行数、削除の試行回数に上限を設けます。

### アップロードユーザーを設定する

`utakata hash-password` を実行し、出力された `Password` をアップロードユーザーに渡します。`Hash` の値をアップロードユーザー ID と対応づけ、`users.json` に保存します。

```json
{
  "alice": "<Hash の値>"
}
```

`USERS_FILE` にファイルのパスを指定して起動します。未指定ならアップロードは従来どおり公開されます。任意のパスワードを登録する場合は、`utakata hash-password --stdin` に1行を渡します。15文字以上かつ256バイト以下の UTF-8 を受け取り、ハッシュだけを返します。

アップロードユーザーを削除したり、パスワードを作り直したりする場合は、更新済みの設定ファイルに置き換えます。再起動は不要です。削除またはハッシュを変更したアップロードユーザーのセッションは、次のアクセスから使えなくなります。ファイルを読み取れないか解析できない間は、ログインとアップロードを拒否します。発行済みの共有 URL は引き続き使えます。

セッションは `DATA_DIR` 内に保存するため、同じ保存先で再起動すれば期限まで使えます。公開環境では、HTTPS を終端するリバースプロキシにだけ Utakata の待受ポートへの接続を許可してください。プロキシは `X-Forwarded-Proto` を実際の接続方式で上書きします。Utakata は `X-Forwarded-Proto: https` を受け取ると HTTPS 経由と判定し、セッション Cookie に `Secure` を付けます。

セッション Cookie の名前は、HTTPS では `__Host-utakata-session`、HTTP では `utakata-session` です。

Compose では、アップロードユーザー設定ファイルの親ディレクトリを読み取り専用でマウントし、`USERS_FILE` にコンテナ内のパスを指定します。コンテナの実行ユーザーが設定ファイルを読み取れるようにしてください。

### 環境変数

サーバーは起動時に設定を読み込みます。表の既定値は、Utakata を直接起動して変数を指定しなかった場合の値です。

| 環境変数 | 既定値 | 用途 |
| --- | --- | --- |
| `APP_NAME` | `Utakata` | ブラウザーのタブと画面上部に表示するサービス名。空欄の場合は既定値を使います。 |
| `LISTEN_ADDR` | `:8080` | HTTP の待受アドレス。ローカル接続に限定する例は `127.0.0.1:8080`。 |
| `BASE_URL` | 未指定 | 共有 URL の HTTP(S) オリジン（例 `https://share.example.com`）。未指定時は、受信したリクエストの `Host` と TLS の有無で決まります。 |
| `DATA_DIR` | `data` | 共有データとセッションの保存先ディレクトリ。相対パスは起動時のカレントディレクトリが基準。 |
| `MAX_FILE_SIZE` | `1073741824`（1 GiB） | ファイルのサイズ上限（バイト）。 |
| `UPLOAD_REQUEST_OVERHEAD` | `1048576`（1 MiB） | アップロードフォームの付加データに確保する容量（バイト）。 |
| `DEFAULT_TTL` | `24h` | アップロード画面を開いてから、入力欄の初期有効期限までの期間。 |
| `MAX_TTL` | `168h` | 共有の作成日時から有効期限までの最大期間。 |
| `MAX_CONCURRENT_UPLOADS` | `4` | プロセス全体で同時に処理するアップロード数の上限（正の整数）。枠が埋まると、待機せず `429 Too Many Requests` を返します。 |
| `UPLOAD_TIMEOUT` | `15m` | Utakata がアップロードを受け付けてから、ファイルを受信・保存し、共有を作成するまでの制限時間。データを受信しても期限は延長されません。 |
| `GC_GRACE_PERIOD` | `2h` | 未公開・削除途中のデータを回収するまでの猶予時間。 |
| `GC_INTERVAL` | `1h` | 掃除の周期。 |
| `USERS_FILE` | 未指定 | アップロードユーザー ID とパスワードハッシュを記載した JSON ファイルのパス。指定するとアップロード認証が有効になります。 |
| `SESSION_TTL` | `8h` | ログインしてからセッションが失効するまでの期間。 |
| `LOG_LEVEL` | `info` | ログレベル。`debug`、`info`、`warn`、`error` を指定できます。 |

サイズはバイト単位の正の整数、時間は `15m` や `2h` のような正の期間で指定します。アップロードの HTTP リクエスト本文全体の上限は `MAX_FILE_SIZE` と `UPLOAD_REQUEST_OVERHEAD` の合計です。`DEFAULT_TTL` は `MAX_TTL` 以下にします。`GC_GRACE_PERIOD` は `UPLOAD_TIMEOUT` より長い値が必要です。

起動例ではアップロードと掃除の既定値を使います。Compose では `APP_NAME`、`MAX_CONCURRENT_UPLOADS`、`UPLOAD_TIMEOUT`、`GC_GRACE_PERIOD`、`USERS_FILE`、`SESSION_TTL`、`BASE_URL` をホスト側で指定できます。ほかの設定を渡すには [compose.yaml](compose.yaml) の `environment` に追加します。

## リリースと配布

リリースタグには `vX.Y.Z` 形式を使います。プレリリースでは `vX.Y.Z-rc.1` のようなサフィックス付きの形式も使えます。先頭の `v` を除いたバージョンを `<version>` に指定し、配布するコミットにタグを付けて GitHub に push します。

```sh
version="<version>"
git tag "v$version"
git push origin "v$version"
```

GitHub Actions の **Release** が成功したら、GitHub の **Releases** で下書きを開きます。自動生成されたリリースノートと添付ファイル（実行ファイル、`LICENSE`、`SHA256SUMS`）を確認し、**Publish release** を押して公開します。配布用の `LICENSE` には Utakata と Go のライセンスを収録しています。

| OS | アーキテクチャ | ファイル名 |
| -- | --- | --- |
| Linux | `amd64`、`arm64`、`386` | `utakata-linux-{arch}` |
| Windows | `amd64`、`arm64`、`386` | `utakata-windows-{arch}.exe` |
| macOS | `amd64`、`arm64` | `utakata-darwin-{arch}` |

Linux や macOS では、ダウンロードしたファイルに `chmod +x utakata-linux-amd64` のように実行権限を付けて使います。

実行ファイルに `--version` を付けると、ビルド時に埋め込まれたバージョンを表示します。配布バイナリとコンテナイメージでは Release タグの先頭の `v` を除いた値を表示し、バージョンを指定しないローカルビルドでは `dev` を表示します。

### コンテナイメージの配布

Release を手動で公開すると、**Publish container image** が Linux amd64・arm64 のイメージを Docker Hub に配布します。配布に成功すると、対応アーキテクチャと取得コマンドがリリースノートに追記されます。イメージタグには、Release タグの先頭の `v` を除いたバージョンと、GitHub Actions の実行番号・短縮コミット SHA を含む `<version>-gh<run-number>.g<short-sha>` 形式の追加タグを使います。完全なコミット SHA はイメージの OCI ラベルで確認できます。

サフィックスのない `vX.Y.Z` を通常のリリースとして公開すると、`v0.0.6` のような 0 系でも `latest` を更新します。サフィックス付きタグや GitHub でプレリリースに指定したリリースでは `latest` を更新しません。

初回は Docker Hub に公開リポジトリ `osh1nko/utakata-proto` を用意します。GitHub Actions の変数 `DOCKERHUB_USERNAME` に Docker Hub のユーザー名を、シークレット `DOCKERHUB_TOKEN` に push 権限のあるアクセストークンを設定します。

起動するには、配布済みのイメージタグを `<version>` に指定します。

```sh
version="<version>"
docker run -d --name utakata \
  -p 127.0.0.1:8080:8080 -v utakata_data:/data \
  "osh1nko/utakata-proto:$version"
```
