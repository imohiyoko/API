# 0014. 認証が足りない拒否は、権限の拒否と分けて RFC 9470 の形で返す

- 状態: 承認
- 日付: 2026-12-27
- 関連: [design.md](../design.md) 6章、[0004](0004-iam-via-ports.md)、[0012](0012-field-and-row-authz.md)、iam の ADR 0084・0093

## 背景

給与の閲覧や振込の承認では、権限に加えて、直近の本人確認や多要素を求めることがある。iam の `authz:check` は、足りなければ
`allowed: false` と必要な認証（`step_up`）を返すが、アダプタが捨てていた。public の口は理由も見せないので、画面からは「権限が無い」と
「もう一度ログインすればできる」の区別が付かなかった。

## 決定

- `port.Decision` に `StepUp`（`ACRValues`・`MaxAge`）を足す。iam のアダプタは `step_up` を入れる
- エラーの種類 `insufficient_user_authentication` を足す。`define.Denied` が、判定から `permission_denied` とどちらにするかを決める。
  ハンドラーの `define.Require` も同じ
- REST は RFC 9470 の 401 と `WWW-Authenticate`。別オリジンの画面はヘッダーを読めないことがあるので、本文にも `step_up` を載せる
- gRPC は `UNAUTHENTICATED` と、`ErrorInfo` の metadata の `acr_values`・`max_age`
- 必要な認証は、どの公開範囲でも見せる。iam が「この条件だけが足りない」と判定した後なので、本人が持つ権限のことしか分からない。
  理由のコード（`condition.auth_age` など）は今までどおり公開範囲に従う
- サービスアカウントには載せず、`permission_denied` のままにする。ログインし直せないため

## 結果

- 画面は、必要な認証を付けて iam の認可エンドポイントに送り、戻ってから同じ操作をやり直せる
- 権限の要る項目（ADR 0012）が認証の不足で落ちるときは、項目が無いだけで、認証を促さない。促したい操作は `define.Require` を使う
- iam のフィーチャー `acr` が動いていなければ `step_up` が無いので、今までと同じ `permission_denied` になる
- 今まで 403 だった応答が 401 になることがある。401 でトークンを捨ててログアウトさせる画面は、`error` を見て分ける

## 検討した代替案

- `permission_denied` のまま `step_up` だけ足す：RFC 9470 に対応したクライアントが気付けない
- `unauthenticated` にまとめる：トークンが使えないことと区別できず、取り直しても同じ所で拒まれ続ける
