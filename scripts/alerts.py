"""Consume one authenticated /v1/status response. Exit nonzero on any alert."""
import json
import os
import sys
from datetime import datetime, timezone


def alerts(status, now, queue_limit, unswept_limit):
    def age(value):
        if not value:
            return float("inf")
        return (now - datetime.fromisoformat(value.replace("Z", "+00:00"))).total_seconds()

    workers = status.get("workers") or {}
    if status["paused"]:
        yield "platform:paused"
    if status["mode"] != "demo":
        rec = workers.get("reconcile", {})
        if status["coverage"] != "healthy":
            yield "finance:coverage"
        if age(rec.get("success")) >= 360 or rec.get("failure"):
            yield "finance:reconciliation"
        if (rec.get("report") or {}).get("DurationMS", 0) >= 180000 or (
            age(status["reconcile_started"]) > 180 and age(rec.get("success")) > age(status["reconcile_started"])
        ):
            yield "platform:reconciliation_duration"
        if any(int(v) for v in (rec.get("report") or {}).get("FormerTreasury", {}).values()):
            yield "custody:former_treasury"
        scan = workers.get("scan", {})
        if age(status["last_block"]) >= 120 or age(scan.get("success")) >= 90 or scan.get("failure"):
            yield "platform:scan"
        if age(workers.get("rpc", {}).get("failure")) <= 120:
            yield "platform:rpc"
    if status["mode"] != "observe":
        if age(workers.get("work", {}).get("success")) >= 90:
            yield "platform:work"
        if (status["oldest_withdrawal_seconds"] or 0) >= queue_limit:
            yield "payments:queue_age"
        if int(status["unswept"]) > unswept_limit:
            yield "treasury:unswept"
    for field, role in (("failed_sweeps", "treasury"), ("unknown_broadcasts", "payments"),
                        ("work_errors", "payments"), ("quarantined", "custody"),
                        ("oversize", "compliance"), ("unmatched_outflows", "custody")):
        if status[field]:
            yield f"{role}:{field}"


if __name__ == "__main__":
    try:
        labels = list(alerts(json.load(sys.stdin), datetime.now(timezone.utc),
                             int(os.getenv("QUEUE_SECONDS", "300")), int(os.getenv("UNSWEPT_UNITS", "0"))))
    except (ValueError, KeyError, TypeError, AttributeError):
        sys.exit("platform:invalid_status")
    if labels:
        sys.exit("\n".join(labels))
