"""Offline controls for the live module workflow. No keys or network."""
from contextlib import redirect_stdout
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location("modules", Path(__file__).with_name("cloud-modules.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Controls(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        m.work = Path(tmp.name).resolve()
        m.catalog = m.work / "catalog"
        m.source = "profile"
        env = patch.dict(os.environ, CLEANUP_ONLY="false", GITHUB_RUN_ID="123",
                         GITHUB_RUN_ATTEMPT="1", GITHUB_STEP_SUMMARY=str(m.work / "summary"))
        env.start()
        self.addCleanup(env.stop)

    def test_pins(self):
        bundle = m.work / "bundle"
        bundle.mkdir()
        (bundle / "index.sig").write_bytes(b"signature")
        for host in ("example.org", "example.INVALID."):
            index = json.dumps({"entries": [{"endpoint": "https://" + host}]}).encode()
            (bundle / "index.json").write_bytes(index)
            digest = hashlib.sha256(index).hexdigest()
            for pin in (digest, "a" * 64, "g" * 64, digest[:63]):
                dest = Path(tempfile.mkdtemp(dir=m.work)) / "out"
                # Windows runners need no coreutils for the offline test.
                with patch.object(subprocess, "check_output", return_value=digest.encode()) as sha:
                    if pin == digest and host == "example.org":
                        m.verify(m.work, "bundle", pin, "repo", dest)
                        sha.assert_called_once_with(["sha256sum", str(dest / "index.json")],
                                                    stderr=subprocess.PIPE)
                    else:
                        with self.assertRaises(ValueError):
                            m.verify(m.work, "bundle", pin, "repo", dest)

    def test_error_is_not_evidence_of_isolation(self):
        for code, reason in [(1, "API_ERROR"), (4, "CONFIG_INVALID"), (0, "NOT_FOUND")]:
            result = subprocess.CompletedProcess([], code, b"", json.dumps({"error": {"reason": reason}}))
            with patch.object(subprocess, "run", return_value=result), self.assertRaises(ValueError):
                m.evo("tools", absent=True)

    def test_receipts(self):
        m.receipts()
        d = m.work / ".evo/intents"
        d.mkdir(parents=True)
        (d / "open.json").write_text("{}")
        with self.assertRaises(ValueError):
            m.receipts()

    def test_lost_create(self):
        listing = {"profile": "object-list/1"}
        item = {"name": "exact", "id": "id"}
        pages = [{"module_answer": {"items": [], "next_page_token": "next"}},
                 {"module_answer": {"items": [item]}}]
        with patch.object(m, "call", side_effect=pages):
            self.assertEqual(m.recover_id(listing, {}, "exact"), "id")
        for rows in ([], [item, item]):
            with patch.object(m, "call", return_value={"module_answer": {"items": rows}}):
                with self.assertRaises(ValueError):
                    m.recover_id(listing, {}, "exact")

    @patch.object(m.secrets, "token_hex", return_value="0123456789abcdef")
    def test_crud(self, _nonce):
        ops = {k: {"name": k, "profile": "mutation/1", "mutation": {
            "kind": k, "delete_operation": "delete", "preflight_get": "get", "target_arg": "id"}}
            for k in ["create", "update", "delete"]}
        ops["list"] = {"name": "list", "profile": "object-list/1", "object_kind": "item"}
        ops["get"] = {"name": "get", "profile": "object-get/1", "object_kind": "item",
                      "fields": [{"name": "name"}]}
        fixture = dict(list="list", create="create", get="get", update="update",
                       update_args={"active": True})
        obj = {"name": "evo-ci-123-1-0123456789abcdef", "id": "private-id"}
        replies = [{"module_answer": {"items": []}}, {"status": "created", **obj},
                   {"module_answer": obj}, {"status": "updated", **obj}, {"module_answer": obj},
                   {"module_answer": obj}, {"status": "deleted"},
                   {"error": {"reason": "NOT_FOUND"}}]
        calls = []

        def run(cmd, **kw):
            self.assertTrue(kw["capture_output"])
            verb = cmd[cmd.index("call") + 1]
            self.assertEqual("--yes" in cmd, verb in ("create", "update", "delete"))
            calls.append(verb)
            reply = replies.pop(0)
            if "error" in reply:
                return subprocess.CompletedProcess(cmd, 4, b"", json.dumps(reply))
            return subprocess.CompletedProcess(cmd, 0, json.dumps(reply), b"private-diagnostic")

        out = io.StringIO()
        with patch.object(subprocess, "run", run), redirect_stdout(out):
            m.exercise(ops, fixture, "crud_e2e", False)
            m.exercise(ops, fixture, "crud_e2e", True)
        self.assertNotIn("private", out.getvalue())
        self.assertEqual(calls, ["list", "create", "get", "update", "get", "get", "delete", "get"])
        with patch.object(m, "call", return_value={"module_answer": dict(obj, name="other")}) as call:
            with self.assertRaises(ValueError):
                m.exercise(ops, fixture, "crud_e2e", True)
            self.assertEqual(call.call_count, 1)


if __name__ == "__main__":
    if sys.argv[1:] != ["[" + " ".join(m.GROUPS) + "]"]:
        sys.exit("workflow choices differ from allowed module groups")
    unittest.main(argv=sys.argv[:1])
