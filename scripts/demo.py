"""Exercise the local Compose sandbox with an isolated customer."""
import json
import os
import secrets
import subprocess
import time
from urllib import error, request

base = "http://127.0.0.1:" + str(int(os.getenv("LOOM_PORT", "18083")))
http = request.build_opener(request.ProxyHandler({}))


def key(role):
    return subprocess.check_output(
        ["docker", "compose", "exec", "-T", "api", "/bin/loomd", role + "-key"],
        text=True,
    ).strip()


def call(path, auth="", data=None, idem="", method=None, expect=200):
    req = request.Request(base + path, method=method)
    if auth:
        req.add_header("Authorization", "Bearer " + auth)
    if idem:
        req.add_header("Idempotency-Key", idem)
    if data is not None:
        req.data = json.dumps(data).encode()
        req.add_header("Content-Type", "application/json")
    try:
        with http.open(req, timeout=5) as res:
            if res.status != expect or res.headers["X-Wallet-Mode"] != "demo":
                raise RuntimeError("unexpected response")
            return json.load(res)
    except error.HTTPError as ex:
        if ex.code != expect:
            raise RuntimeError(f"{path} returned {ex.code}") from None


def check(ok, label):
    if not ok:
        raise RuntimeError(label)
    print(label)


def review(op, choice):
    return call("/v1/operations/" + op["ID"] + "/review", ops,
                {"Decision": choice, "Evidence": "local-check"})


def wait(op):
    for _ in range(50):
        if call("/v1/operations/" + op["ID"], app)["State"] == "confirmed":
            return
        time.sleep(0.2)
    raise RuntimeError("operation timed out")


if __name__ == "__main__":
    for _ in range(30):
        try:
            if call("/health")["mode"] == "demo":
                break
        except error.URLError:
            time.sleep(1)
    else:
        raise RuntimeError("demo unavailable")
    app, ops = key("app"), key("ops")
    owner = secrets.token_hex(8)
    path = "/v1/wallets/" + owner
    call(path, ops, method="PUT", expect=401)
    a = call(path, app, method="PUT")
    check(a == call(path, app, method="PUT"), "Same customer, same address")
    d = call("/v1/demo/deposits", ops, {"Owner": owner, "Amount": "1000"}, owner)
    check(call(path, app)["Available"] == "0", "No credit before approval")
    review(d, "approve")
    review(d, "approve")
    check(call(path, app)["Available"] == "998", "One credit after two approvals")
    payload = {"Owner": owner, "Destination": d["Source"], "Amount": "200"}
    w = call("/v1/withdrawals", app, payload, owner)
    check(call(path, app)["Reserved"] == "203", "Amount and fee reserved")
    call("/v1/withdrawals", app, dict(payload, Amount="201"), owner, expect=409)
    review(w, "reject")
    check(call(path, app)["Available"] == "998", "Rejected withdrawal released")
    w = call("/v1/withdrawals", app, payload, owner + "-2")
    review(w, "approve")
    wait(w)
    b = call(path, app)
    check(b["Available"] == "795" and b["Reserved"] == "0", "Final balance 795, reserved 0")
    for kind in ("cold", "refill"):
        wait(call("/v1/treasury", ops, {"Kind": kind, "Amount": "10"}, owner))
    check(call(path, app) == b, "Treasury transfers leave customer balances unchanged")
    check(call("/v1/status", ops)["mode"] == "demo", "Sandbox verified")
