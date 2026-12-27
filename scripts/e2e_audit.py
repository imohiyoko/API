#!/usr/bin/env python3
"""scripts/e2e-iam.sh から呼ぶ：iam の監査ログと各サービスの操作ログを、SIEM で引くように sid だけで集めて確かめる。

使い方：e2e_audit.py <sid> <利用者の公開 ID> <代わりに呼んだサービスの id> <trace-id> <iam のログ> <users の操作ログ> <billing の操作ログ>
"""
import json
import sys

sid, user, gateway, trace, *files = sys.argv[1:]


def events(path):
    with open(path, encoding="utf-8") as f:
        for line in f:
            try:
                e = json.loads(line)
            except ValueError:
                continue  # iam のログには、監査ログではない行も混ざる
            if isinstance(e, dict) and e.get("sid") == sid and "type" in e and "time" in e:
                yield e


found = sorted((e for path in files for e in events(path)), key=lambda e: e["time"])
for e in found:
    print("   ", e["time"], e.get("service", "iam"), e["type"], e["result"], e["actor"].get("id", ""), e.get("trace_id", ""))


def check(ok, what):
    if not ok:
        sys.exit(f"FAIL: audit trail: {what}")


types = [(e.get("service", "iam"), e["type"], e["result"]) for e in found]
check(types and types[0] == ("iam", "session.created", "success"), "the first event is not the login")
check(types[-1][0] == "iam" and types.count(("iam", "session.ended", "success")) == 1, "the logout is not recorded once at the end")
for service in ("users", "billing"):
    created = [e for e in found if e.get("service") == service and e["type"] == "users.create"]
    check(len(created) == 1, f"{service}: want 1 users.create, got {len(created)}")
    e = created[0]
    check(e["result"] == "success" and e["actor"] == {"type": "user", "id": user}, f"{service}: actor {e['actor']} {e['result']}")
    check(e.get("act", {}).get("sub") == gateway and e.get("trace_id") == trace, f"{service}: act or trace_id is wrong")
check(("users", "users.delete", "failure") in types, "the denied delete is missing")
check(all(e["actor"].get("id") == user for e in found if e.get("service")), "another user's event has this sid")
print("ok: login, both services and logout are on one sid")
