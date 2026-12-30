# API

1つの操作（エンドポイント）を1回だけ定義すると、internal / partner / public などの公開範囲と、REST / GraphQL / gRPC / WebSocket / Webhook などのプロトコルごとの API が自動で作られるライブラリ（設計段階）。

- 設計: [docs/design.md](docs/design.md)
- ロードマップ: [docs/roadmap.md](docs/roadmap.md)
- 版の付け方と、何を壊さないか: [VERSIONING.md](VERSIONING.md)、版ごとの変更: [CHANGELOG.md](CHANGELOG.md)
- 設計判断の記録（ADR）: [docs/adr/](docs/adr/README.md)
- ライセンス: [Apache-2.0](LICENSE)

足りないものや不具合があれば、気軽に Issue や Pull Request をください（[CONTRIBUTING.md](CONTRIBUTING.md)）。脆弱性は公開の場所に書かず、[SECURITY.md](SECURITY.md) の方法で報告してください。

認証・認可は [imohiyoko/iam](https://github.com/imohiyoko/iam) を使う。

## 使い方

```go
var getUser = define.Query[GetUserIn, User]("users.get",
	define.Authz("users:read", define.Resource("user", "id")),
	define.Expose(define.Internal, define.REST, define.GRPC),
	define.Expose(define.Public, define.REST),
).Handle(func(ctx context.Context, in GetUserIn) (User, error) { /* ... */ })

reg := define.NewRegistry(define.WithName("users")).Add(getUser)
srv, err := runtime.Build(reg, runtime.Config{Authenticator: iamClient, Authorizer: iamClient})
// 公開範囲・プロトコルごとに別の listener
go func() { log.Fatal(http.ListenAndServe(":8092", srv.Handler(define.Public))) }()
gs, err := grpcx.Server(srv, define.Internal) // 同じ定義の gRPC（users.internal.Users/Get。runtime/grpcx）
lis, err := net.Listen("tcp", "127.0.0.1:9090")
log.Fatal(gs.Serve(lis))
```

CLI やテストからは、HTTP の口を立てずにプロセス内で呼べる。認証・認可・検証・出力の絞り込みは REST と同じ。

```go
out, err := srv.Invoke(ctx, define.Internal, "users.get", token, GetUserIn{ID: "usr_1"}) // err は *define.Error
```

gRPC は `runtime/grpcx`、YAML のマニフェストは `manifest/yamlx` にある。REST と Invoke だけを使うなら、ビルドに grpc-go・protobuf・YAML のライブラリは入らない（例：[examples/users/cmd/users-rest](examples/users/cmd/users-rest)）。

例は [examples/users](examples/users)。生成した契約ファイルは [examples/users/api](examples/users/api)。

```sh
go test ./...
go run ./examples/users/cmd/users gen -out examples/users/api -title Users
go run ./examples/users/cmd/users serve   # 開発用のトークン dev-internal・dev-partner・dev-user
scripts/e2e-grpc.sh                       # 生成した .proto で grpcurl から呼ぶ E2E
scripts/e2e-iam.sh                        # 実際の iam を起動し、サービスアカウントのトークンで呼ぶ E2E
scripts/e2e-sidecar.sh                    # Node.js の本体をサイドカーで出し、Go のライブラリと同じ応答になる E2E
```

### Go 以外の本体（サイドカー）

マニフェストを YAML で書き（例：[examples/users/api/manifest.yaml](examples/users/api/manifest.yaml)）、本体の隣でサイドカーを動かす。
本体は操作ごとに `POST /{操作の名前}` を受け、検証済みの入力と認証済みの主体を JSON で受け取る（例：[examples/users-node](examples/users-node)）。

```sh
node examples/users-node/server.mjs &
go run ./cmd/api -manifest examples/users/api/manifest.yaml sidecar -dev \
  -upstream http://127.0.0.1:3000 -listen internal=127.0.0.1:8090,partner=:8091,public=:8092
```

Go 1.26 以上が要る。
