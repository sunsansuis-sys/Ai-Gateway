import http.client,json,time,uuid
APPS={}
MODEL="gpt-4o-mini"
RUN="local"
def probe(arm, family, repeat, key):
    # Independent cache prefixes per arm/family avoid A warming B's prompt.
    # A unique suffix changes the old first-user session seed every request.
    prefix = f"Synthetic gateway cache verification {RUN} {arm} {family}.\n"
    prefix += "The following numbered records are synthetic and contain no personal data.\n"
    prefix += "".join(f"Record {i:03d}: north sensor reports stable temperature and normal pressure.\n" for i in range(90))
    prompt = prefix + f"\nTrial {repeat:02d}. Reply with only OK. Do not summarize the records."
    payload = {"model": MODEL, "messages": [{"role": "user", "content": prompt}],
               "stream": True, "stream_options": {"include_usage": True}, "max_tokens": 32,
               "temperature": 0, "thinking": {"type": "disabled"}}
    cid = str(uuid.uuid4())
    record = {"arm": arm, "family": family, "repeat": repeat, "phase": "first" if repeat == 0 else "repeat",
              "client_request_id": cid, "client_text_ttft_ms": None, "client_reasoning_ttft_ms": None,
              "http_status": None, "done": False, "finish_reason": None, "error": None, "usage": None}
    conn = http.client.HTTPConnection("127.0.0.1", APPS[arm][1], timeout=45)
    start = time.perf_counter()
    deadline = start + 75
    try:
        conn.request("POST", "/v1/chat/completions", json.dumps(payload).encode(),
                     {"Content-Type": "application/json", "Authorization": "Bearer " + key, "X-Client-Request-ID": cid})
        res = conn.getresponse()
        record["http_status"] = res.status
        record["request_id"] = res.getheader("x-request-id")
        if res.status != 200:
            record["error"] = "http_error"
            raw_error=res.read(4096)
            try:
                error=json.loads(raw_error).get('error',{})
                code=error.get('code')
                record['gateway_error_code']=code if code in ('gateway_queue_full','gateway_concurrency_limit','gateway_wait_timeout') else 'other'
                message=str(error.get('message','')).lower()
                record['rejection_category']=next((label for token,label in [('pending','queue_full'),('concurrency','concurrency'),('rate limit','rate_limit'),('available','no_available')] if token in message),'other')
            except (ValueError,AttributeError): record['rejection_category']='unparsed' 
        else:
            # Chat SSE contains one JSON data line per event. Comments and role-only
            # frames do not count as first text. Missing usage is never replaced by zero.
            for line in res:
                if time.perf_counter() > deadline:
                    record["error"] = "stream_deadline"
                    break
                if not line.startswith(b"data:"):
                    continue
                raw = line[5:].strip()
                if raw == b"[DONE]":
                    record["done"] = True
                    break
                chunk = json.loads(raw)
                if chunk.get("error"):
                    record["error"] = "sse_error"
                    break
                usage = chunk.get("usage")
                if isinstance(usage, dict):
                    safe = {k: usage[k] for k in ("prompt_tokens", "completion_tokens", "total_tokens", "prompt_cache_hit_tokens", "prompt_cache_miss_tokens") if isinstance(usage.get(k), (int, float))}
                    details = usage.get("prompt_tokens_details") or {}
                    if isinstance(details.get("cached_tokens"), (int, float)):
                        safe["cached_tokens"] = details["cached_tokens"]
                    record["usage"] = safe
                for choice in chunk.get("choices") or []:
                    delta = choice.get("delta") or {}
                    elapsed = round((time.perf_counter() - start) * 1000, 3)
                    if delta.get("content") and record["client_text_ttft_ms"] is None:
                        record["client_text_ttft_ms"] = elapsed
                    if delta.get("reasoning_content") and record["client_reasoning_ttft_ms"] is None:
                        record["client_reasoning_ttft_ms"] = elapsed
                    if choice.get("finish_reason"):
                        record["finish_reason"] = choice["finish_reason"]
            if not record["done"] and not record["error"]:
                record["error"] = "incomplete_stream"
            if record["client_text_ttft_ms"] is None and not record["error"]:
                record["error"] = "no_text_output"
    except Exception as exc:
        record["error"] = type(exc).__name__
    finally:
        record["elapsed_ms"] = round((time.perf_counter() - start) * 1000, 3)
        conn.close()
    return record
