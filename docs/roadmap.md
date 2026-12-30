# ロードマップ

各フェーズに「ゴール（1文）」「含むもの」「完了条件（テストで確かめられる形）」を置く。完了条件を満たすまで次のフェーズに進まない。節番号は [design.md](design.md) を指す。

| フェーズ | ゴール |
|---|---|
| M1 土台 | 1つの定義から、公開範囲ごとの REST の口と OpenAPI が作られ、iam でユーザーを認証・認可できる |
| M2 gRPC とサービスアカウント | 同じ定義が gRPC でも出せ、internal・partner の呼び出し元を iam で確かめられる |
| M3 サイドカー | Go 以外のサービスが、マニフェストとサイドカーで同じ API を出せる |
| M3.5 組み込み | CLI などプロセス内から同じ操作を呼べ、使わないプロトコルの依存をビルドに含めない |
| M4 GraphQL | 同じ定義が GraphQL でも出せ、フィールドごとの判定がまとめて行える |
| M5 イベント | Stream・Event が WebSocket・Webhook・SSE で出せる |
| M6 運用と拡張 | 契約の破壊的変更を CI で検出でき、必要なら SOAP を足す |

---

## M1 土台

**ゴール**：1つの定義から、公開範囲ごとの REST の口と OpenAPI が作られ、iam でユーザーを認証・認可できる。

### 含むもの

- 定義の DSL（Query・Command）とレジストリ（3章）
- マニフェストの書き出し・読み込み・検証（2.2、4.3）
- 共通の層：入力の検証、認証、認可、エラーの開示のルール（4.1、6章）
- 公開範囲ごとの listener とフィールドの絞り込み（4章）
- REST と OpenAPI 3.1 の生成（5章）
- ポートとアダプタ：インメモリ、iam（ユーザーのアクセストークン）
- CLI：`api gen`、`api check`
- CI：`go test`、govulncheck、staticcheck

### 完了条件

- [x] `min=partner` のフィールドが public の応答と `openapi/public.json` に出ないテストが通る
- [x] `Expose` の無い操作がどの口にも出ないテストが通る
- [x] public の口で、internal にだけ出した操作が 404 になるテストが通る
- [x] 4.3 の不正な定義を `api check` がすべて報告するテストが通る
- [ ] iam を起動した E2E で、ユーザーのトークンの検証と `authz:check` の許可・拒否が通る（今は iam の応答を真似たサーバーでのテストだけ。実際の iam を CI で起動する仕組みが要る）
- [x] マニフェストを書き出して読み直すと同じ API になる（往復のテスト）

## M2 gRPC とサービスアカウント

**ゴール**：同じ定義が gRPC でも出せ、internal・partner の呼び出し元を iam で確かめられる。

- .proto の生成と、生成コードを使わない gRPC サーバー（5.2）
- サービスアカウントの認証・判定（iam の ADR 0112 のリソースに向けたトークン。判定は iam の authz:check）
- 提携先ごとのレートリミット

### 完了条件

- [x] 同じ定義から生成した .proto で、別のクライアント（grpcurl など）から呼べる E2E が通る（`scripts/e2e-grpc.sh`、CI）
- [x] REST と gRPC で、同じ入力に同じ出力・同じ拒否が返るテストが通る（`runtime/grpc_test.go`）
- [x] iam を起動した E2E で、サービスアカウントのトークンの認証と、判定の許可・拒否が通る（`scripts/e2e-iam.sh`、CI。ロールの付与とスコープの両方で拒むこと、Org に属するサービスアカウントだけが partner の口を呼べること、API キーを受けないことを確かめる）
- [x] public の口に internal 用のサービスアカウントのトークンを送ると拒むテストが通る（口ごとのリソース。`runtime/resource_test.go`、`scripts/e2e-iam.sh`）
- [x] 提携先ごとのレートリミットが、ほかの提携先に影響しないテストが通る（`runtime/ratelimit_test.go`）

## M3 サイドカー

**ゴール**：Go 以外のサービスが、マニフェストとサイドカーで同じ API を出せる。

- `api sidecar`：マニフェストを読み、本体へ HTTP（JSON）で渡す
- マニフェストを YAML で直接書く経路
- Go 以外（Node.js）の本体での E2E

### 完了条件

- [x] YAML で書いたマニフェストと、同じ内容を Go で書いた定義の書き出しが一致するテストが通る（`examples/users/users_test.go`）
- [x] Go 以外の本体を置いた E2E で、ライブラリと同じ認証・認可・フィールドの絞り込みの結果になる（Node.js の `examples/users-node`、`scripts/e2e-sidecar.sh`、CI）
- [x] 本体に届く要求に、認証済みの主体が載り、絞り込み前のフィールドが本体から漏れないテストが通る（`sidecar/sidecar_test.go`）

## M3.5 組み込み

**ゴール**：CLI などプロセス内から同じ操作を呼べ、使わないプロトコルの依存をビルドに含めない（ADR 0007。herdrOrchestrator の ADR 0008 から）。

- プロセス内の口 `Server.Invoke`（design.md 2.2）と、プロトコルの口が使う `Server.Serve`（#11）
- gRPC の口を `runtime/grpcx`、YAML の読み込みを `manifest/yamlx` に分ける（#12）

### 完了条件

- [x] 同じ操作を REST と `Invoke` で呼ぶと、同じ入力・主体で同じ出力とエラーになるテストが通る（`runtime/invoke_test.go`。JSON と Go の値の両方）
- [x] `Expose` の無い公開範囲への `Invoke` が拒まれるテストが通る
- [x] `min=partner` のフィールドが public の `Invoke` の出力に出ないテストが通る
- [x] REST だけを使う例（`examples/users/cmd/users-rest`）の `go list -deps` に grpc・protobuf・yaml が出ない（`internal/archtest`）
- [x] `define`・`manifest`・`runtime`・`port` が grpc・protobuf・yaml を import しないことを archtest で検査する
- [x] 既存の gRPC・サイドカー・E2E が今と同じに通る

## M3.6 サービス間の呼び出し

**ゴール**：サービスが、自分として、または利用者の代わりに、ほかのサービスの internal の口を呼べる（ADR 0010、#17）。

### 完了条件

- [x] 期限が近いトークンを取り直し、同時の要求でも取得が1回になるテストが通る（`adapters/iam/token_test.go`）
- [x] 決めた宛先以外にトークンを付けないテストが通る
- [x] サービス経由の呼び出しで、受ける側の主体が元の利用者・Org・`sid` のままで、行為者が分かるテストが通る（`adapters/iam/token_test.go`、`sidecar/sidecar_test.go`）
- [x] 直接持ち込まれた利用者のトークンを internal の口で拒むテストが通る（`runtime/delegation_test.go`）
- [x] 実際の iam で、Token Exchange で替えたトークンの許可・拒否が通る（`scripts/e2e-iam.sh`、CI）

## M3.7 操作ログ

**ゴール**：サービスが何も書かなくても、だれが何をしたかが、iam の監査ログと同じ `sid` で残る（ADR 0011、#16）。

### 完了条件

- [x] iam を起動した E2E で、ログイン → 2つのサービスの操作 → ログアウトのイベントが1つの `sid` で並ぶ（`scripts/e2e-iam.sh`、CI）
- [x] REST・gRPC・Invoke で同じイベントになるテストが通る（`runtime/audit_test.go`）
- [x] トークンと、選んでいない入力の値が出ないテストが通る（`runtime/audit_test.go`、`scripts/e2e-iam.sh`）
- [x] すべてのイベントに主体の Org が付き、違う Org の主体の操作は違う `org_id` になるテストが通る（`runtime/audit_test.go`）

## M3.8 行と項目の認可

**ゴール**：一覧の行と出力の項目を、人の権限で絞れる（ADR 0012、#18）。

### 完了条件

- [x] N 件の一覧の判定で、iam への問い合わせが上限の件数ごとに1回になるテストが通る（`adapters/iam/iam_test.go`、`runtime/authorize_test.go`）
- [x] iam に届かないとき、許可にならず `unavailable` になるテストが通る（`runtime/authorize_test.go`）
- [x] 権限の無い項目が、REST・gRPC・Invoke のどれでも出ないテストが通る（`runtime/authorize_test.go`。実際の iam は `scripts/e2e-iam.sh`）

## M3.9 契約

**ゴール**：Org の契約（プランとシート）で操作を開け閉めできる（ADR 0013、#19）。

### 完了条件

- [x] 契約の無い Org・シートの無い人・権限の無い人で、違う理由コードになるテストが通る（`runtime/entitlement_test.go`。実際の iam は `scripts/e2e-iam.sh`）
- [x] 複数の Org に所属する人が、契約のある Org でだけ使えるテストが通る（`runtime/entitlement_test.go`）
- [x] iam に届かないとき、`stale_if_error` の間だけ前の結果を使うテストが通る（`adapters/iam/entitlements_test.go`）

## M3.10 再認証の案内

**ゴール**：権限が無いことと、認証をやり直せばできることを、画面が区別できる（ADR 0014、#20）。

### 完了条件

- [x] 権限が無い拒否と、認証が足りない拒否が、public の口でも区別できるテストが通る（`runtime/stepup_test.go`）
- [x] iam を起動した E2E で、認証をやり直すと同じ操作が通る（`scripts/e2e-iam.sh`、CI）

## M4 GraphQL

- SDL の生成と実行。フィールドの公開範囲の絞り込み
- フィールド・一覧の判定をまとめる（iam#153 が前提）

### 完了条件

- [ ] `min=partner` のフィールドが public の SDL に無く、クエリしても拒まれるテストが通る
- [ ] N 件の一覧の判定で、iam への問い合わせが1回になるテストが通る
- [ ] REST と GraphQL で、同じ操作に同じ拒否が返るテストが通る

## M5 イベント

- Stream・Event の定義
- WebSocket、SSE（REST の Stream）、Webhook（署名・再送・配信先の管理・配信時の認可。design.md 5.3、ADR 0008）、AsyncAPI の生成

### 完了条件

- [ ] 1つの Event が、WebSocket・SSE・Webhook の各購読者に届く E2E が通る
- [ ] Webhook の署名を受け手が検証でき、失敗した配信が設定どおり再送されるテストが通る
- [ ] 配信先の登録・一覧・削除で、ほかの Org の配信先を扱えないテストが通る
- [ ] 購読する Event の権限が無い主体は配信先を登録できず、権限を外されたあとの配信が送られないテストが通る（配信時の判定は iam の機能が入ってから）
- [ ] ループバック・プライベート・リンクローカルに解決される配信先へは接続しないテストが通る（`-dev` のループバックの http だけは例外として通ることも確かめる）
- [ ] 配信先には、持ち主と同じ Org の Event だけが届くテストが通る
- [ ] シークレットのローテーションの猶予期間に、新旧どちらのシークレットでも署名を検証できるテストが通る
- [ ] 購読中にトークンが失効すると、保証値以内に接続が切れるテストが通る

## M6 運用と拡張

- 契約の差分の検査（破壊的変更を CI で検出）
- トークンの対象の限定（iam の ADR 0112 で使えるようになったので M2 で前倒しした）
- SOAP / WSDL（必要になったら）

### 完了条件

- [x] マニフェストの版付けと互換性のルールを ADR で決めている（ADR 0016）
- [x] そのルールで、公開範囲ごとに次を破壊的変更として CI が検出するテストが通る：操作・フィールドの削除、必須の入力の追加、型の変更、公開範囲を狭めること（internal は比べない。ADR 0016。gRPC の `.proto` はまだ）
- [x] iam を起動した E2E で、対象の違う API 向けのトークンを拒む（`scripts/e2e-iam.sh`）
