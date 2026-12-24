#!/usr/bin/env bash
# validate.sh must refuse a connect block that the cloud's parser refuses
# (ut-cloud pkg/manifest/connect.go): there, one bad block stops every provider.
set -uo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
check() { # name, python that changes m, text the refusal must hold ("" = must pass)
  python3 - "$tmp/m.json" "$2" <<'PY'
import json, sys
m = json.load(open("manifest.json")); c = m["connect"]
exec(sys.argv[2])
json.dump(m, open(sys.argv[1], "w"))
PY
  out=$(scripts/validate.sh "$tmp/m.json" 2>&1); rc=$?
  if [ -z "$3" ]; then ok=$([ $rc -eq 0 ] && echo y); else ok=$([ $rc -ne 0 ] && grep -qF "$3" <<<"$out" && echo y); fi
  if [ "$ok" = y ]; then echo "ok   [$1]"; else echo "FAIL [$1] rc=$rc: $out"; fail=1; fi
}
check "the shipped manifest" "pass" ""
check "a query name the parser refuses" 'c["relay"]["intent_get"]["query"] = ["returnCanceled"]' "query name returnCanceled is not valid"
check "body too big" 'c["relay"]["intent_create"]["body_max"] = 16385' "body_max"
check "no role" 'c["relay"]["refund"]["roles"] = []' "roles"
check "a bound op without a key" 'del c["relay"]["refund"]["idempotency_header"]' "idempotency_header"
check "a key the parser does not know" 'c["relay"]["refund"]["note"] = "x"' "unknown key"
check "an open refund body" 'del c["relay"]["refund"]["body_fields"]' "a refund body needs body_fields"
check "a session type that is not pinned" 'del c["relay"]["session_create"]["body_const"]' "pin it in body_const"
check "a refund in an op without the refund binding" 'c["relay"]["session_create"]["body_const"]["/details/sessionType"] = "UnlinkedRefund"' "only an op with the refund binding"
check "too many ops" 'c["relay"].update({"op_%d" % i: c["relay"]["intent_get"] for i in range(20)})' "at most 24"
exit $fail
