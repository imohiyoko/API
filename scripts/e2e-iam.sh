#!/usr/bin/env bash
# iam を起動した E2E（roadmap.md M2）：サービスアカウントが client credentials で取ったトークン（RFC 8707）で例のサーバーを呼ぶ。
#   - 認証（イントロスペクション）、iam の authz:check（ロールの付与）とトークンのスコープによる判定の許可・拒否
#   - 口ごとのリソース（aud）で、ほかの口に向けたトークンを拒む
#   - Org に属するサービスアカウントは partner の口を呼べ、属さないものは呼べない
#   - 管理 API 向けの API キーは受けない
#   - 判定を問い合わせるトークンは client credentials で取る（IAM_ADMIN_CLIENT_ID・IAM_ADMIN_CLIENT_SECRET）
#   - internal の口は、Token Exchange で替えたユーザーのトークンだけを受け、直接持ち込まれたものを拒む（IAM_DELEGATED_USERS）
#   - 利用者のログイン → 2つのサービスの操作 → ログアウトが、iam の監査ログと各サービスの操作ログで、1つの sid で並ぶ（ADR 0011）
# 使い方：scripts/e2e-iam.sh（node が要る）
#   IAM_SRC に iam のソースのディレクトリを渡せばそれを使う。無ければ IAM_REF（既定は下の固定のコミット）を clone する。
set -euo pipefail
cd "$(dirname "$0")/.."
root=$(pwd)

IAM_REF=${IAM_REF:-f95923a026d28dd0d85602deb0b1b993ffbe4f8d}
work=$(mktemp -d)
trap 'kill "${iam_pid:-}" "${api_pid:-}" "${node_pid:-}" "${billing_pid:-}" 2>/dev/null || true; rm -rf "$work"' EXIT

if [ -z "${IAM_SRC:-}" ]; then
  git init -q "$work/iam-src"
  git -C "$work/iam-src" fetch -q --depth 1 https://github.com/imohiyoko/iam.git "$IAM_REF"
  git -C "$work/iam-src" checkout -q FETCH_HEAD
  IAM_SRC="$work/iam-src"
fi
(cd "$IAM_SRC" && go build -o "$work/iam" ./cmd/iam)
go build -o "$work/users" ./examples/users/cmd/users
go build -o "$work/api" ./cmd/api

public=http://localhost:18080
admin=http://127.0.0.1:18081
cat >"$work/iam.yaml" <<YAML
dev: true
server:
  public_addr: "localhost:18080"
  admin_addr: "127.0.0.1:18081"
  public_url: "$public"
storage: { driver: sqlite, path: "$work/iam.db", auto_migrate: "true" }
ephemeral: { driver: memory }
keystore: { driver: file, path: "$work/keys.json" }
event_sink: { driver: stdout }
notifier: { driver: dev }
features: [service_accounts, resource_indicators, org, token_exchange, entitlements, acr]
YAML

cd "$work"
./iam keys generate -out keys.json >/dev/null
./iam migrate -config iam.yaml >/dev/null
for f in service_accounts resource_indicators org token_exchange; do ./iam features enable -config iam.yaml "$f" >/dev/null 2>&1; done
owner=$(./iam service-account create -config iam.yaml -name e2e-owner -role realm:owner 2>/dev/null | grep '^sac_')
./iam serve -config iam.yaml >iam.log 2>&1 &
iam_pid=$!
wait_for() { # url
  for _ in $(seq 100); do curl -sf "$1" >/dev/null && return 0; sleep 0.1; done
  echo "FAIL: $1 did not come up"; cat iam.log users.log 2>/dev/null || true; exit 1
}
wait_for "$admin/healthz"

json() { python3 -c "import json,sys; s=sys.stdin.read()
try: print(json.loads(s)$1)
except Exception: sys.exit(\"bad response: \"+s)"; }
adm() { # path body
  curl -sS --fail-with-body -H "Authorization: Bearer $owner" -H 'Content-Type: application/json' "$admin$1" -d "$2"
}
service_account() { # name [org] -> "id secret"
  local id secret body="{\"name\":\"$1\"}"
  if [ -n "${2:-}" ]; then body="{\"name\":\"$1\",\"org_id\":\"$2\"}"; fi
  id=$(adm /v1/admin/service-accounts "$body" | json '["id"]')
  secret=$(adm "/v1/admin/service-accounts/$id/credentials" '{"type":"client_secret"}' | json '["secret"]')
  echo "$id $secret"
}
token() { # id secret resource scope
  curl -sSf -u "$1:$2" "$admin/v1/admin/token" -d grant_type=client_credentials -d "resource=$3" -d "scope=$4" | json '["access_token"]'
}

grant() { # service-account-id role-id
  adm /v1/admin/role-bindings "{\"role\":\"$2\",\"principal_type\":\"service_account\",\"principal_id\":\"$1\"}" >/dev/null
}

# イントロスペクションを呼ぶ連携先（このリソースサーバー）。
client=$(adm /v1/admin/clients '{"name":"users-api","redirect_uris":["https://users.example/cb"],"token_endpoint_auth_method":"client_secret"}')
client_id=$(json '["client_id"]' <<<"$client")
# 提携先の Org（owner のユーザーが要る）。
owner_user=$(adm /v1/admin/users '{"email":"owner@partner.example"}' | json '["user_id"]')
org=$(adm /v1/admin/orgs "{\"name\":\"partner\",\"owner_id\":\"$owner_user\"}" | json '["id"]')

# 操作の権限は、マニフェストから書き出した iam の権限のカタログ（iam の ADR 0121）に載せ、ロールで付与する（authz:check。iam#152）。
"$work/api" -manifest "$root/examples/users/api/manifest.yaml" iam-catalog -prefix users-api >catalog.json
adm /v1/admin/permission-catalogs "$(cat catalog.json)" >/dev/null
# 判定を問い合わせるサービスアカウントには、このカタログの authz:check だけを渡す（realm 全体の判定はさせない）。
checker_role=$(adm /v1/admin/roles '{"name":"users-api-checker","permissions":["authz:check"]}' | json '["id"]')
read -r checker_id checker_secret < <(service_account users-api-checker)
adm /v1/admin/role-bindings "{\"role\":\"$checker_role\",\"principal_type\":\"service_account\",\"principal_id\":\"$checker_id\",\"resource_type\":\"permission_catalog\",\"resource_id\":\"users-api\"}" >/dev/null
editor=$(adm /v1/admin/roles '{"name":"users-editor","permissions":["users-api.users:read","users-api.users:list","users-api.users:create","users-api.users:delete","users-api.users.notes:read"]}' | json '["id"]')
reader=$(adm /v1/admin/roles '{"name":"users-reader","permissions":["users-api.users:read","users-api.users:list"]}' | json '["id"]')
read -r internal_id internal_secret < <(service_account internal-caller)
read -r reader_id reader_secret < <(service_account internal-reader)
read -r public_id public_secret < <(service_account public-caller)
read -r partner_id partner_secret < <(service_account partner-caller "$org")
grant "$internal_id" "$editor"
grant "$reader_id" "$reader"
grant "$public_id" "$reader"
grant "$partner_id" "$reader"
all='users:read users:list users:create users:delete users.notes:read'
scopes='["users:read","users:list","users:create","users:delete","users.notes:read"]'
# introspection_clients でこのリソースサーバーだけが確かめられるようにする（iam の ADR 0120）。
resource() { # uri name service-accounts-json
  adm /v1/admin/oauth/resources "{\"uri\":\"$1\",\"name\":\"$2\",\"scopes\":$scopes,\"service_accounts\":$3,\"introspection_clients\":[\"$client_id\"]}" >/dev/null
}
resource https://users.internal "users internal" "[\"$internal_id\",\"$reader_id\"]"
resource https://users.partner "users partner" "[\"$partner_id\",\"$internal_id\"]"
resource https://users.example "users public" "[\"$public_id\"]"
internal_all=$(token "$internal_id" "$internal_secret" https://users.internal "$all")
internal_read=$(token "$internal_id" "$internal_secret" https://users.internal "users:read")
reader_all=$(token "$reader_id" "$reader_secret" https://users.internal "$all")
public_read=$(token "$public_id" "$public_secret" https://users.example "users:read")
partner_read=$(token "$partner_id" "$partner_secret" https://users.partner "users:read")
partner_list=$(token "$partner_id" "$partner_secret" https://users.partner "users:list")
no_org_partner=$(token "$internal_id" "$internal_secret" https://users.partner "users:read")

# 利用者の代わりに呼ぶ（Token Exchange。iam の ADR 0099）：利用者は web にログインし、サービス gateway がそのトークンを internal の口向けに替える。
oidc_client() { # name redirect-uri
  adm /v1/admin/clients "{\"name\":\"$1\",\"redirect_uris\":[\"$2\"],\"token_endpoint_auth_method\":\"client_secret\"}" | json '["client_id"] + " " + json.loads(s)["client_secret"]'
}
read -r web_id web_secret < <(oidc_client web https://web.example/cb)
read -r gateway_id gateway_secret < <(oidc_client gateway https://gateway.example/cb)
curl -sS --fail-with-body -X PUT -H "Authorization: Bearer $owner" -H 'Content-Type: application/json' "$admin/v1/admin/clients/$gateway_id/token-exchange" \
  -d "{\"audiences\":[\"https://users.internal\"],\"subject_clients\":[\"$web_id\"]}" >/dev/null
delegate() { python3 "$root/scripts/e2e_delegation.py" "$public" "$work/iam.log" "$web_id" "$web_secret" "$gateway_id" "$gateway_secret" https://users.internal; }
delegation=$(delegate)
read -r alice_id alice_web alice_delegated alice_sid alice_session <<<"$delegation"
adm /v1/admin/role-bindings "{\"role\":\"$reader\",\"principal_type\":\"user\",\"principal_id\":\"$alice_id\"}" >/dev/null

export IAM_PUBLIC_URL=$public IAM_ADMIN_URL=$admin \
  IAM_CLIENT_ID=$client_id IAM_CLIENT_SECRET=$(json '["client_secret"]' <<<"$client") \
  IAM_ADMIN_CLIENT_ID=$checker_id IAM_ADMIN_CLIENT_SECRET=$checker_secret IAM_DELEGATED_USERS=internal IAM_PERMISSION_CATALOG=users-api IAM_RESOURCE_INTERNAL=https://users.internal IAM_RESOURCE_PARTNER=https://users.partner IAM_RESOURCE_PUBLIC=https://users.example
./users serve >users.audit 2>users.log &
api_pid=$!
# 2つめのサービス：同じ操作を持つ Node.js の本体を、名前を billing にしたマニフェストのサイドカーで出す。
sed 's/^name: users$/name: billing/' "$root/examples/users/api/manifest.yaml" >billing.yaml
export API_SIDECAR_UPSTREAM_TOKEN=e2e-secret
PORT=3100 node "$root/examples/users-node/server.mjs" >node.log 2>&1 &
node_pid=$!
./api -manifest billing.yaml sidecar -audit -upstream http://127.0.0.1:3100 -listen internal=127.0.0.1:8190 >billing.audit 2>billing.log &
billing_pid=$!
# HTTP の口は別の goroutine で待ち受けるので、ログではなく3つの口すべてに繋がるまで待つ。
up() { curl -s -o /dev/null "http://127.0.0.1:8090/users" && curl -s -o /dev/null "http://127.0.0.1:8091/users" && curl -s -o /dev/null "http://127.0.0.1:8092/users" && curl -s -o /dev/null "http://127.0.0.1:8190/users" && curl -s -o /dev/null "http://127.0.0.1:3100/"; }
ready=
for _ in $(seq 100); do
  if up; then ready=1; break; fi
  kill -0 "$api_pid" 2>/dev/null || break
  sleep 0.1
done
[ -n "$ready" ] || { echo "FAIL: the server did not start"; cat users.log billing.log node.log; exit 1; }

expect() { # name want-status method url token [body]
  local got args=(-s -o "$work/body" -w '%{http_code}' -X "$3" -H "Authorization: Bearer $5" -H 'Content-Type: application/json')
  if [ $# -ge 6 ]; then args+=(-d "$6"); fi
  got=$(curl "${args[@]}" "$4")
  if [ "$got" != "$2" ]; then echo "FAIL: $1: want $2, got $got: $(cat "$work/body")"; exit 1; fi
  echo "ok: $1 ($got)"
}
internal=http://127.0.0.1:8090
partner=http://127.0.0.1:8091
pub=http://127.0.0.1:8092
expect "create with the internal token" 200 POST "$internal/users" "$internal_all" '{"name":"Ada","email":"ada@example.com"}'
grep -q '"id":"usr_1"' "$work/body" || { echo "FAIL: create: $(cat "$work/body")"; exit 1; }
expect "get with users:read" 200 GET "$internal/users/usr_1" "$internal_read"
# 項目の権限（users.notes:read）と、一覧の行ごとの判定（iam の authz:batch-check）。
note() { # want(yes|no) name
  local got=no; if grep -q '"note"' "$work/body"; then got=yes; fi
  [ "$got" = "$1" ] || { echo "FAIL: $2: want note=$1: $(cat "$work/body")"; exit 1; }
  echo "ok: $2 (note: $got)"
}
note no "the note without the scope users.notes:read"
expect "get with users.notes:read" 200 GET "$internal/users/usr_1" "$internal_all"
note yes "the note with users.notes:read"
expect "get without the role for notes" 200 GET "$internal/users/usr_1" "$reader_all"
note no "the note without the role"
expect "list" 200 GET "$internal/users" "$reader_all"
grep -q '"id":"usr_1"' "$work/body" || { echo "FAIL: list: $(cat "$work/body")"; exit 1; }
note no "the list without the role for notes"
expect "delete without users:delete" 403 DELETE "$internal/users/usr_1" "$internal_read"
grep -q scope_missing "$work/body" || { echo "FAIL: reason: $(cat "$work/body")"; exit 1; }
expect "delete without the role" 403 DELETE "$internal/users/usr_1" "$reader_all"
if grep -q scope_missing "$work/body"; then echo "FAIL: want iam's denial: $(cat "$work/body")"; exit 1; fi
expect "get on partner from the Org" 200 GET "$partner/users/usr_1" "$partner_read"
grep -q '"email"' "$work/body" && ! grep -q '"note"' "$work/body" || { echo "FAIL: partner projection: $(cat "$work/body")"; exit 1; }
# 契約（iam の ADR 0131）：契約の無い Org は not_in_plan、未払いは payment_required。上限は契約の値になる。
expect "export without a plan" 403 GET "$partner/users/export" "$partner_list"
grep -q not_in_plan "$work/body" || { echo "FAIL: reason: $(cat "$work/body")"; exit 1; }
plan=$(adm /v1/admin/entitlement-plans '{"service":"users-api","name":"pro","features":["users-api.export"],"limits":{"users-api.export_rows":0},"org_kinds":["shared"],"seat_mode":"all_members"}' | json '["id"]')
entitlement=$(adm /v1/admin/entitlements "{\"org_id\":\"$org\",\"plan_id\":\"$plan\",\"source\":\"manual\"}" | json '["id"]')
expect "export with the plan" 200 GET "$partner/users/export" "$partner_list"
grep -q '^\[\]$' "$work/body" || { echo "FAIL: the limit of the plan: $(cat "$work/body")"; exit 1; }
adm "/v1/admin/entitlements/$entitlement:suspend" '{"reason":"unpaid"}' >/dev/null
expect "export while unpaid" 403 GET "$partner/users/export" "$partner_list"
grep -q payment_required "$work/body" || { echo "FAIL: reason: $(cat "$work/body")"; exit 1; }
expect "partner without an Org" 403 GET "$partner/users/usr_1" "$no_org_partner"
grep -q principal_not_allowed "$work/body" || { echo "FAIL: reason: $(cat "$work/body")"; exit 1; }
expect "partner token on internal" 401 GET "$internal/users/usr_1" "$partner_read"
expect "internal token on partner" 401 GET "$partner/users/usr_1" "$internal_read"
expect "public token on internal" 401 GET "$internal/users/usr_1" "$public_read"
expect "internal token on public" 401 GET "$pub/users/usr_1" "$internal_all"
expect "get on public" 200 GET "$pub/users/usr_1" "$public_read"
expect "admin API key is not accepted" 401 GET "$internal/users/usr_1" "$owner"
expect "unknown token" 401 GET "$internal/users/usr_1" "sat_nope.nope"
expect "a service calling for a user" 200 GET "$internal/users/usr_1" "$alice_delegated"
expect "a service calling for a user without the role" 403 DELETE "$internal/users/usr_1" "$alice_delegated"
# 直近の認証が条件の付与（iam の ADR 0084・0093）：足りなければ RFC 9470 の 401、ログインし直せば同じ操作が通る（対象が無いので 404）。
deleter=$(adm /v1/admin/roles '{"name":"users-deleter","permissions":["users-api.users:delete"]}' | json '["id"]')
adm /v1/admin/role-bindings "{\"role\":\"$deleter\",\"principal_type\":\"user\",\"principal_id\":\"$alice_id\",\"condition\":{\"auth_within\":5}}" >/dev/null
sleep 6
expect "a user with an old login" 401 DELETE "$internal/users/usr_none" "$alice_delegated"
grep -q '"error":"insufficient_user_authentication".*"step_up":{"max_age":5}' "$work/body" || { echo "FAIL: step-up: $(cat "$work/body")"; exit 1; }
curl -s -o /dev/null -D - -X DELETE -H "Authorization: Bearer $alice_delegated" "$internal/users/usr_none" | tr -d '\r' |
  grep -qi '^www-authenticate: Bearer error="insufficient_user_authentication".*max_age="5"$' || { echo "FAIL: no RFC 9470 challenge"; exit 1; }
again=$(delegate)
read -r _ _ alice_again _ _ <<<"$again"
expect "the same user after logging in again" 404 DELETE "$internal/users/usr_none" "$alice_again"
expect "a user's own token on internal" 401 GET "$internal/users/usr_1" "$alice_web"
expect "delete with users:delete" 200 DELETE "$internal/users/usr_1" "$internal_all"

# ログインからログアウトまでを1つの sid でたどる。利用者が2つのサービスで操作し（同じ traceparent）、ログアウトする。
trace=0af7651916cd43dd8448eb211c80319c
adm /v1/admin/role-bindings "{\"role\":\"$editor\",\"principal_type\":\"user\",\"principal_id\":\"$alice_id\"}" >/dev/null
for url in "$internal" http://127.0.0.1:8190; do
  curl -sS --fail-with-body -o /dev/null -H "Authorization: Bearer $alice_delegated" -H 'Content-Type: application/json' \
    -H "Traceparent: 00-$trace-b7ad6b7169203331-01" "$url/users" -d '{"name":"Bob","email":"bob@example.com","note":"e2e-private-note"}'
done
curl -sS --fail-with-body -o /dev/null -X POST -H "Cookie: __Host-iam_session=$alice_session" -H "Origin: $public" "$public/v1/logout"
# iam は監査ログを少し遅れて出力先に出す。
for _ in $(seq 100); do grep -q "\"session.ended\".*\"sid\":\"$alice_sid\"" iam.log && break; sleep 0.1; done
python3 "$root/scripts/e2e_audit.py" "$alice_sid" "$alice_id" "$gateway_id" "$trace" iam.log users.audit billing.audit
for secret in "$alice_web" "$alice_delegated" "$internal_all" "$owner" e2e-private-note bob@example.com; do
  if grep -qF -- "$secret" users.audit billing.audit; then echo "FAIL: a token or an input value is in the audit log"; exit 1; fi
done
echo "ok: no tokens or input values in the audit logs"
cd "$root"
