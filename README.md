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

```sh
export LISTEN_ADDR='127.0.0.1:8080'
export UPLOAD_TIMEOUT='15m'
export GC_GRACE_PERIOD='2h'
go run .
```

ブラウザーで `http://127.0.0.1:8080` を開きます。ファイルと有効期限の日時を指定すると、`/{token}` 形式の共有 URL が発行されます。有効期限はブラウザーのタイムゾーンで入力します。削除パスワードを設定する場合は4文字以上を指定してください。

- 保存先は既定で、起動時のカレントディレクトリ直下の `data/` です。`STORAGE_ROOT` で読み書き可能な保存先に変更できます。`BASE_URL` には、利用者に表示する公開 URL のオリジンを設定できます。
- `UPLOAD_TIMEOUT` と `GC_GRACE_PERIOD` は起動時に指定します。上記はローカルで試すための例です。`GC_GRACE_PERIOD` は `UPLOAD_TIMEOUT` より十分長く設定してください。
- `MAX_FILE_SIZE` と `MAX_REQUEST_SIZE` はバイト単位です。この実装の暫定値はそれぞれ 32 MiB と 33 MiB です。フォームの有効期限の初期値と公開時点からの上限は `DEFAULT_TTL` と `MAX_TTL`、掃除周期は `GC_INTERVAL` で変更できます。

## systemd で起動する

Linux ホストで実行するための [systemd ユニット例](deploy/utakata.service) です。リポジトリのルートでビルドし、バイナリとユニットを配置します。

```sh
go build -o utakata .
sudo install -m 0755 utakata /usr/local/bin/utakata
sudo install -m 0644 deploy/utakata.service /etc/systemd/system/utakata.service
sudo systemctl daemon-reload
sudo systemctl enable --now utakata.service
```

この例では `http://127.0.0.1:8080` で待ち受けます。systemd が実行ユーザーと保存先の `/var/lib/utakata` を用意します。環境変数を変更する場合は、`sudo systemctl edit utakata.service` で `[Service]` の設定を上書きし、サービスを再起動します。

サービス仕様と実行環境の条件は [SPEC.md](SPEC.md) を参照してください。

## GitHub Releases で配布する

リリースするバージョンを先頭の `v` を付けずに `<version>` に指定します。配布するコミットにタグを付けて GitHub に push します。

```sh
version='<version>'
git tag "v$version"
git push origin "v$version"
```

GitHub Actions の **Release** が成功したら、GitHub の **Releases** で下書きを開きます。自動生成されたリリースノートと添付ファイル（実行ファイル、`LICENSE`、`SHA256SUMS`）を確認し、**Publish release** を押して公開します。配布用の `LICENSE` には Utakata と Go のライセンスを収録しています。

| OS | アーキテクチャ | ファイル名 |
|---|---|---|
| Linux | `amd64`、`arm64`、`386` | `utakata-linux-{arch}` |
| Windows | `amd64`、`arm64`、`386` | `utakata-windows-{arch}.exe` |
| macOS | `amd64`、`arm64` | `utakata-darwin-{arch}` |

Linux や macOS では、ダウンロードしたファイルに `chmod +x utakata-linux-amd64` のように実行権限を付けて使います。

実行ファイルに `--version` を付けると、ビルド時に埋め込まれたバージョンを表示します。配布バイナリとコンテナイメージでは Release タグの先頭の `v` を除いた値を表示し、バージョンを指定しないローカルビルドでは `dev` を表示します。

### コンテナイメージを使う

Release を手動で公開すると、**Publish container image** が Linux amd64・arm64 のイメージを GitHub Container Registry に配布します。イメージタグには、Release タグの先頭の `v` を除いたバージョンと、GitHub Actions の実行番号・短縮コミット SHA を含む `<version>-gh<run-number>.g<short-sha>` 形式の追加タグを使います。完全なコミット SHA はイメージの OCI ラベルで確認できます。

初回は GitHub の **Packages** で公開範囲を設定し、ログインなしの取得を許可する場合は **Public** を選びます。

起動するには、配布済みのイメージタグを `<version>` に指定します。

```sh
version='<version>'
docker run -d --name utakata \
  -p 127.0.0.1:8080:8080 -v utakata_data:/data \
  -e UPLOAD_TIMEOUT=15m -e GC_GRACE_PERIOD=2h \
  ghcr.io/oshinko/utakata:"$version"
```

## ライセンス

[MIT License](LICENSE)
