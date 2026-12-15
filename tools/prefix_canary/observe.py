"""Offline, allowlisted canary observation; no network or credential access."""
import json
import re

EVENTS = {
    "openai_chat_completions.attempt_timing",
    "prefix_affinity.lookup",
    "prefix_affinity.preference",
    "prefix_affinity.completed",
}
FIELDS = set("request_id client_request_id attempt account_id outcome client_canceled account_slot_wait_ms http_connection_wait_ms http_connection_requests http_connections http_connections_reused forward_ttft_ms record_hit preferred_account_used write_ok".split())
EVENT_PATTERN = re.compile(r"(?<![\w.])(" + "|".join(re.escape(e) for e in sorted(EVENTS)) + r")(?![\w.])")


def parse_event(line, arm):
    """Accept JSON and zap console+JSON fields. Drop everything else."""
    try:
        row = json.loads(line)
        if not isinstance(row, dict):
            return None
        event = row.get("msg", row.get("message"))
    except ValueError:
        offset = line.find("{")
        if offset < 0:
            return None
        match = EVENT_PATTERN.search(line[:offset])
        if not match:
            return None
        event = match.group(1)
        try:
            row = json.loads(line[offset:])
        except ValueError:
            return None
        if not isinstance(row, dict):
            return None
    if event not in EVENTS:
        return None
    return {"arm": arm, "msg": event, **{k: v for k, v in row.items() if k in FIELDS}}


def response_identity(response):
    """The response client ID, not the submitted header, is billing identity."""
    return {"request_id": response.getheader("x-request-id"),
            "server_client_request_id": response.getheader("x-client-request-id")}


def correlate(records, usage_rows, events):
    index = {}
    for row in usage_rows:
        index.setdefault(row.get("request_id"), []).append(row)
    seen = set()
    result = []
    for row in records:
        cid = row.get("server_client_request_id")
        matches = index.get("client:" + cid, []) if cid else []
        duplicate = bool(cid and cid in seen)
        if cid:
            seen.add(cid)
        status = "matched"
        if not cid:
            status = "missing_response_client_id"
        elif duplicate:
            status = "duplicate_response_client_id"
        elif len(matches) != 1:
            status = "missing_usage" if not matches else "duplicate_usage"
        related = [e for e in events if cid and e.get("client_request_id") == cid and e.get("arm") == row.get("arm")]
        aligned = None
        if status == "matched":
            usage = row.get("usage") or {}
            cached = usage.get("cached_tokens", usage.get("prompt_cache_hit_tokens"))
            db = matches[0]
            if usage.get("prompt_tokens") is not None and cached is not None and usage.get("completion_tokens") is not None:
                aligned = (usage["prompt_tokens"] == db.get("input_tokens", 0) + db.get("cache_read_tokens", 0)
                           and cached == db.get("cache_read_tokens") and usage["completion_tokens"] == db.get("output_tokens"))
        result.append({"arm": row.get("arm"), "server_client_request_id": cid,
                       "status": status, "tokens_match": aligned, "event_count": len(related),
                       "timing_events": sum(e["msg"] == "openai_chat_completions.attempt_timing" for e in related),
                       "prefix_events": sum(e["msg"].startswith("prefix_affinity.") for e in related)})
    return result
