import json
import unittest
from observe import correlate, parse_event, response_identity


class ObservationTests(unittest.TestCase):
    def test_json_and_console_are_equivalent_and_allowlisted(self):
        fields = {"client_request_id": "server-1", "record_hit": True, "api_key": "do-not-export"}
        event = "prefix_affinity.lookup"
        expected = {"arm": "on", "msg": event, "client_request_id": "server-1", "record_hit": True}
        self.assertEqual(expected, parse_event(json.dumps({"msg": event, **fields}), "on"))
        self.assertEqual(expected, parse_event("timestamp\tINFO\t" + event + "\t" + json.dumps(fields), "on"))
        for invalid in ("garbage", "[]", '{"msg":"unrelated"}', event + " {invalid}"):
            self.assertIsNone(parse_event(invalid, "on"))

    def test_response_identity_and_usage_join(self):
        class Response:
            def getheader(self, key):
                return {"x-request-id": "http-1", "x-client-request-id": "server-1"}.get(key)
        row = {"arm": "on", "client_request_id": "submitted-ignored", **response_identity(Response()),
               "usage": {"prompt_tokens": 1223, "cached_tokens": 1024, "completion_tokens": 1}}
        usage = [{"request_id": "client:server-1", "input_tokens": 199, "cache_read_tokens": 1024, "output_tokens": 1}]
        events = [{"arm": "on", "msg": "prefix_affinity.lookup", "client_request_id": "server-1"},
                  {"arm": "off", "msg": "prefix_affinity.lookup", "client_request_id": "server-1"}]
        linked = correlate([row], usage, events)[0]
        self.assertEqual("matched", linked["status"])
        self.assertTrue(linked["tokens_match"])
        self.assertEqual(1, linked["event_count"])
        self.assertEqual("duplicate_usage", correlate([row], usage * 2, [])[0]["status"])
        self.assertEqual("duplicate_response_client_id", correlate([row, row], usage, [])[1]["status"])
        self.assertEqual("missing_usage", correlate([row], [], [])[0]["status"])
        row["usage"]["cached_tokens"] = 1
        self.assertFalse(correlate([row], usage, [])[0]["tokens_match"])
        row.pop("server_client_request_id")
        self.assertEqual("missing_response_client_id", correlate([row], usage, [])[0]["status"])

    def test_missing_usage_is_not_zero(self):
        row = {"arm": "on", "server_client_request_id": "s", "usage": None}
        db = [{"request_id": "client:s", "input_tokens": 0, "cache_read_tokens": 0, "output_tokens": 0}]
        self.assertIsNone(correlate([row], db, [])[0]["tokens_match"])


if __name__ == "__main__":
    unittest.main()
