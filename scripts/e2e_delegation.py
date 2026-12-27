#!/usr/bin/env python3
"""scripts/e2e-iam.sh から呼ぶ：利用者を web の連携先にログインさせ、サービスの連携先がそのトークンを Token Exchange で替える。

使い方：e2e_delegation.py <iam の公開 URL> <iam のログ> <web の id> <web の secret> <サービスの id> <サービスの secret> <resource>
標準出力に「利用者の公開 ID、web のトークン、替えたトークン、ログインの系列（sid）、iam のセッションのトークン」を1行で出す。開発用の iam（notifier: dev）でだけ動く。
"""
import base64
import hashlib
import json
import re
import secrets
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

public, log, web_id, web_secret, svc_id, svc_secret, resource = sys.argv[1:]
redirect = "https://web.example/cb"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


opener = urllib.request.build_opener(NoRedirect)


def send(path, data=None, headers=None):
    req = urllib.request.Request(urllib.parse.urljoin(public, path), data=data, headers=headers or {})
    try:
        return opener.open(req)
    except urllib.error.HTTPError as e:
        if e.code in (302, 303):
            return e
        sys.exit(f"FAIL: {path.split('?')[0]}: {e.code} {e.read().decode()}")


def post_json(path, body):
    return json.load(send(path, json.dumps(body).encode(), {"Content-Type": "application/json"}))


def token(client_id, secret, form):
    basic = base64.b64encode(f"{client_id}:{secret}".encode()).decode()
    return json.load(send("/oauth2/token", urllib.parse.urlencode(form).encode(), {"Authorization": "Basic " + basic}))


def login_codes():
    with open(log, encoding="utf-8") as f:
        return re.findall(r'"to":"alice@example\.com","code":"(\d+)"', f.read())


def login_code(before):
    for _ in range(100):
        found = login_codes()
        if len(found) > before:  # 前のログインのコードを使わない
            return found[-1]
        time.sleep(0.1)
    sys.exit("FAIL: no login code in the iam log")


verifier = secrets.token_urlsafe(48)
challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
query = urllib.parse.urlencode({"client_id": web_id, "response_type": "code", "scope": "openid", "redirect_uri": redirect, "state": "s",
                                "nonce": "n", "code_challenge": challenge, "code_challenge_method": "S256"})
to_login = send("/oauth2/authorize?" + query).headers["Location"]
resume = urllib.parse.parse_qs(urllib.parse.urlparse(to_login).query)["return_to"][0]

sent = len(login_codes())
flow = post_json("/v1/login/email:start", {"email": "alice@example.com"})
session = post_json("/v1/login/email:verify", {"flow_id": flow["flow_id"], "code": login_code(sent), "return_token": True})
back = send(resume, headers={"Cookie": "__Host-iam_session=" + session["token"]}).headers["Location"]
code = urllib.parse.parse_qs(urllib.parse.urlparse(back).query)["code"][0]
web = token(web_id, web_secret, {"grant_type": "authorization_code", "code": code, "redirect_uri": redirect, "code_verifier": verifier})
kind = "urn:ietf:params:oauth:token-type:access_token"
out = token(svc_id, svc_secret, {"grant_type": "urn:ietf:params:oauth:grant-type:token-exchange", "subject_token": web["access_token"],
                                 "subject_token_type": kind, "requested_token_type": kind, "resource": resource})
payload = web["id_token"].split(".")[1]
claims = json.loads(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))
print(claims["sub"], web["access_token"], out["access_token"], claims["sid"], session["token"])
