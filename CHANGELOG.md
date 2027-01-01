# 変更の記録

書き方と版の付け方は [VERSIONING.md](VERSIONING.md)。

## 未公開

- 前段（WAF・CDN・ロードバランサー）が付けた要求の ID を、操作ログの `details.edge_request_id` に載せられる。口ごとに `runtime.AudienceConfig.EdgeIDHeader`（サイドカーは `-edge-id-header`）でヘッダーの名前を指定する。既定は今までどおり載せない

### 壊れる変更

- 操作ログに、成功した Query も残る（これまでは `define.Audit()` を付けたものだけ）。付けていないものには `details.routine: true` が付くので、SIEM に送る所でこれを除けば、送る量は今までと同じになる。出力先の容量を見直すこと。`AuditRequired` なら、操作ログを出せないときに読み取りも `internal` になる

## v0.1.0（2026-12-30）

最初の版。

- 操作の定義（`define`）から、公開範囲ごとの REST（OpenAPI 3.1）と gRPC（.proto）の口を作る
- プロセス内からの呼び出し（`Server.Invoke`）と、Go 以外の本体のためのサイドカー
- iam による認証・認可・契約の確認、行と項目の認可、レートリミット、操作ログ、呼び出しのまとめ
- 作る OpenAPI の応答は、フィールドを足せるように閉じない（要求は閉じたまま）
- `gen -server` で、REST の口を置く場所を OpenAPI に書く
- 操作に要るログインの強さを `define.MinAAL(2)`（マニフェストの `min_aal`）で、口の全部の操作に求める強さを `runtime.AudienceConfig.MinAAL` で書ける。足りないユーザーには `insufficient_user_authentication`（RFC 9470）を返す。強さは iam の `aal` を使うので、iam のフィーチャー `acr` が要る
- `port.Principal.AAL` と、サイドカーの本体に渡す主体の `aal`。OpenAPI には `x-min-aal` を書く
