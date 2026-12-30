# 開発への参加

API に足りないもの、困ったこと、直したほうがよいところがあれば、気軽に Issue や Pull Request をください。小さな誤字の直しも歓迎します。日本語でも英語でもかまいません（Issues and pull requests in English are welcome）。

**脆弱性だけは、公開の Issue や Pull Request に書かないでください。** 報告の方法は [SECURITY.md](SECURITY.md) にあります。

## Issue

- **足りない機能**：何をしたいのか、今はどこで困っているのかを書いてください。作り方の案は無くてもかまいません
- **不具合**：使っている版（タグかコミット）、構成、再現の手順、期待した結果と実際の結果を書いてください。ログや設定を貼るときは、鍵・トークン・個人情報を消してください

## Pull Request

- 小さな直しは、Issue なしでそのまま送ってください
- 大きな機能や、API・設定・保存の形が変わるものは、先に Issue で相談してください。作ったあとで方針が合わないことを防ぐためです
- 1 つの Pull Request には 1 つの目的だけを入れ、何を・なぜ変えたかを書いてください
- 振る舞いを変えたら、テストと文書も一緒に直してください
- 使う側に影響する変更は [CHANGELOG.md](CHANGELOG.md) の「未公開」に 1 行書いてください。壊れる変更の扱いは [VERSIONING.md](VERSIONING.md) にあります
- CI が通り、メンテナーのレビューが済んだらマージします

## 手元での確かめ方

Go 1.26 以上が必要です。

```sh
go vet ./...
go test -race ./...
gofmt -l .   # 何も出なければよい
go run ./examples/users/cmd/users gen -out examples/users/api -title Users   # 生成した契約に差分が出ないこと
```

E2E は `scripts/e2e-grpc.sh`・`scripts/e2e-iam.sh`・`scripts/e2e-sidecar.sh`（あとの 2 つは Node.js も要ります）です。手元で動かせなければ、CI の結果で確かめてもかまいません。CI ではほかに staticcheck と govulncheck を実行します。

## このリポジトリの決まり

- 設計上の重要な判断は ADR に残します。決まりは [docs/adr/README.md](docs/adr/README.md)、今の仕様は [docs/design.md](docs/design.md)、順番は [docs/roadmap.md](docs/roadmap.md)
- 公開範囲は、書かなければ公開しないのが既定です。広げる変更は、その理由を書いてください
- gRPC や YAML のように依存が増えるものは、使う人だけが含めるパッケージに分けます

## ライセンス

送ってもらった変更は、このリポジトリと同じ [Apache License 2.0](LICENSE) で提供されるものとして扱います（同ライセンスの第 5 条）。別の契約書（CLA）への署名は要りません。ほかから持ってきたコードを含むときは、出どころとライセンスを Pull Request に書いてください。
