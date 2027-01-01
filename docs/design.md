# API Design Doc

- Status: Draft / Last updated: 2026-12-17
- このドキュメントは「今どうなっているか」だけを書く。判断の理由は [ADR](adr/README.md)、フェーズごとのゴールは [roadmap.md](roadmap.md)

## 1. 目的

1つの操作（エンドポイント）を1回だけ定義し、「どの公開範囲に、どのプロトコルで出すか」を書けば、それぞれの API が自動で作られるようにする。

- **作るもの**：公開範囲ごとの口（listener）、プロトコルごとのサーバー、契約ファイル（OpenAPI・.proto・GraphQL SDL・WSDL・AsyncAPI）、ドキュメント
- **任せるもの**：認証・認可は [imohiyoko/iam](https://github.com/imohiyoko/iam)（ADR 0004）
- **当面やらない**：SDK の生成、SOAP（M6 以降）、API ゲートウェイとしての単独運用

## 2. 基本方針

### 2.1 定義の単位は「操作」

操作は、入力・出力の型、ハンドラー、認可の宣言、公開の許可を1か所に持つ（ADR 0001）。URL・gRPC のメソッド名・GraphQL のフィールド名などのプロトコルの都合は、操作の名前と種類から決め、合わないときだけ上書きする。

操作の種類は4つ。

| 種類 | 意味 |
|---|---|
| Query | 安全な読み取り |
| Command | 更新 |
| Stream | 呼び出し元が購読し、サーバーが続けて送る |
| Event | サーバー側で起きたことを通知する |

### 2.2 定義 → マニフェスト → 実行

```
Go の定義 ──書き出し──▶ マニフェスト（JSON / YAML。言語に依存しない）
                              │
               ┌──────────────┼───────────────┐
               ▼              ▼               ▼
        契約ファイルの生成   Go のライブラリ    サイドカー（ほかの言語）
        （CLI）             （組み込み）       （別プロセス）
```

- 定義は Go で書く。Go 以外のチームはマニフェストを YAML で直接書いてもよい（ADR 0002）
- マニフェストが公開範囲・プロトコル・フィールドの公開範囲・認可の宣言をすべて持つ。契約ファイルの生成と、実行時の判断はマニフェストだけを見る
- 実行は2通り（ADR 0003）
  - **ライブラリ**：Go のサービスに組み込む。ハンドラーは Go の関数
  - **サイドカー**：Go 以外のサービスの隣で動く。認証・認可・プロトコルの変換・フィールドの絞り込みをして、本体のハンドラーには単純な HTTP（JSON）で渡す
- 必要になれば、ほかの言語の薄いライブラリをマニフェストの上に足す
- ライブラリの口は、プロトコルの口（REST・gRPC など）と、プロセス内の口（`Server.Invoke`）。どれも同じ共通の層（認証 → 主体の確認 → レートリミット → 入力 → 認可 → 実行 → 出力の絞り込み）を通る（ADR 0007）

#### プロセス内の口（`Server.Invoke`）

```go
out, err := srv.Invoke(ctx, define.Internal, "agent.new", token, in)
```

- 短命の CLI（1回ごとに別プロセス）、テスト、操作から別の操作を呼ぶとき、バッチのための口。HTTP の口を立てずに、REST と同じ認証・認可・検証を通して呼ぶ
- 公開範囲は必ず渡す（既定は無い）。その公開範囲に `Expose` していない操作は、REST と同じく `not_found`。どのプロトコルで出しているかは問わない
- 認証はトークンで行う（`port.Authenticator` に渡す）。確かめ済みの主体を直接渡す形は、認証を飛ばす道になるので作らない。空のトークンは、トークンの無い呼び出し（`Anonymous` の操作だけ通る）
- 入力は操作の In 型の値（ポインターも可）か JSON のオブジェクト（`json.RawMessage`・`[]byte`）
  - JSON は REST の本文と同じ規則で検証する（パス・クエリのフィールドも同じオブジェクトに入れる）。必須のフィールドが無ければ `invalid_argument`
  - Go の値では、公開範囲に見えないフィールドは無いものとして扱い、nil のポインターは省略と同じ。ポインターでないフィールドはゼロ値でもあるものとする（gRPC と同じ）
- 出力は公開範囲に見えるフィールドだけの値（`define.Encode` の結果。object は `map[string]any`）。エラーは `*define.Error` で、メッセージと理由は REST と同じ開示のルール（4.1）に従う
- 匿名の呼び出しのレートリミットは、プロセス内の呼び出しをまとめて数える（`runtime.InvokeClient`）
- プロトコルの口を足すときは `Server.Serve`（`runtime.Request`：トークン・接続元・フィールドの名前 → JSON の値）を使う。gRPC の口（`runtime/grpcx`）もこの上にある

#### サイドカー（`api sidecar`、`sidecar/`）

```
api -manifest api/manifest.yaml sidecar -upstream http://127.0.0.1:3000 \
    -listen internal=127.0.0.1:8090,partner=:8091,public=:8092 -grpc internal=127.0.0.1:9090
```

- マニフェスト（JSON か YAML）の操作を、ライブラリと同じ `runtime` で動かす。認証・認可・レートリミット・入力の検証・フィールドの絞り込み・エラーの開示・REST と gRPC はライブラリと同じ実装なので、挙動も同じ（`scripts/e2e-sidecar.sh` で、Node.js の本体と Go のライブラリの応答が一致することを確かめる）
- 本体への要求は操作ごとに `POST {upstream}/{操作の名前}`、本文は `{"operation", "audience", "principal": {"type", "id", "org_id"} か null, "input"}`。主体には、該当すれば `sid`・`aal`（ログインの強さ）・`actor`（代わりに呼んだサービス）・`impersonation`・`impersonation_request` も載る。`input` は検証済みで、要求を受けた公開範囲に見えるフィールドだけ。トークンは渡さない
- 本体の応答は、成功なら 200 で `{"output": …}`、失敗なら 4xx・5xx で `{"error": {"code", "message", "reasons"}}`（`code` は 3.2 のコード。知らないコード、`unauthenticated`（呼び出し元は認証済みなので、サイドカーと本体の間の設定の誤り）、壊れた応答、200 で `output` が無い応答は `internal`）。本体に届かなければ `unavailable`
- 本体の出力はマニフェストの出力の型で確かめ、公開範囲に見えるフィールドだけを返す。マニフェストに無いフィールドや見せないフィールドを本体が返しても、呼び出し元には出ない。型が合わない・必須のフィールドが無ければ `internal`
- 本体は、`API_SIDECAR_UPSTREAM_TOKEN` を `Authorization: Bearer` で受け取り、サイドカーからの要求だけを受ける（本体はループバックで待ち受ける）
- 認証・認可は、`IAM_PUBLIC_URL` などがあれば iam（6章。`IAM_RESOURCE_<公開範囲>` で口ごとのリソース）、`-dev` なら開発用のトークン
- ライブラリとの違い：Go の型を持たないので、`null` は `optional` のフィールドならどれでも受ける（Go ではポインターのフィールドだけ）

### 2.3 リポジトリ構成

```
api/
├── define/      # 定義の DSL（Go）、入力の組み立てと出力の絞り込み
├── manifest/    # マニフェストの型、JSON の読み書き、検査（4.3）、REST・gRPC の規則（5.1）
│   └── yamlx/   # YAML のマニフェストの読み込み
├── runtime/     # 共通の層（検証・認証・認可・エラーの開示）と公開範囲ごとの口（REST・Invoke）
│   └── grpcx/   # gRPC の口
├── gen/         # 契約ファイルの生成（openapi/ proto/。今後 sdl/ asyncapi/）
├── scripts/     # E2E（e2e-grpc.sh・e2e-iam.sh・e2e-sidecar.sh）
├── port/        # Authenticator・Authorizer など外部依存のポート
├── adapters/    # iam/ memory/
├── cli/         # check・manifest・gen（利用者の main から cli.Main(registry, args) で呼ぶ）
├── cmd/api/     # マニフェストのファイル（JSON・YAML）を扱う CLI と sidecar
├── sidecar/     # サイドカー：マニフェストの操作を本体への HTTP（JSON）の呼び出しにする
├── examples/    # 例（users、Node.js の本体の users-node）
├── internal/archtest/  # モジュール境界の検査
└── docs/
```

- コア（`define`・`manifest`・`runtime`・`port`・`gen`・`cli`・`sidecar`）は `adapters/` を import しない（`internal/archtest` で検査）
- Go 1.26 以上（grpc-go が求める版）。依存は grpc-go・protobuf と、YAML のマニフェストを読む go.yaml.in/yaml/v3 だけ
- プロトコルとアダプタは、使うものだけをビルドに含められるよう別パッケージにする。コアの依存にも当てはめ、grpc-go・protobuf は `runtime/grpcx` と `gen/proto`、YAML は `manifest/yamlx` だけが import する。`define`・`manifest`・`runtime`・`port` だけを使う利用者（REST と Invoke だけ）のビルドには、この3つが入らない（`internal/archtest` で、import と `examples/users/cmd/users-rest` の `go list -deps` を検査する）。`cli` と `cmd/api` は gRPC の契約を生成するので grpc・protobuf を含む

## 3. 定義

```go
var GetUser = define.Query[GetUserIn, User]("users.get",
    define.Doc("ユーザーを取得する"),
    define.Authz("users:read", define.Resource("user", "ID")),

    // 公開の許可：公開範囲 × プロトコル
    define.Expose(define.Internal, define.GRPC, define.REST),
    define.Expose(define.Partner, define.REST, define.GraphQL),
    define.Expose(define.Public, define.REST),

    // 上書きが要るときだけ
    define.HTTP("GET /v1/users/{id}"),
    define.RateLimit(define.Public, "60/min"),
).Handle(func(ctx context.Context, in GetUserIn) (User, error) {
    // 業務ロジック
})

type GetUserIn struct {
    ID string `api:"id,path"`
}

type User struct {
    ID           string `api:"id"`
    Name         string `api:"name"`
    Email        string `api:"email,min=partner"` // public には出さない
    InternalNote string `api:"note,min=internal"` // internal だけ
}
```

- 定義はレジストリに集め、`runtime.Build(registry, config)` が公開範囲ごとの口を作る。`Server.Handler(公開範囲)` が REST の `http.Handler`、`grpcx.Server(srv, 公開範囲)` が gRPC の `*grpc.Server`、`Server.Invoke(ctx, 公開範囲, 操作の名前, トークン, 入力)` がプロセス内の口（2.2）
- レジストリには API の名前を付けられる（`define.NewRegistry(define.WithName("users"))`、マニフェストの `name`）。gRPC のパッケージ名は「API の名前.公開範囲」（例：`users.internal`）。省略すると `api`
- 利用者の main から `cli.Main(registry, args)` を呼ぶと、`check`・`manifest`・`gen` が使える。`gen` は `manifest.json` と、公開範囲ごとの `openapi/<公開範囲>.json`（REST）・`proto/<公開範囲>.proto`（gRPC）を書き出す。REST の口を `/api/users/v1` のような場所の下に置くなら、`gen -server` に渡して OpenAPI の `servers` に書く。そのプロトコルで何も出さない公開範囲のファイルは作らず、前に作ったものは消す。`cmd/api` は同じことをマニフェストのファイルから行う

### 3.1 フィールドのタグ

API に出すフィールドには `api` タグを付ける。タグの無いフィールドは出さない（4.2）。

| タグ | 意味 |
|---|---|
| `api:"name"` | API 上の名前 |
| `api:"id,path"` | 入力の場所（`path`・`query`・`body`）。既定は Query なら `query`、Command なら `body`。入力の一番上のフィールドでだけ効く |
| `api:"email,min=partner"` | 見せる最も狭い公開範囲。それより狭い公開範囲では、出力から落とし、入力では無いものとして扱う |
| `api:"salary,authz=salaries:read"` | 出力で、この権限のある主体にだけ見せる。無ければフィールドごと落とす（3.3）。入力には書けない |
| `api:"note,optional"` | 省略できる。ポインターの型も省略できる |

対応する型は、文字列・真偽値・整数・浮動小数点数・`time.Time`（RFC 3339）・`[]byte`・スライス・struct とそのポインター。map と再帰する型は定義のエラーにする。

### 3.2 ハンドラーのエラーと文脈

- ハンドラーは `define.Errorf(define.CodeNotFound, ...)` のように種類の付いたエラーを返す。種類の無いエラーは `internal` として扱い、中身は見せない
- `define.PrincipalFrom(ctx)` で認証済みの主体、`define.AudienceFrom(ctx)` で要求を受けた公開範囲を取れる

### 3.3 行と項目の認可

ADR 0012。操作の `Authz` のほかに、ハンドラーの中と、出力の項目ごとに判定できる。主体と Org は要求のものに決まっていて、引数では渡せない。

```go
define.Query[ListIn, []Deal]("deals.list",
    define.Authz("deals:list"),
    define.Checks("deals:read", "deals:edit"), // ハンドラーの中で使う権限
).Handle(func(ctx context.Context, in ListIn) ([]Deal, error) {
    on := func(d Deal) port.CheckItem { return define.On("deal", d.ID) }
    return define.Filter(ctx, "deals:read", load(in), on) // 見てよい行だけ
})
```

- `Can`（1件。真偽）、`Require`（1件。許されなければ `permission_denied`）、`CanAll`（対象ごとの真偽）、`Filter`（許された行だけ）
- 判定できなければ、許可にせず `unavailable`。ハンドラーは受け取ったエラーをそのまま返す
- 使う権限は `define.Checks`（マニフェストの `checks`）で宣言する。宣言していない権限の判定は `internal`
- 項目の権限（`authz=`）は、操作の `Authz` と合わせてハンドラーの前に1回で判定し、無い項目を共通の層で落とす。トークンの無い呼び出しでは必ず落とす。契約では必須から外れ、出ないことがあると書かれる（gRPC のスカラーは `optional`）
- 問い合わせは `port.BatchAuthorizer` でまとめる。iam では `authz:batch-check` を `iam.Config.BatchMax`（既定100。iam の `authz.batch_check_max` 以下にする）件ごとに1回

### 3.4 契約（プランとシート）

ADR 0013。`define.Feature("export")` を付けた操作は、認可の後に、主体の Org がその機能を契約しているか、本人にシートがあるかを確かめる。権限と契約の両方が許すときだけ通る。

- 判定は `port.Entitlements`（`runtime.Config.Entitlements`）。`Feature` を付けた操作があるのに渡さなければ起動しない。`adapters/iam` は iam の `POST /v1/admin/entitlements:check`（iam の ADR 0131）を、`<PermissionCatalog>.<機能>` で呼ぶ。1つのプロセスで複数の定義を動かすなら、定義ごとに `iam.Client` と `runtime.Build` を分けて接頭辞を変える
- 拒否は `permission_denied`。理由は `not_in_plan`・`payment_required`・`no_seat`・`org_required`（主体が Org に属していない）で、本人か管理者が直せるので、どの公開範囲でも見せる（`define.Error.ShowReasons`）
- 数の上限は `define.LimitFrom(ctx, "projects")` で読む（iam の名前から接頭辞を外したもの）。今の数と比べるのはハンドラー。サイドカーの本体には `limits` で渡す
- iam が応えないとき（接続の失敗・429・5xx）は、iam が返した `stale_if_error` の秒数まで、同じ Org・人・機能の前の結果を使う。無ければ `unavailable`

### 3.5 ログインの強さ

ADR 0017。`define.MinAAL(2)` を付けた操作は、認可と契約の後に、ユーザーのログインの強さ（NIST SP 800-63B の AAL。1 はパスワードだけなど、2 は多要素かパスキー、3 はハードウェアの鍵）が足りるかを確かめる。

- 口の全部の操作に求めるなら `runtime.AudienceConfig.MinAAL`。操作のものと高い方を使う
- 足りなければ `insufficient_user_authentication` と、求める `acr_values`（`urn:iam:aal2` など）を返す（6章の7）。画面は同じように送り直せばよい
- 強さは iam のイントロスペクションの `aal`（`port.Principal.AAL`）。分からなければ（iam のフィーチャー `acr` がオフ、古い iam）足りないとして断る
- サービスアカウントはログインしないので求めない。使えるサービスは権限で絞る
- 操作の強さを運用の中で変えたいときは、iam の操作ごとの条件（`requirements`）を使う。どちらも満たしたときだけ通る

### 3.6 版と互換性

ADR 0016。共通の決まりは imohiyoko-go の [VERSIONING.md](https://github.com/imohiyoko/imohiyoko-go/blob/main/VERSIONING.md)、このリポジトリで約束するものは [VERSIONING.md](../VERSIONING.md)。

- 作る側の API の版（`/v1` など）は、口を置く場所か `define.HTTP` のパスに入れる。partner と public の口は、同じ版の中では足すだけにする
- 生成した OpenAPI を、imohiyoko-go の `cmd/breaking` で変更の前後と比べ、書いていない壊れる変更を CI で止める。internal は比べない
- `.proto` はまだ比べない。フィールドは最後に足す（5.2）

## 4. 公開範囲

### 4.1 既定の公開範囲

公開範囲は internal ⊇ partner ⊇ public の順に狭くなる。ホスト先は独自の公開範囲（例：`admin`）を足せ、順序の中の位置を決める。

| 項目 | internal | partner | public |
|---|---|---|---|
| 呼び出し元 | 社内のサービス | 提携先の Org | 一般の開発者・エンドユーザー |
| 認証（iam） | サービスアカウントのトークン | 提携先 Org のサービスアカウント（トークンか API キー） | iam（OIDC Provider）が発行した OAuth 2.0 のアクセストークンか API キー。ID トークンは受けない |
| 口 | 別の listener（社内網だけ） | 別の listener | 別の listener |
| フィールド | すべて | `min=partner` 以上 | `min=public` だけ |
| エラーの詳しさ | 拒否の理由コードまで | 理由コード | 一般的なコードだけ |
| レートリミット | 既定なし | 提携先ごと | 主体・IP ごと |
| 契約の扱い | 破壊的変更を許す | バージョンを付けて予告 | バージョンを付け、広く保つ |
| 契約ファイル・ドキュメント | 社内向けに生成 | 生成して提携先に渡す | 生成して公開する |

- partner は、提携先を iam の Org として登録し、その Org のサービスアカウントで呼ぶ
- 公開範囲ごとに別の契約ファイルを作る（`openapi/public.json` には public の操作とフィールドしか載らない）
- 口ごとに受ける主体の種類を決める（`runtime.AudienceConfig`）。既定は internal・partner がサービスアカウントだけ（partner は Org に属するものだけ。一部の項目だけを上書きしても変わらず、外すには `AllowNoOrg` と書く）、public がユーザーとサービスアカウント。受けない主体は 403（理由 `principal_not_allowed`）
- internal の口でユーザーも受けるなら `DelegatedUsers`（6.2）。サービスが代わりに呼んだものだけを通す
- 入力の誤り（`invalid_argument`）は、直し方が分かるように、どの公開範囲でもメッセージを見せる

### 4.2 既定は公開しない

- `Expose` を書かない操作はどこにも出ない
- フィールドの `min` を書かなければ、その操作を出すすべての公開範囲に出る
- どの公開範囲に出す操作にも `Authz` か、明示的な `define.Anonymous` が要る。公開サイトの表示やログイン・トークン発行のように認可が要らない操作は `Anonymous` を書く

### 4.3 定義の検査

`api check` と起動時に検査する。エラーが1つでもあれば `api check` は 0 以外で終わり、起動も拒む。警告は報告するだけで、終了コードは 0（`--strict` で警告もエラーにする）。

エラー：

- 種類とプロトコルの組み合わせが 5.1 の表で「―」
- 名前の形、公開範囲・プロトコルの名前、入力の場所の誤り（Query の body など）、`Authz` と `Anonymous` の併用、`Authz` のリソースのフィールドが入力に無い、入力のフィールドに `authz=` がある、`Anonymous` の操作に `Feature` か `MinAAL` がある、`MinAAL` が 1〜3 でない
- どこかの公開範囲に出すのに `Authz` も `Anonymous` も無い
- REST に出す Command の HTTP メソッドが決まらない（5.1）
- 同じ公開範囲・プロトコルの中で、パス・メソッド名・メッセージ名・フィールド名がぶつかる
- gRPC に出す操作の、protobuf で表せない型（配列の配列）や名前（protobuf の識別子でないフィールド名）

警告：

- フィールドの `min` が、操作を出すどの公開範囲よりも狭い（どこにも見えないフィールドになる）
- まだ実装していないプロトコルへの公開（その公開は無視する）。gRPC の Stream・Event もまだ（M5）

`Authz` も `Anonymous` も無い操作は、public 以外でもエラーにする。partner の口では、通してしまうとどの提携先 Org からでも呼べてしまうため（脆弱性診断 2026-11-04 の指摘）。この検査は `api check` と起動時に行うもので、個々の呼び出しを拒むものではない。

レートリミットの誤り（知らない公開範囲、同じ公開範囲に2つ、読めない上限）はエラー、操作を出していない公開範囲へのレートリミットは警告。

### 4.4 レートリミット

- 操作ごと・公開範囲ごとに `define.RateLimit(define.Partner, "600/min")` で決める（マニフェストの `rate_limits`）。単位は `s`・`min`・`h`。書かない公開範囲では数えない
- 呼び出し元ごとに数える。Org を求める公開範囲（partner）は Org ごと、それ以外は主体ごと、匿名の呼び出しは接続元のアドレスごと。Org ごとなので、ある提携先が上限に達しても、ほかの提携先は影響を受けない。同じ Org のサービスアカウントは上限を分け合う
- REST と gRPC は同じ上限を分け合う（数える単位は公開範囲・操作・呼び出し元）
- 認証と主体の確認のあと、入力の検証と認可の前に数える。超えた呼び出しで iam を呼ばない
- 超えたら `resource_exhausted`（REST は 429 と `Retry-After`、gRPC は `RESOURCE_EXHAUSTED` と `google.rpc.RetryInfo`）。拒否の理由は `rate_limited`
- 既定はプロセス内のトークンバケット（続けて上限の回数まで呼べ、期間に応じて戻る）。複数のプロセスで動かすときは、共有の保存先を使う `port.RateLimiter` の実装を `Config.RateLimiter` に渡す

## 5. プロトコル

### 5.1 操作の種類との対応

| 種類 | REST | GraphQL | gRPC | SOAP | WebSocket | Webhook |
|---|---|---|---|---|---|---|
| Query | GET | Query | unary | operation | ― | ― |
| Command | 下の規則で決める | Mutation | unary | operation | ― | ― |
| Stream | SSE | Subscription | server streaming | ― | メッセージ | ― |
| Event | ― | Subscription | server streaming | ― | メッセージ | POST（送信） |

- SSE は独立したプロトコルではなく、REST の Stream の実装として扱う（M5 で足す）
- REST のパスは `define.HTTP` で指定する。省略したときは名前の語を `/` でつなぎ（最後の語が get・list・create・replace・update・delete なら落とす）、path のフィールドを `/{name}` で足す。例：`users.get` → `GET /users/{id}`、`users.list` → `GET /users`
- gRPC のサービス名とメソッド名は、操作の名前の最後の語をメソッド、それより前の語をサービスにして PascalCase にする。例：`users.get` → `Users/Get`、`orgs.members.list` → `OrgsMembers/List`。語が1つなら、サービスは `Default`。要求・応答のメッセージは `UsersGetRequest`・`UsersGetResponse`
- REST の Command の HTTP メソッドは、`define.HTTP` で指定する。省略したときは操作の名前の最後の語で決める：`create` → POST、`replace` → PUT、`update` → PATCH、`delete` → DELETE。どれにも当たらなければエラー（4.3）。冪等性は PUT・DELETE だけを冪等として契約に書く

### 5.2 実装と契約

| プロトコル | 契約 | 実装 |
|---|---|---|
| REST | OpenAPI 3.1（JSON） | `net/http`（Go 1.22 以降のパターン） |
| gRPC | .proto | grpc-go。生成コードを使わず、マニフェストから動的にメッセージを組み立てる |
| GraphQL | SDL | 未決（gqlgen か graphql-go） |
| WebSocket | AsyncAPI | coder/websocket |
| Webhook | AsyncAPI | 自前。署名（Standard Webhooks 形式）、再送、配信先の登録 |
| SOAP | WSDL | 自前（`encoding/xml`）。M6 以降 |

- Webhook は送る側。配信先の管理・署名・再送・配信時の認可はライブラリが持つ（5.3、ADR 0008）
- 入力の検証・認証・認可・レートリミット・監査ログは、プロトコルに入る前の共通の層（`runtime`）で行う

#### gRPC

- 口は `runtime/grpcx`（`grpcx.Server(srv, 公開範囲)`）。gRPC を使う利用者だけが import する（2.3）
- `.proto` と実際の口は、同じ記述子（`gen/proto`）から作るので食い違わない。生成コードは要らず、要求・応答は `dynamicpb` で組み立てる
- 入力の場所（path・query・body）は gRPC には無いので、すべてのフィールドを要求のメッセージに入れる
- 型：文字列 → `string`、真偽値 → `bool`、整数 → `int32`・`int64`、浮動小数点数 → `float`・`double`、`time.Time` → `google.protobuf.Timestamp`、`[]byte` → `bytes`、スライス → `repeated`、struct → 入れ子のメッセージ（名前はフィールド名の PascalCase）。省略できるスカラーは proto3 の `optional`
- オブジェクトでない出力（一覧など）は、応答のメッセージの `value` に包む
- フィールドの番号は、定義の中のフィールドの順番（1から）。公開範囲で見えないフィールドを除いても番号は変わらないので、公開範囲ごとの `.proto` の間でも同じ番号になる。フィールドの順番を変える・途中に足すと互換性が壊れる（足すときは最後に足す）
- `json_name` はフィールド名と同じにする。grpcurl や JSON 変換でも REST と同じ名前になる
- proto3 では、スカラーが「無い」ことと「ゼロ値」を区別できない。gRPC では、必須のスカラーはゼロ値として受ける（REST なら required のエラーになる入力も通る）。区別したいフィールドは省略できる（optional）ものにする
- 認証は metadata の `authorization: Bearer <token>`。エラーの対応は invalid_argument → `INVALID_ARGUMENT`、unauthenticated → `UNAUTHENTICATED`、permission_denied → `PERMISSION_DENIED`、not_found → `NOT_FOUND`、conflict → `ALREADY_EXISTS`、failed_precondition → `FAILED_PRECONDITION`、resource_exhausted → `RESOURCE_EXHAUSTED`、unavailable → `UNAVAILABLE`、internal → `INTERNAL`。見せる中身は REST と同じ開示のルール（4.1）で、メッセージは status の message、コードは `google.rpc.ErrorInfo` の reason、拒否の理由は ErrorInfo の metadata `reasons`（カンマ区切り）に入れる
- サーバーリフレクションは internal だけ既定で載せる（`AudienceConfig.GRPCReflection`）。載せると、契約を持たない呼び出し元にも操作と型が見えるため

### 5.3 Webhook（M5）

Webhook は Event を外へ POST する送る側の仕組みで、ライブラリ（とサイドカー）が共通で持つ（ADR 0008）。サービスは Event を定義して `Expose(…, define.Webhook)` を書き、発生させるだけでよい。受ける側（ほかのサービスからの Webhook）は範囲外。

#### 管理の操作

Event を Webhook に出す公開範囲ごとに、次の操作を自動で作り、その公開範囲の REST（と、出していればほかのプロトコル）に出す。Event の `Anonymous` は継承しない。

| 操作 | 種類 | 権限 |
|---|---|---|
| `webhooks.endpoints.create`（URL・購読する Event の種類・説明） | Command | `webhooks:manage` |
| `webhooks.endpoints.list`・`webhooks.endpoints.get` | Query | `webhooks:read` |
| `webhooks.endpoints.update`・`webhooks.endpoints.delete` | Command | `webhooks:manage` |
| `webhooks.endpoints.rotate_secret`（猶予期間） | Command | `webhooks:manage` |
| `webhooks.endpoints.test`（試しの配信） | Command | `webhooks:manage` |
| `webhooks.deliveries.list`・`webhooks.deliveries.redeliver` | Query・Command | `webhooks:read`・`webhooks:manage` |
| `webhooks.event_types.list`（この公開範囲で受け取れる Event） | Query | `webhooks:read` |

- 配信先の持ち主は登録した主体の Org（Org が無ければ主体）。その Org をリソースとして判定するので、ほかの Org の配信先・配信の記録は見えない。登録した主体も記録する
- これらの権限も `iam-catalog` の書き出しに含める（例：`users-api.webhooks:manage`）
- REST のパスと HTTP メソッドはライブラリが `define.HTTP` で決める（例：`POST /webhooks/endpoints/{id}/rotate_secret`）。利用者の操作と名前がぶつかれば 4.3 のエラー
- 1つの持ち主が持てる配信先の数に上限を置く（既定20）。作成・更新・削除・ローテーションは監査ログに残す

#### 購読の認可

- **Org で分ける**：Event を発生させるときに、その Event が属する Org を渡す（`Authz` のある Event では必須）。配信先には、持ち主の Org と同じ Org の Event だけを送る。Org を持たない持ち主（Org に属さない主体）には、Org の無い Event だけを送る。Event の種類は Org で分けず、どの Org でも同じ種類を購読する
- 登録・更新のとき：購読する Event ごとに、その Event の `Authz` の操作を、登録した主体のトークンで判定する。持っていなければ `permission_denied`。`Anonymous` の Event は、`webhooks:manage` だけで購読できる（判定する操作が無い）
- 配信のとき：Event の `Authz` を、配信先の持ち主（登録した主体）で判定する。拒まれた配信は送らず、配信の記録に `permission_denied` を残す。主体が消えた・無効になったら配信先を止める。`Anonymous` の Event は判定しない。トークンの無い判定には iam の機能が要る（6.1）。使えるまでは、配信時の判定をせず、Org で分けたうえで partner・public には薄いイベントだけを送る

#### 本文

- 既定は**薄いイベント**：`{"type", "id", "occurred_at", "resource": {"type", "id"}}`。受け手は自分のトークンでいつもの API から中身を取る
- **厚いイベント**（`data` に Event の出力を載せる）は配信先ごとに選ぶ。配信時の認可が使えるまでは internal だけで選べる（社内のサービスで、登録時の判定と Org で分けることだけに頼る）。載せるときは公開範囲のフィールドの `min` で絞る

#### 署名

- [Standard Webhooks](https://www.standardwebhooks.com/) の形式。ヘッダーは `webhook-id`（Event の ID。再送でも変わらない）・`webhook-timestamp`・`webhook-signature`（`v1,` + `id.timestamp.本文` の HMAC-SHA256 の base64）
- シークレット（`whsec_` + 32バイト）は配信先ごとにサーバーで作り、作成とローテーションの応答で一度だけ見せる。HMAC に平文が要るので、ハッシュではなく `port.SecretCipher` で暗号化して保存する（ホスト先が KMS などで実装する）
- ローテーションは、猶予期間（既定24時間、最大7日）のあいだ新旧の両方の署名を並べて送る
- 受け手には、時刻のずれを5分まで許すことと、`webhook-id` で重複を捨てることを契約（AsyncAPI）に書く。Go の受け手向けに検証の関数を出す

#### 配信先の URL

- https だけ
- 接続する時点で解決した IP を確かめ、ループバック・プライベート・リンクローカル（メタデータの口を含む）・CGNAT・マルチキャスト・IPv6 のユニークローカルを拒む（DNS リバインディング対策）。ホスト先が許可・拒否の一覧を足せる
- 開発用（`-dev`）だけは、ループバックへの http を許す（登録時と接続時の両方で）。それ以外のアドレスの拒否は `-dev` でも変えない
- リダイレクトは追わない。応答の本文は先頭の1KBだけを記録に残す
- 登録した配信先は、確認のイベント（`webhook.verify`）の `challenge` を応答の本文で返すまで有効にしない

#### 配信と再送

- 保証するのは「2xx を受けるまで、最大3日（既定）再送する」こと。同じ Event が2回以上届くことはある（`webhook-id` で重複を捨てる）
- 2xx で成功。タイムアウト（既定10秒）・5xx・429・接続の失敗は、指数的な間隔で再送する。410 はすぐ配信先を止める。それ以外の 4xx は再送しない（受け手の誤りとして配信の記録に残す）
- 再送しきれなかったら配信先を止め、持ち主に `webhook.endpoint.disabled` を残す
- 届かなかった Event は、受け手が `webhooks.deliveries.list` で見つけて `webhooks.deliveries.redeliver` で送り直させるか、いつもの API の一覧で取り直す。配信の記録は既定で30日残す
- 配信先の保存（`port.WebhookStore`）と待ち行列（`port.DeliveryQueue`）はポートに閉じる。テスト用にインメモリの実装を持つ。複数のプロセスで動かすときは共有の実装を渡す

### 5.4 操作ログ

だれが何をしたかを、共通の層（`runtime`）が呼び出し1回につき1件出す（ADR 0011）。形は [imohiyoko-go](https://github.com/imohiyoko/imohiyoko-go) で、iam の監査ログと同じ `sid` で並ぶ。

```go
rec, err := audit.New("sales", audit.NewWriter(os.Stdout))
srv, err := runtime.Build(reg, runtime.Config{…, Audit: rec})
```

すべての呼び出しを残し、SIEM に送る量は送る所で減らす（ADR 0019）。減らす目印に、いつもの読み取りには `details.routine: true` が付く。

| 呼び出し | `details.routine` |
|---|---|
| Command、失敗した呼び出し、`define.Audit()` を付けた Query | 無し |
| そのほかの、成功した Query | `true` |

- `type` は操作の名前、`service` は `audit.New` に渡した名前。主体・Org・`sid`・行為者（`act`）・`trace_id`・対象・理由のコードが載る。`details` は公開範囲（`audience`）・エラーのコード（`code`）・選んだ入力（`input`）
- 入力の値は、`define.Audit("stage")` で選んだフィールドと、`Authz` の対象の ID だけ。出力・トークン・エラーのメッセージは載せない
- ハンドラーが自分で出すとき（例：1つの操作で起きた別の出来事）は、ハンドラーの `ctx` で `rec.Record` を呼べば、同じ主体と `trace_id` が付く
- ほかのサービスを呼ぶときは、ハンドラーの `ctx` を要求に渡す。`adapters/iam.Transport` が `traceparent` を付ける
- 出せなかったときは `Logger` に残して結果を返す。`AuditRequired` なら、読み取りも含めて `internal`（`audit_failed`）にするが、済んだ変更は取り消さない
- gRPC のメッセージとして読めない要求は、共通の層に届かないので残らない
- サイドカーでは `api sidecar -audit`。標準出力に1行ずつの JSON で出し、`service` はマニフェストの名前になる。本体には `traceparent` を渡す

#### 前段（WAF・CDN・ロードバランサー）のログとの分担

同じ要求を前段とこのライブラリの両方が SIEM に送らないように、担当を分ける（ADR 0018）。前段の製品は問わない。

| 要求 | SIEM に送るもの |
|---|---|
| 前段が止めた | 前段のログ（ここには届かない） |
| 前段が通したが、ルールに当たった | 前段のログのうち当たったルールと ID、それと操作ログ |
| 前段が普通に通した | 操作ログだけ（`details.routine` の付いたものは送らなくてよい） |

- 前段の全件のログは SIEM に送らず、要るなら安い保管場所に期限を付けて置く。URL・接続元の IP アドレス・応答コードは、操作ログには無いのでここで引く
- 両方をつなぐ鍵は、前段が付けた要求の ID。口ごとに `AudienceConfig.EdgeIDHeader` でヘッダーの名前を決めると、操作ログの `details.edge_request_id` に載る。サイドカーでは `-edge-id-header public=X-Request-Id`
- 指定するのは、できるだけ前段が必ず上書きするヘッダーにする。前段を通らずに届く口では、呼び出し元が値を偽れる。検索の目印にだけ使い、判断に使わない
- 値が無い、複数ある、256 バイトを超える、印字できる ASCII でないときは載せない（要求は通す）

| 前段 | ヘッダー | 前段のログの項目 |
|---|---|---|
| Cloudflare | `Cf-Ray` | Ray ID（ヘッダーの値には、末尾に `-NRT` のような拠点の印が付くことがある。一意とは限らないので時刻も合わせて引く） |
| AWS WAF（Application Load Balancer） | `X-Amzn-Trace-Id` | `httpRequest.requestId`（トレース ID。呼び出し元が `Root=` を付けて送ると、ロードバランサーはそれを残して `Self=` を足すので、`Root=` は偽れる。時刻も合わせて引く） |
| 自分で ID を作るプロキシ | `X-Request-Id` など | プロキシのログに出す同じ ID |

## 6. 認証と認可（iam）

ライブラリ・サイドカーは、iam に次の2つとして登録する。

- 機密の連携先（イントロスペクションを呼ぶため）
- サービスアカウント（権限 `authz:check`）

要求ごとの流れ：

1. 認証情報を取り出す（`Authorization: Bearer` のトークン）
2. iam のイントロスペクション（`POST /oauth2/introspect`、RFC 7662）で確かめ、主体（ユーザーかサービスアカウント）・Org・`sid`・`aud`・`scope` を得る。結果は iam の保証値（`session.validity_max_delay`、既定30秒）以内でキャッシュする
3. 口の `Resource`（`runtime.AudienceConfig`）があれば、トークンの `aud` にそれがあるか確かめる。無ければ `unauthenticated`（`wrong_audience`）
4. 公開範囲と主体の種類が合うか確かめる（例：internal の口にユーザーのトークン）
5. `Authz` の宣言から判定する。ユーザーもサービスアカウントも `POST /v1/admin/authz:check` を呼び、主体の種類（`principal_type`）・Org・`access_token` を渡す。ロールの付与・Org の範囲・認証の文脈（`attested`）は iam が決める。サービスアカウントのトークンにスコープがあり、そこに `Authz` の操作が無ければ、iam を呼ばずに拒む（`scope_missing`）
6. 拒否の理由コードを、公開範囲の開示のルール（4.1）に合わせて返す
7. 権限はあるが認証が足りない（iam が `step_up` を返した）ユーザーには、`permission_denied` ではなく `insufficient_user_authentication` を返す（ADR 0014）。REST は RFC 9470 の 401（`WWW-Authenticate: Bearer error="insufficient_user_authentication", acr_values="…", max_age="…"`）と本文の `step_up`、gRPC は `UNAUTHENTICATED` と `ErrorInfo` の metadata（`acr_values`・`max_age`）。どの公開範囲でも見せる。画面は `acr_values`・`max_age` を付けて iam の認可エンドポイントに送り、取り直したトークンで呼び直す

受けるトークン：

- ユーザー：iam が OIDC の連携先に発行したアクセストークン
- サービスアカウント：client credentials（iam の `POST /v1/admin/token`）で、iam に登録したリソース（RFC 8707、iam の ADR 0112）に向けて取ったトークン。リソースの URI を口ごとに分け（例：`https://users.internal` と `https://users.example`）、`Resource` に設定すれば、ほかの口・API に向けたトークンを持ち込めない。リソースのスコープには `Authz` の操作の名前を登録する
- Org に属するサービスアカウントのトークンには `org_id` が載る（iam#190）。partner の口は Org を求めるので、Org に属さないサービスアカウントは呼べない（`principal_not_allowed`）
- 主体の種類はイントロスペクションの `principal_type`（iam の ADR 0120）で決める。ID の接頭辞（`sva_`）と食い違うもの、知らない種類は受けない
- 受けないもの：管理 API 向けのトークンと API キー（iam が `active: false` を返す。iam のフィーチャー `api_key_introspection` で API キーを確かめられるようになったが、API キーは向け先（`aud`）を持たず口を分けられないので受けない）、リフレッシュトークン、Personal Access Token、DPoP・mTLS に結び付けたトークン（`cnf`。結び付けを確かめないので拒む）

操作の名前の空間：iam のロールの権限は、iam 自身の管理の権限（`users:read`・`users:delete` など）と、連携先の権限（`<接頭辞>.<リソース>:<操作>`）に分かれる（iam の ADR 0121）。連携先の権限は、iam に登録した**権限のカタログ**にあるものだけが使える。

- `iam.Config.PermissionCatalog`（環境変数 `IAM_PERMISSION_CATALOG`、例：`users-api`）は必須。check には `<カタログ>.<Authz の操作>`（例：`users-api.users:read`）を渡し、ロールにもこの名前で入れる。トークンのスコープはリソースごとの OAuth のスコープなので接頭辞を付けない
- カタログの中身は定義から書き出す：`api -manifest … iam-catalog -prefix users-api` が `POST /v1/admin/permission-catalogs` の本体を出す（権限は操作の `Authz`・`Checks` と項目の `authz=` の一覧、説明はそれを求める操作の名前）。`Authz` の操作が iam の権限の形（小文字の `<リソース>:<操作>`）に合わなければエラー
- `AdminToken` には、realm 全体ではなくこのカタログの `authz:check`（`resource_type: permission_catalog`、`resource_id`: 接頭辞）だけを付与したサービスアカウントを使う。ほかの API の権限や iam 自身の権限は問い合わせられない

iam のリソースに `introspection_clients`（iam の ADR 0120）でこの API の連携先を登録すれば、ほかの連携先にはこのリソースに向けたトークンを確かめさせない。

外部依存はポート（`port.Authenticator`、`port.Authorizer`）に閉じ、iam はアダプタ（`adapters/iam`）に置く。テスト用にインメモリの実装を持つ。
iam を起動した E2E は `scripts/e2e-iam.sh`（CI）。

### 6.1 iam に求めている機能

| issue | 内容 | 使う場面 | 状態 |
|---|---|---|---|
| [iam#151](https://github.com/imohiyoko/iam/issues/151) | サービスアカウントのトークンをリソースサーバーが検証できる | internal・partner の認証 | 使える（iam の ADR 0112・0120。`principal_type` を使う。API キーは受けない） |
| [iam#152](https://github.com/imohiyoko/iam/issues/152) | `authz:check` の主体にサービスアカウント | internal・partner の認可 | 使える |
| [iam#153](https://github.com/imohiyoko/iam/issues/153) | 複数の判定をまとめる batch check | GraphQL・一覧 | 使える（`authz:batch-check`。3.3。M4 でも同じものを使う） |
| [iam#154](https://github.com/imohiyoko/iam/issues/154) | アクセストークンを対象の API に限る（RFC 8707） | 公開範囲をまたぐトークンの持ち込みを防ぐ | 使える（口の `Resource`。iam の側でも `introspection_clients` で限れる） |
| [iam#195](https://github.com/imohiyoko/iam/issues/195) | iam 自身の権限と連携先の権限の名前空間を分ける | 操作の権限が iam の管理の権限と重ならない | 使える（iam の ADR 0121。権限のカタログ） |
| [iam#190](https://github.com/imohiyoko/iam/issues/190) | サービスアカウントのトークンのイントロスペクションに `org_id` | partner（Org ごとの受け付けとレートリミット） | 使える |
| ― | トークン無しに、主体の ID で `authz:check` する（主体が無効なら拒む） | Webhook の配信時の認可（5.3）・厚いイベント | 使える（`access_token` を省く。条件の付いた付与は満たさない扱いになる） |

### 6.2 サービスからサービスへの呼び出し

ADR 0010。呼ぶ側の部品は `adapters/iam` にある。

- サービスとして呼ぶ：`iam.NewTokenSource`（client credentials。`Resource` に相手の口のリソース）と `iam.NewTransport`（相手の URL への要求にだけトークンを付ける `http.RoundTripper`）
- 利用者の代わりに呼ぶ：`iam.NewExchanger` の `Exchange(ctx, principal.Token, resource)` で替えたトークンを、要求の `Authorization` に付ける。元のトークンが使えなければ `port.ErrUnauthenticated`

```go
src, _ := iam.NewTokenSource(iam.TokenSourceConfig{AdminURL: admin, ClientID: "sva_…", ClientSecret: secret, Resource: "https://users.internal"})
tr, _ := iam.NewTransport(src, "https://users.internal:8090", nil)
client := &http.Client{Transport: tr}
```

受ける側では、替えたトークンの主体は元の利用者（ID・Org・`sid`）のままで、`port.Principal.Actor` が呼んだサービス（iam の連携先）になる。認可は利用者の権限で判定する。運営者のなりすましは `Impersonation` が真で、`Actor` が運営者。危ない操作と項目を止めるかはハンドラーが決める。

internal の口は既定でサービスアカウントだけを受ける。`AudienceConfig.DelegatedUsers`（環境変数では `IAM_DELEGATED_USERS=internal`）にすると、サービスが代わりに呼んだユーザーも受ける。直接持ち込まれたユーザーのトークンと、なりすましのトークンは 403（`delegation_required`）。`Resource` が要る。

iam には、替えるサービスの連携先に交換の許可を置く（`PUT /v1/admin/clients/{id}/token-exchange`。`audiences` に相手のリソース、`subject_clients` に利用者がログインする連携先）。

判定を問い合わせるトークンは、固定の `AdminToken` の代わりに `AdminTokenSource`（`IAM_ADMIN_CLIENT_ID`・`IAM_ADMIN_CLIENT_SECRET`）で取り直しながら使える。

## 7. 未決事項

- GraphQL の実装ライブラリ
