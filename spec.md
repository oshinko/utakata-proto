# ミニマルファイル共有サービス OSS

| 項目 | 基本方針 |
| -- | ---- |
| アカウント | 不要 |
| 認証 | 原則不要 |
| ファイル共有 | ランダムな文字列を含むURL |
| 共有単位 | 単一ファイルまたはディレクトリツリー |
| 保存期間 | 有限 |
| 自動削除 | あり |
| 手動削除 | 削除パスワードによる |
| データベース | 原則不要 |
| 永続化 | ファイルシステムまたはオブジェクトストレージ |
| 配布形態 | 単一バイナリ・コンテナイメージ |
| ソースコード | OSS |

## 類似サービスとの比較

| 機能 | ギガファイル便 | Box | 本サービス |
| -- | ------- | --- | ----- |
| アカウント | 原則不要 | 原則必要 | 不要 |
| ファイルの保存 | 一時的 | 永続的 | 一時的 |
| ダウンロードURLの発行 | あり | あり | あり |
| 自動削除 | 基本機能 | 任意 | 基本機能 |
| フォルダ管理 | 限定的 | あり | あり |
| アクセス権限管理 | 簡易的 | 詳細 | なし（URLに含まれるランダム文字列で代用） |
| バージョン管理 | 基本的になし | あり | なし |
| 監査ログ | 限定的 | あり | なし |
| 主な収益モデル | 広告・有料プラン | サブスクリプション | なし |

## データ永続化イメージ

| ID | Type | Expires | Remove Password | Metadata File | Content File |
| -- | ---- | ------- | --------------- | ------------- | ------------ |
| EWpM6TLBEZJ1MGOhTOoo0JeXGKQ8AzTMDw7Zac84y2o | blob | 2026/12/15 | \*\*\*\*\*\*\*\* | data/EWpM6TLBEZJ1MGOhTOoo0JeXGKQ8AzTMDw7Zac84y2o/metadata\.json | data/EWpM6TLBEZJ1MGOhTOoo0JeXGKQ8AzTMDw7Zac84y2o/content/example\.pdf |
| xcSE40BkU5Nlpx8tAvK7lnfXvOIeQw7CIPqnGkMxcxb | tree | 2026/12/16 | \*\*\*\*\*\*\*\*\*\* | data/xcSE40BkU5Nlpx8tAvK7lnfXvOIeQw7CIPqnGkMxcxb/metadata\.json | data/xcSE40BkU5Nlpx8tAvK7lnfXvOIeQw7CIPqnGkMxcxb/content/docs/example\.pdf |

- ランダム文字列は、十分なエントロピーを持つ 32 バイト乱数の Base62 表現？

## 技術要件

- 開発言語：Go
- HTTPサーバー・ルーティング：標準ライブラリ net/http
- オブジェクトストレージ：さくらのクラウド オブジェクトストレージ（S3互換）
- S3クライアント：AWS SDK for Go v2
- 並行処理：Goroutine・Channel
- 外部依存：必要最小限とし、標準ライブラリを優先

## ゼロスケール時の自動削除処理

ゼロスケール時にはコンテナが停止するため、Goroutineによる定期削除処理も停止します。

そのため、削除処理については次の方式を検討したいところです。

| 方式 | 特徴 |
| -- | -- |
| Goroutineによる定期実行 | 常時稼働環境向け |
| 起動時の期限切れチェック | ゼロスケール環境でも利用可能 |
| 外部からの定期HTTP呼び出し | コンテナを定期的に起動可能 |
| ストレージのライフサイクル機能 | アプリケーションから独立 |

なお、物理的なファイル削除とは別に、ダウンロード時には必ず expires_at を確認する設計が必要です。

ただし、

- 期限切れファイルは、物理削除状態として扱う
- 期限切れファイルへの要求時、そのタイミングで削除してもよい
- 起動時に期限切れを走査して物理削除 → ついで掃除、でもよい
  - この場合、外部から定期的に HTTP で叩く → 起動のきっかけ作り、が可能
  - 起動時走査は、件数が増えるとコールドスタートのたびに全件 List することになるので、「起動直後にバックグラウンドの Goroutine で、リクエスト処理とは別に回す」でいいかも
- 認証なしで叩ける掃除エンドポイントは悪用の余地があるので、トークン付きにするか検討（このエンドポイントはなるべく用意しない方向で進めたいところ）
- S3的なストレージのライフサイクルは最終的な保険（なるべく考慮に入れたくないところ）

## 設計思想

今回の構想は、次の5つを設計原則として掲げてもよさそうです。

- Accountless — アカウントを必要としない
- Database-less — データベースを必要としない
- Ephemeral — ファイルを永続的に保持しない
- Storage-agnostic — 特定のストレージに依存しない
- Single Binary — 単一バイナリで動作する

個人的には、機能を増やすよりも、この5つの原則を守ることに価値があるサービスだと思います。

まずはサービス本体の実装に着手せず、Go＋AWS SDK for Go v2＋さくらのオブジェクトストレージの技術検証から始めましょう。
その結果を踏まえて、ストレージインターフェースとデータ永続化仕様を固めていくのが自然です。

## 備考

- Next.js + instrumentation.ts + node-cron
- または、Node.js 標準モジュール Web アプリ + node-cron（上記よりこちらが有力か？）
- または、Go 単一バイナリ（これが理想）
- AppRun 共用型で動かしたい（永続化は、さくら Object Storage）
- あるいは、VM（ほんとは kube） + ファイルシステム
- ↑永続化のための Object Storage or ファイルシステムは、差し替え可能にしたい
- AWS SDK for Go v2 がよい（実装前に試験用の動作確認コード書いた方がいい）
- フロントエンドも大規模なSPAにせず、html/template と embed、
  必要最小限のJavaScriptで構成すれば、
  フロントエンドを含めて単一バイナリにまとめられる？
- 定期削除処理についても、Goであれば time.Ticker と Goroutine を利用できるため、
  cronライブラリへの依存は不要？
- 大容量ファイルの転送時のタイムアウト制限
  - 現状は制限に従いエラー発生を許容し、対策は考慮に入れない

### アカウントなし故の「悪用対策」は最小限ほしい

認証なし・匿名アップロード可、というのはフィッシングファイルやマルウェアの置き場に使われやすい形でもある。

- アップロード上限サイズ、保存期間の上限、レート制限の置き場所（環境変数で設定可能に）
- ダウンロードは Content-Disposition: attachment を基本にして、HTML/SVG をそのまま表示しない。XSS とフィッシングホスティングの予防
- X-Robots-Tag: noindex や robots 対応
- 機能を増やす話じゃなくて、5原則を守ったまま運用者が困らないためのガードレール、という位置づけ。

### metadata.json の中身

data/{token}/metadata.json:

```json
{
  "type": "tree",
  "createdAt": "2026-11-26T00:00:00Z",
  "expiresAt": "2026-11-26T03:00:00Z",
  "removePasswordHash": "xxxx",
  "files": [
    {
      "originalPath": "README.md",
      "storagePath": "content/README.md",
      "contentType": "application/pdf",
      "size": 1024
    },
    {
      "originalPath": "docs/example.pdf",
      "storagePath": "content/docs/example.pdf",
      "contentType": "application/pdf",
      "size": 102400
    }
  ]
}
```
