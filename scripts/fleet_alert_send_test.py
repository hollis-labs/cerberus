"""Tests for fleet-alert-send: python3 -I scripts/fleet_alert_send_test.py"""
import http.server
import io
import sys
import time
import importlib.machinery
import importlib.util
import json
import os
import tempfile
import threading
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
loader = importlib.machinery.SourceFileLoader("fleet_alert_send", os.path.join(HERE, "fleet-alert-send"))
spec = importlib.util.spec_from_loader("fleet_alert_send", loader)
fas = importlib.util.module_from_spec(spec)
loader.exec_module(fas)


class Fake(http.server.BaseHTTPRequestHandler):
    got = []
    status = 200
    body = b'{"id":"m1","status":"queued"}'

    def do_POST(self):
        n = int(self.headers["Content-Length"])
        Fake.got.append((self.path, dict(self.headers), json.loads(self.rfile.read(n))))
        self.send_response(Fake.status)
        self.end_headers()
        self.wfile.write(Fake.body)

    def log_message(self, *a):
        pass


class T(unittest.TestCase):
    def setUp(self):
        Fake.got, Fake.status = [], 200
        Fake.body = b'{"id":"m1","status":"queued"}'
        self.srv = http.server.HTTPServer(("127.0.0.1", 0), Fake)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        os.environ["FLEET_ALERT_MESSAGING_URL"] = "http://127.0.0.1:%d" % self.srv.server_port
        self.kf = tempfile.NamedTemporaryFile("w", suffix=".key", delete=False)
        self.kf.write("testkey\n")
        self.kf.close()
        os.environ["FLEET_ALERT_KEY_FILE"] = self.kf.name
        self._stdin, sys.stdin = sys.stdin, io.StringIO("")  # the sender reads the body from stdin when --body is absent
        self.spool = tempfile.mkdtemp()
        os.environ["FLEET_ALERT_SPOOL_DIR"] = self.spool

    def tearDown(self):
        self.srv.shutdown()
        os.unlink(self.kf.name)
        sys.stdin = self._stdin
        import shutil
        shutil.rmtree(self.spool, ignore_errors=True)

    def body(self):
        return Fake.got[-1][2]

    def parts(self):
        first, js = self.body()["text"].split("\n", 1)
        return first, json.loads(js)

    def test_structured(self):
        self.assertEqual(0, fas.main(["--kind", "decision", "--severity", "info", "--task", "TEST", "slice proof: inbox"]))
        path, headers, b = Fake.got[-1]
        self.assertEqual("/v1/messages", path)
        self.assertEqual("alerts@agent-system", b["to"])
        self.assertEqual("task:TEST", b["ref"])
        first, p = self.parts()
        self.assertTrue(first.startswith("[") and first.endswith("slice proof: inbox"))
        self.assertEqual(("alert/v1", "decision", "info", True, "TEST"), (p["schema"], p["kind"], p["severity"], p["needs_you"], p["task"]))

    def test_legacy_two_args(self):
        self.assertEqual(0, fas.main(["claude-token-keeper", "sign-in ending"]))
        first, p = self.parts()
        self.assertEqual("[claude-token-keeper] sign-in ending", first)
        self.assertEqual(("system", "warn", False), (p["kind"], p["severity"], p["needs_you"]))
        self.assertNotIn("ref", self.body())

    def test_options_after_words_and_dedup(self):
        self.assertEqual(0, fas.main(["backup", "nightly failed", "--kind", "failure", "--severity", "urgent", "--dedup", "backup:nightly"]))
        _, p = self.parts()
        self.assertEqual(("failure", "urgent", "backup:nightly", False), (p["kind"], p["severity"], p["dedup_key"], p["needs_you"]))

    def test_long_subject_fits(self):
        text, _, _ = fas.build("system", "warn", "x", "word " * 3000)
        self.assertLessEqual(len(text.encode()), 4096)
        self.assertEqual(2, len(text.split("\n")))

    def test_refused_is_nonzero(self):
        Fake.status = 403
        self.assertEqual(1, fas.main(["s", "x"]))

    def test_original_args_still_work(self):
        self.assertEqual(0, fas.main(["--source", "backup-monitor", "--subject", "ALERT backup stale", "--body", "detail line", "--request", "--ref", "tess:1", "--kind", "failure"]))
        path, headers, b = Fake.got[-1]
        self.assertEqual("Bearer testkey", headers["Authorization"])
        self.assertTrue(b["request"])
        self.assertEqual("tess:1", b["ref"])
        lines = b["text"].split("\n")
        self.assertEqual("[backup-monitor] ALERT backup stale", lines[0])
        self.assertEqual("detail line", lines[2])
        self.assertEqual("failure", json.loads(lines[-1])["kind"])

    def test_refused_in_200_body(self):
        Fake.body = b'{"status":"refused","reason":"x"}'
        try:
            self.assertEqual(1, fas.main(["s", "x"]))
        finally:
            Fake.body = b'{"id":"m1","status":"queued"}'

    def test_long_body_fits(self):
        text, _, _ = fas.build("system", "warn", "x", "subj", body="line of text\n" * 2000)
        self.assertLessEqual(len(text.encode()), 4096)
        self.assertEqual("alert/v1", json.loads(text.split("\n")[-1])["schema"])

    def test_unknown_outcome_is_not_success(self):
        for bad in (b"{}", b"not json", b'{"status":"weird"}', b"[]"):
            Fake.body = bad
            self.assertEqual(1, fas.main(["s", "x"]), bad)
        Fake.body = b'{"id":"m1","status":"held"}'
        self.assertEqual(0, fas.main(["s", "x"]))

    def test_huge_metadata_ends(self):
        # A subject that keeps the text over the limit must end, within the limit, not loop.
        text, _, _ = fas.build("system", "warn", "x" * 200, "s" * 20000, task="T" * 200, dedup="d" * 200, body="b" * 20000)
        self.assertLessEqual(len(text.encode()), 4096)
        with self.assertRaises(ValueError):
            fas.build("system", "warn", "x" * 5000, "s", task="T", dedup="d")
        # the command line refuses metadata over its bound before any send
        with self.assertRaises(SystemExit):
            fas.main(["--source", "x" * 300, "--subject", "s"])
        self.assertEqual([], Fake.got)

    RATE = b'{"status":"refused","reason":"rate_limited","detail":"12 messages to alerts@agent-system in the last hour (limit 12)"}'

    def pending(self):
        d = os.path.join(self.spool, "pending")
        return sorted(os.listdir(d)) if os.path.isdir(d) else []

    def test_priority_alert_refused_for_rate_limit_is_kept_and_retried(self):
        Fake.body = self.RATE
        self.assertEqual(1, fas.main(["--kind", "decision", "--severity", "warn", "--task", "T1", "--source", "b2", "--subject", "ESCALATION"]))
        self.assertEqual(1, len(self.pending()))
        refused_id = Fake.got[-1][2]["client_msg_id"]
        # Still limited: the next run tries the spooled one first and keeps it.
        self.assertEqual(1, fas.main(["--source", "m", "--subject", "later", "--kind", "system"]))
        self.assertEqual(1, len(self.pending()))
        # The limit clears: --flush delivers it with the same client_msg_id, and the spool is empty.
        Fake.body = b'{"id":"m1","status":"queued"}'
        del Fake.got[:]
        self.assertEqual(0, fas.main(["--flush"]))
        self.assertEqual([], self.pending())
        # Messaging remembers a refused id and would refuse it again: the retry is a fresh attempt.
        self.assertNotEqual(refused_id, Fake.got[-1][2]["client_msg_id"])
        self.assertIn("ESCALATION", Fake.got[-1][2]["text"])

    def test_ordinary_alert_is_not_spooled_and_urgent_is(self):
        Fake.body = self.RATE
        self.assertEqual(1, fas.main(["--kind", "system", "--severity", "warn", "--source", "m", "--subject", "noise"]))
        self.assertEqual([], self.pending())
        self.assertEqual(1, fas.main(["--kind", "failure", "--severity", "urgent", "--source", "m", "--subject", "disk full"]))
        self.assertEqual(1, len(self.pending()))
        self.assertEqual(1, fas.main(["--kind", "failure", "--severity", "warn", "--needs-you", "--source", "m", "--subject", "needs you"]))
        self.assertEqual(2, len(self.pending()))

    def test_a_permanent_refusal_is_not_retried_forever(self):
        Fake.body = self.RATE
        fas.main(["--kind", "blocker", "--source", "m", "--subject", "stuck"])
        Fake.body = b'{"status":"refused","reason":"unknown_endpoint","detail":"no such endpoint"}'
        self.assertEqual(0, fas.main(["--flush"]))
        self.assertEqual([], self.pending())
        self.assertEqual(1, len(os.listdir(os.path.join(self.spool, "failed"))))

    def test_an_uncertain_outcome_keeps_the_id(self):
        Fake.status = 503  # no answer we can trust: the message may or may not have been committed
        self.assertEqual(1, fas.main(["--kind", "stall", "--source", "m", "--subject", "stuck task"]))
        ids = {g[2]["client_msg_id"] for g in Fake.got}
        self.assertEqual(1, len(ids))  # the retries inside one send reuse one id
        self.assertEqual(1, len(self.pending()))
        with open(os.path.join(self.spool, "pending", self.pending()[0])) as f:
            self.assertEqual(ids, {json.load(f)["client_msg_id"]})
        Fake.status = 200
        del Fake.got[:]
        self.assertEqual(0, fas.main(["--flush"]))
        self.assertEqual(ids, {g[2]["client_msg_id"] for g in Fake.got})  # delivered under the same id

    def test_client_id_is_bounded_whatever_the_source(self):
        for src in ("s" * 200, "é" * 200, "日" * 200):
            del Fake.got[:]
            self.assertEqual(0, fas.main(["--source", src, "--subject", "x"]), src[:3])
            cid = Fake.got[-1][2]["client_msg_id"]
            self.assertLessEqual(len(cid.encode()), 128)
            self.assertNotIn(src[:5], cid)

    def test_overlapping_flushes_do_not_crash_or_lose_the_new_alert(self):
        import multiprocessing
        Fake.body = self.RATE
        fas.main(["--kind", "blocker", "--source", "m", "--subject", "old escalation"])
        self.assertEqual(1, len(self.pending()))
        Fake.body = b'{"id":"m1","status":"queued"}'
        del Fake.got[:]
        # Two runs race on one pending file: the second's claim fails; neither raises.
        d = os.path.join(self.spool, "pending")
        name = self.pending()[0]
        os.makedirs(os.path.join(self.spool, "claimed"), exist_ok=True)
        os.rename(os.path.join(d, name), os.path.join(self.spool, "claimed", name))  # the other run holds it
        self.assertEqual(0, fas.flush(os.environ["FLEET_ALERT_MESSAGING_URL"], {"Authorization": "Bearer k"}))
        # A whole monitor invocation still sends its own new alert, and ignores an unpublished temp file.
        open(os.path.join(d, ".half.json.tmp"), "w").write("{")
        open(os.path.join(d, ".half.json"), "w").write("{")
        self.assertEqual(0, fas.main(["--kind", "stall", "--source", "m", "--subject", "new one"]))
        self.assertTrue(any("new one" in g[2]["text"] for g in Fake.got))
        self.assertEqual(0, len([n for n in os.listdir(os.path.join(self.spool, "failed"))]) if os.path.isdir(os.path.join(self.spool, "failed")) else 0)

    def test_a_stale_claim_is_recovered(self):
        Fake.body = self.RATE
        fas.main(["--kind", "blocker", "--source", "m", "--subject", "orphan"])
        name = self.pending()[0]
        cl = os.path.join(self.spool, "claimed")
        os.makedirs(cl, exist_ok=True)
        os.rename(os.path.join(self.spool, "pending", name), os.path.join(cl, name))
        old = time.time() - 3600
        os.utime(os.path.join(cl, name), (old, old))
        Fake.body = b'{"id":"m1","status":"queued"}'
        self.assertEqual(0, fas.flush(os.environ["FLEET_ALERT_MESSAGING_URL"], {"Authorization": "Bearer k"}))
        self.assertEqual([], os.listdir(cl))

    def test_missing_key_is_nonzero(self):
        os.environ["FLEET_ALERT_KEY_FILE"] = "/nonexistent/key"
        self.assertEqual(1, fas.main(["s", "x"]))

    def test_bad_kind_rejected(self):
        with self.assertRaises(SystemExit):
            fas.main(["--kind", "nope", "x"])


if __name__ == "__main__":
    unittest.main()
