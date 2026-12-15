"""Transport contract checks; no external network or model calls."""
import io
import json
import unittest
import urllib.error

import llm_verify


class FakeOpener:
    def __init__(self, response=None, error=None):
        self.response, self.error = response, error
        self.request = None

    def open(self, request, timeout):
        self.request = request
        if self.error:
            raise self.error
        return io.BytesIO(json.dumps(self.response).encode())


class ModelTransportTest(unittest.TestCase):
    def response(self, content='{"verdict":"unknown"}', finish="stop"):
        return {"choices": [{"message": {"content": content}, "finish_reason": finish}],
                "usage": {"prompt_tokens": 12, "completion_tokens": 8, "total_tokens": 20,
                          "prompt_cache_hit_tokens": 4, "provider_private_field": "secret"}}

    def test_usage_is_whitelisted_and_secrets_are_not_recorded(self):
        chat = llm_verify.make_chat(("https://example.invalid/v1", "test", "private-key"))
        opener = FakeOpener(self.response())
        self.assertEqual(chat([], opener=opener), {"verdict": "unknown"})
        self.assertEqual(chat.calls[0]["usage"]["total_tokens"], 20)
        self.assertEqual(chat.calls[0]["status"], "completed")
        self.assertGreaterEqual(chat.calls[0]["elapsed_ms"], 0)
        self.assertNotIn("private-key", json.dumps(chat.calls))
        self.assertNotIn("provider_private_field", json.dumps(chat.calls))
        self.assertEqual(json.loads(opener.request.data)["max_tokens"], 8192)

    def test_http_failure_records_status_without_response_body(self):
        chat = llm_verify.make_chat(("https://example.invalid/v1", "test", "private-key"))
        error = urllib.error.HTTPError("https://example.invalid/private-key", 429, "secret", {}, None)
        self.addCleanup(error.close)
        with self.assertRaisesRegex(RuntimeError, r"LLM request failed \(HTTPError\)"):
            chat([], opener=FakeOpener(error=error))
        self.assertEqual(chat.calls[0]["http_status"], 429)
        self.assertNotIn("secret", json.dumps(chat.calls))
        self.assertNotIn("private-key", json.dumps(chat.calls))

    def test_invalid_or_truncated_reply_is_not_a_success(self):
        for content, finish in [("not JSON", "stop"), ('{"verdict":"confirmed"}', "length"), (None, "stop")]:
            with self.subTest(content=content, finish=finish):
                chat = llm_verify.make_chat(("https://example.invalid/v1", "test", ""))
                with self.assertRaises(RuntimeError):
                    chat([], opener=FakeOpener(self.response(content, finish)))
                self.assertEqual(chat.calls[0]["status"], "failed")
                self.assertEqual(chat.calls[0]["usage"]["total_tokens"], 20)


if __name__ == "__main__":
    unittest.main()
