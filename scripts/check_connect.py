"""The limits of the cloud's connect parser that this manifest can break.

Copied from ut-cloud pkg/manifest/connect.go (validateRelay, validatePairing and
the key names of its structs; read 2026-12-24 at 52ccfc3ef; closed refund
bodies: branch of ut-docs#8548 at aad7598fc). The parser refuses
unknown keys, and a block it refuses must never be released. This is a copy: the
real check is the cloud's own parser when a release is approved. Same copy as in ut-plugin-payment-teya.
A key that a newer parser knows is added here only after that parser is live.
"""
import re

NAME = re.compile(r"^[a-z][a-z0-9_]{0,31}$")
SEG = re.compile(r"^([A-Za-z0-9._~-]+|\{account\}|\{param:[a-z][a-z0-9_]{0,31}\})$")
TOP = set("provider flow kind custody labels partner_secrets partner_params client_auth scopes pkce send_redirect_uri "
          "refresh_rotates token_life_s headers partner_headers environments token account_info validate revoke webhooks "
          "pairing call_auth relay variants adapter".split())
PAIRING = set("kind transport start status pairing_id user_code state states terminal_id account_id expires_at ttl_s "
              "one_time_result".split())
RELAY = set("method path query body_max idempotency_header roles binding amount currency transport account_field "
            "account_query tip body_fields body_const fallback".split())
KIND = {"sessiontype", "transactiontype", "paymenttype", "requesttype", "operation", "operationtype"}
STATES = {"waiting", "connected", "expired", "failed", "cancelled"}


def pointer(p):
    return isinstance(p, str) and p.startswith("/") and len(p) <= 200


def check(c):
    errs = []

    def unknown(where, obj, known):
        for k in sorted(set(obj) - known):
            errs.append(f"connect{where}: unknown key {k}")

    unknown("", c, TOP)
    if len(c.get("scopes", [])) > 64:
        errs.append("connect.scopes: at most 64")
    p = c.get("pairing")
    if p:
        unknown(".pairing", p, PAIRING)
        if not 60 <= p.get("ttl_s", 0) <= 3600:
            errs.append("connect.pairing: ttl_s must be 60 to 3600 seconds")
        st = p.get("states", {})
        if not 1 <= len(st) <= 32 or any(v not in STATES or not 0 < len(k) <= 64 for k, v in st.items()):
            errs.append("connect.pairing: states must map 1 to 32 provider words to known states")
    ops = c.get("relay", {})
    if len(ops) > 24:
        errs.append("connect.relay: at most 24 relay ops")
    for n, op in sorted(ops.items()):
        def bad(msg, n=n):
            errs.append(f"connect.relay.{n}: {msg}")
        unknown(f".relay.{n}", op, RELAY)
        if not NAME.match(n):
            bad("not an op name")
        get, body = op.get("method") == "GET", op.get("body_max", 0)
        if op.get("method") not in ("GET", "POST", "PATCH", "PUT", "DELETE"):
            bad("method")
        path = op.get("path", "")
        if not path.startswith("/") or ".." in path or not all(SEG.match(s) for s in path.strip("/").split("/")):
            bad("path")
        q = op.get("query", [])
        if len(q) > 8:
            bad("at most 8 query names")
        for x in q:
            if not NAME.match(x):
                bad(f"query name {x} is not valid")
        if not 0 <= body <= 16384:
            bad("body_max must be 0 to 16384")
        if body and get:
            bad("a GET carries no body")
        r = op.get("roles", [])
        if not 1 <= len(r) <= 2 or set(r) - {"main", "additional"}:
            bad("roles must name main and/or additional")
        b = op.get("binding", "")
        if b not in ("", "authorize", "refund"):
            bad("binding")
        if b and (not body or not pointer(op.get("amount")) or (b == "authorize" and not pointer(op.get("currency")))):
            bad("binding needs a body, an amount and a currency pointer")
        if b and not get and not op.get("idempotency_header"):
            bad("a call that moves money needs an idempotency_header")
        if not b and (op.get("amount") or op.get("currency")):
            bad("amount and currency need a binding")
        f = op.get("body_fields", [])
        if len(f) > 32 or len(set(f)) != len(f) or not all(pointer(x) for x in f) or (f and not body):
            bad("body_fields: at most 32 different pointers, with a body")
        if f or op.get("body_const"):
            for x in (op.get("amount"), op.get("currency"), op.get("tip")):
                if x and x not in f:
                    bad(f"body_fields must list {x}")
            for x, v in op.get("body_const", {}).items():
                if x not in f or not 0 < len(v) <= 64:
                    bad(f"body_const {x}")
            for x in f:
                kind = x.rsplit("/", 1)[-1].lower().replace("_", "")
                if kind not in KIND:
                    continue
                v = op.get("body_const", {}).get(x)
                if v is None:
                    bad(f"body field {x} picks the kind of request: pin it in body_const")
                elif b != "refund" and "refund" in v.lower():
                    bad(f"body_const {x} is a refund: only an op with the refund binding may carry one")
        if b == "refund" and body and not f:
            bad("a refund body needs body_fields (a closed list)")
        if op.get("tip") and b != "authorize":
            bad("tip needs the authorize binding")
        if op.get("account_query") in q or (op.get("account_query") and not NAME.match(op["account_query"])):
            bad("account_query must be a name the plugin cannot send")
        if op.get("account_field") and not body:
            bad("account_field needs a body")
        if op.get("transport", "") not in ("", "sse") or (op.get("transport") and not get):
            bad("transport: only sse, on a GET")
    return errs
