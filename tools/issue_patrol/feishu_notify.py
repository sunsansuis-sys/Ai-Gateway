"""Feishu app + Bitable notification for issue-patrol. Opt-in (--notify); off by default.

Credentials come only from process environment (FEISHU_APP_ID / FEISHU_APP_SECRET /
FEISHU_BITABLE_APP_TOKEN / FEISHU_BITABLE_TABLE_ID / optional FEISHU_CHAT_ID) and are
never written to disk or echoed into errors. Human-owned table columns (复核状态/复核人/
备注) are initialized once at creation and never included in updates. Message dedup uses
the sha256 of the exact sent text; row dedup uses a machine-field fingerprint. Any send
failure is recorded and NOT advanced in state, so the next --notify run retries it.
External writes happen only when --notify is present.
"""
from __future__ import annotations

import hashlib
from decimal import Decimal, InvalidOperation
import json
import os
import re
import uuid
import urllib.error
import urllib.parse
import urllib.request

API_BASE = "https://open.feishu.cn/open-apis"   # fixed host; no configurable injection
MACHINE_COLUMNS = ("标题", "链接", "固定提交", "机器状态", "支付强制", "引文数", "上下文数", "最近扫描")
HUMAN_INIT_COLUMN = "复核状态"
HUMAN_INIT_VALUE = "待复核"
FIELD_TYPES = {"Issue": 2, "标题": 1, "链接": 1, "固定提交": 1, "机器状态": 1,
               "支付强制": 7, "引文数": 2, "上下文数": 2, "最近扫描": 1, "复核状态": 1}


def validate_fields(fields):
    available = {f['field_name']: f['type'] for f in fields}
    errors = [f"{name}: expected type {kind}, got {available.get(name, 'missing')}"
              for name, kind in FIELD_TYPES.items() if available.get(name) != kind]
    if errors:
        raise ValueError("feishu table schema mismatch: " + "; ".join(errors))


def field_equals(actual, expected):
    # Bitable numeric fields can be returned as decimal strings (including zero).
    if type(expected) in (int, float):
        if isinstance(actual, bool) or not isinstance(actual, (int, float, str)):
            return False
        try:
            value = Decimal(str(actual))
            return value.is_finite() and value == Decimal(str(expected))
        except InvalidOperation:
            return False
    if isinstance(expected, str) and isinstance(actual, list):
        actual = ''.join(part.get('text', '') for part in actual if isinstance(part, dict))
    if isinstance(expected, bool):
        return isinstance(actual, bool) and actual == expected
    return actual == expected


def validate_readback(record, expected):
    fields = record.get('fields') or {}
    for name, value in expected.items():
        actual = fields.get(name)
        if not field_equals(actual, value):
            raise RuntimeError(f'feishu row readback mismatch: {name}')


def config_from_env() -> dict:
    missing = [name for name in ("FEISHU_APP_ID", "FEISHU_APP_SECRET", "FEISHU_BITABLE_APP_TOKEN",
                                 "FEISHU_BITABLE_TABLE_ID") if not os.environ.get(name, "").strip()]
    if missing:
        raise ValueError("--notify requires " + ",".join(missing) + " in the process environment")
    return {
        "app_id": os.environ["FEISHU_APP_ID"].strip(),
        "app_secret": os.environ["FEISHU_APP_SECRET"].strip(),
        "app_token": os.environ["FEISHU_BITABLE_APP_TOKEN"].strip(),
        "table_id": os.environ["FEISHU_BITABLE_TABLE_ID"].strip(),
        "chat_id": os.environ.get("FEISHU_CHAT_ID", "").strip(),
    }


def make_client(config: dict):
    """Real Feishu client (standard library only). Tests inject a fake with the same methods.

    Contract notes verified against open.feishu.cn docs:
    - tenant_access_token/internal returns the token at the TOP level (not under data).
    - Bitable create/update request bodies wrap column values as {"fields": {...}}.
    - Notify state is namespaced by target fingerprint (chat+app_token+table_id), so
      switching group or table never reuses old record_ids and never dedups against the
      previous target's history.
    """
    token = {"value": None}
    for name in ('app_id', 'app_token', 'table_id', 'chat_id'):
        if config.get(name) and not re.fullmatch(r'[A-Za-z0-9_-]+', config[name]):
            raise ValueError(f"invalid Feishu identifier: {name}")
    target_fp = _fp(["v1", config["chat_id"], config["app_token"], config["table_id"]])[:16]

    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            raise RuntimeError("feishu redirect refused")
    opener = urllib.request.build_opener(NoRedirect())

    def _raw(path, body, method="POST", auth=True, retry=True):
        data = json.dumps(body, ensure_ascii=False).encode() if body is not None else None
        req = urllib.request.Request(API_BASE + path, data, {"Content-Type": "application/json; charset=utf-8"}, method=method)
        if auth:
            if token["value"] is None:
                payload = _raw("/auth/v3/tenant_access_token/internal",
                               {"app_id": config["app_id"], "app_secret": config["app_secret"]}, auth=False)
                # Token lives at the top level of this response, NOT under "data".
                value = payload.get("tenant_access_token")
                if payload.get("code") != 0 or not isinstance(value, str) or not value:
                    raise RuntimeError(f"feishu auth failed code={payload.get('code')}")
                token["value"] = value
            req.add_header("Authorization", "Bearer " + token["value"])
        try:
            with opener.open(req, timeout=30) as response:
                payload = json.loads(response.read(1_000_000))
        except urllib.error.HTTPError as exc:
            code = exc.code
            exc.close()
            raise RuntimeError(f"feishu HTTP {code}") from None
        except Exception as exc:
            raise RuntimeError(f"feishu request failed ({type(exc).__name__})") from None
        if payload.get("code") != 0:
            if auth and payload.get("code") in (99991661, 99991663, 99991664):
                token["value"] = None
                if retry:
                    return _raw(path, body, method, auth, retry=False)
            raise RuntimeError(f"feishu api failed code={payload.get('code')}")
        return payload

    def _request(path, body, method="POST", auth=True):
        return _raw(path, body, method, auth).get("data") or {}

    def send_text(text):
        if not config["chat_id"]:
            raise RuntimeError("FEISHU_CHAT_ID not configured")
        data = _request(f"/im/v1/messages?receive_id_type=chat_id",
                 {"receive_id": config["chat_id"], "msg_type": "text",
                  "content": json.dumps({"text": text[:3500]}, ensure_ascii=False),
                  "uuid": str(uuid.uuid5(uuid.NAMESPACE_URL, target_fp + text[:3500]))})
        if not data.get('message_id'):
            raise RuntimeError('feishu send returned no message_id')
        return data['message_id']

    def preflight():
        fields, page = [], ''
        for _ in range(10):
            data = _request(f"/bitable/v1/apps/{config['app_token']}/tables/{config['table_id']}/fields?page_size=100"
                            + ('&page_token=' + urllib.parse.quote(page) if page else ''), None, method='GET')
            fields.extend(data.get('items') or [])
            if not data.get('has_more'):
                break
            page = data.get('page_token') or ''
            if not page:
                raise RuntimeError('feishu field pagination missing cursor')
        else:
            raise RuntimeError('feishu field paging limit reached')
        validate_fields(fields)
        chat_name = None
        if config['chat_id']:
            chat = _request('/im/v1/chats/' + config['chat_id'], None, method='GET')
            chat_name = chat.get('name')
        return {'schema': 'valid', 'has_chat': bool(config['chat_id']), 'chat_name': chat_name}

    def get_record(record_id):
        data = _request(f"/bitable/v1/apps/{config['app_token']}/tables/{config['table_id']}/records/{record_id}",
                        None, method='GET')
        return data.get('record') or {}

    def _list_records():
        records, page_token = [], None
        for _ in range(10):  # bounded paging
            query = f"/bitable/v1/apps/{config['app_token']}/tables/{config['table_id']}/records?page_size=500"
            if page_token:
                query += "&page_token=" + urllib.parse.quote(page_token)
            data = _request(query, None, method="GET")
            records.extend(data.get("items") or [])
            if not data.get("has_more"):
                return records
            page_token = data.get("page_token")
        raise RuntimeError("feishu bitable exceeded paging limit")

    def find_record(source, number):
        link = f"https://github.com/{source}/issues/{number}"
        for record in _list_records():
            fields = record.get("fields") or {}
            if field_equals(fields.get("Issue"), number) and link in str(fields.get("链接") or ""):
                return record.get("record_id")
        return None

    def create_record(fields):
        # Bitable write APIs require the column values wrapped under "fields".
        data = _request(f"/bitable/v1/apps/{config['app_token']}/tables/{config['table_id']}/records",
                        {"fields": fields})
        return (data.get("record") or {}).get("record_id")

    def update_record(record_id, fields):
        _request(f"/bitable/v1/apps/{config['app_token']}/tables/{config['table_id']}/records/{record_id}",
                 {"fields": fields}, method="PUT")

    return {"send_text": send_text, "find_record": find_record,
            "create_record": create_record, "update_record": update_record,
            "preflight": preflight, "get_record": get_record,
            "has_chat": bool(config["chat_id"]), "target_fp": target_fp}


def _fp(parts) -> str:
    return hashlib.sha256(json.dumps(parts, ensure_ascii=False, sort_keys=True).encode()).hexdigest()


def machine_fields(item: dict, commit: str, scan_time: str) -> dict:
    llm = item.get("llm") or {}
    return {
        "标题": item["title"][:250],
        "链接": f"https://github.com/{item['source']}/issues/{item['number']}",
        "固定提交": commit[:12],
        "机器状态": item["review_status"] + (("/" + str(llm.get("final_verdict"))) if llm.get("status") == "completed" else ""),
        "支付强制": bool(item.get("mandatory_payment_review")),
        "引文数": len(item.get("evidence", [])),
        "上下文数": len(item.get("context", [])),
        "最近扫描": scan_time,
    }


def create_fields(item: dict, commit: str, scan_time: str) -> dict:
    fields = {"Issue": int(item["number"]), HUMAN_INIT_COLUMN: HUMAN_INIT_VALUE}
    fields.update(machine_fields(item, commit, scan_time))
    return fields


def build_message(manifest: dict, findings_count: int, queue: list, output_name: str) -> str:
    payment = sum(1 for item in queue if item.get("mandatory_payment_review"))
    count_label = '本次同步' if manifest.get('delivery_only') else '本轮新增/变化'
    return (f"Issue 巡检 {manifest['source']} @ {manifest['commit'][:8]}："
            f"{count_label} {findings_count} 项；待复核队列 {len(queue)} 项（支付强制 {payment}）；"
            f"输出目录 {output_name}。支付与所有候选结论均需人工复核，工具不自动关闭。")


def require_deliverable(manifest, queue):
    for record in [manifest, *queue]:
        if record.get('local_only') or str(record.get('commit', '')).startswith('worktree-'):
            raise ValueError('local worktree evidence cannot be delivered')
        if manifest.get('commit') and record.get('commit', manifest['commit']) != manifest['commit']:
            raise ValueError('delivery requires one fixed commit')


def sync(state: dict, manifest: dict, findings_count: int, queue: list, client, redact, output_name: str) -> dict:
    require_deliverable(manifest, queue)
    # All notification progress is namespaced per target (group+table). Switching either
    # produces a fresh scope: no stale dedup hits, no reuse of old-table record ids.
    target = client.get("target_fp", "default")
    scoped = state.setdefault("notify", {}).setdefault("targets", {}).setdefault(
        target, {"messages": {}, "rows": {}})
    rows = scoped.setdefault("rows", {})
    messages = scoped.setdefault("messages", {})
    scan_time = manifest["created_at"]
    summary = {"target_fp": target, "created": 0, "updated": 0, "skipped_rows": 0,
               "message": "skipped_no_chat", "errors": []}
    for item in sorted(queue, key=lambda x: (x["source"], x["number"])):
        key = f"{item['source']}#{item['number']}"
        item_commit = item.get('commit', manifest['commit'])
        fp = _fp(["v1", key, machine_fields(item, item_commit, "")])
        known = rows.get(key)
        if known and known.get("content_fp") == fp:
            summary["skipped_rows"] += 1
            continue
        try:
            record_id = (known or {}).get("record_id")
            if not record_id:
                record_id = client["find_record"](item["source"], item["number"])
            if record_id:
                client["update_record"](record_id, machine_fields(item, item_commit, scan_time))
                summary["updated"] += 1
            else:
                record_id = client["create_record"](create_fields(item, item_commit, scan_time))
                if not record_id:
                    raise RuntimeError("feishu create returned no record_id")
                summary["created"] += 1
            if client.get('get_record'):
                validate_readback(client['get_record'](record_id), machine_fields(item, item_commit, scan_time))
            rows[key] = {"record_id": record_id, "content_fp": fp}
        except (RuntimeError, ValueError) as exc:
            # Failed rows are NOT advanced; the next --notify run retries this item.
            summary["errors"].append({"key": key, "stage": "row", "error": redact(str(exc))[:200]})
    text = build_message(manifest, findings_count, queue, output_name)
    # Dedup key = source + commit + the machine-column signature of every queued item.
    # It intentionally ignores findings_count so an unchanged queue never re-notifies, while any
    # queue membership / status / payment / evidence-count change produces a fresh digest.
    queue_key = _fp([manifest["source"], manifest["commit"],
                     sorted(json.dumps(machine_fields(item, item.get('commit', manifest['commit']), ""), ensure_ascii=False, sort_keys=True)
                            for item in queue)])
    text += f"\n结果版本：{queue_key[:16]}"
    if not client.get("has_chat", True):
        summary["message"] = "skipped_no_chat"
    elif queue_key in messages:
        summary["message"] = "deduped"
    elif not queue and findings_count == 0:
        summary["message"] = "skipped_empty"
    else:
        try:
            message_id = client["send_text"](text)
            if isinstance(message_id, str):
                summary['message_id'] = message_id
            messages[queue_key] = scan_time
            summary["message"] = "sent"
        except (RuntimeError, ValueError) as exc:
            summary["message"] = "failed"
            summary["errors"].append({"stage": "message", "error": redact(str(exc))[:200]})
    summary["queue_key"] = queue_key[:16]
    return summary
