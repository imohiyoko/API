# 版と互換性

版の付け方・壊れる変更の定義・版の出し方は、全リポジトリに共通の [imohiyoko-go の VERSIONING.md](https://github.com/imohiyoko/imohiyoko-go/blob/main/VERSIONING.md) に沿う。ここには、このリポジトリで約束するものだけを書く。

| 約束するもの | CI が比べるか |
|---|---|
| `internal` と `cmd`・`examples` を除くパッケージの Go の公開 API | はい |
| 同じ定義から作る OpenAPI の形（例の `examples/users/api` の partner と public） | はい |
| 同じ定義から作る `.proto` の形 | いいえ |
| マニフェストの形式（`api.manifest/v0`。上げ方は [ADR 0016](docs/adr/0016-versions-and-compatibility.md)） | いいえ |
| サイドカーと本体のあいだのやり取り、環境変数、コマンドのオプション | いいえ |

「いいえ」のものは、変えるときに人が見て、壊れるなら [CHANGELOG.md](CHANGELOG.md) に書く。
