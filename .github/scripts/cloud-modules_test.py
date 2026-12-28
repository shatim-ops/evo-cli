"""Offline controls for the live module workflow. No keys or network."""
from contextlib import redirect_stderr, redirect_stdout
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
from unittest.mock import call, patch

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
                        m.verify(m.work, "bundle", pin, "ledger", dest)
                        sha.assert_called_once_with(["sha256sum", str(dest / "index.json")],
                                                    stderr=subprocess.PIPE)
                    else:
                        with self.assertRaises(ValueError):
                            m.verify(m.work, "bundle", pin, "ledger", dest)

    def test_reserved_groups_rejected(self):
        bundle = m.work / "bundle"
        bundle.mkdir()
        index = json.dumps({"entries": [{"endpoint": "https://example.org"}]}).encode()
        (bundle / "index.json").write_bytes(index)
        (bundle / "index.sig").write_bytes(b"signature")
        digest = hashlib.sha256(index).hexdigest()
        for group in ("cnapp", "wf", "repo"):
            dest = m.work / group
            with self.subTest(group=group), patch.object(
                    subprocess, "check_output", return_value=digest.encode()) as sha:
                with self.assertRaises(ValueError):
                    m.verify(m.work, "bundle", digest, group, dest)
                self.assertFalse(dest.exists())
                sha.assert_not_called()
            for source in ("profile", "file", "env"):
                with self.subTest(group=group, source=source), patch.dict(
                        os.environ, TOKEN="private-token", XDG_CONFIG_HOME=str(m.work)):
                    with self.assertRaises(ValueError):
                        m.credentials(group, source)
                    self.assertIn("TOKEN", os.environ)

    def test_error_is_not_evidence_of_isolation(self):
        for code, reason in [(1, "API_ERROR"), (4, "CONFIG_INVALID"), (0, "NOT_FOUND")]:
            result = subprocess.CompletedProcess([], code, b"", json.dumps({"error": {"reason": reason}}))
            with patch.object(subprocess, "run", return_value=result), self.assertRaises(ValueError):
                m.confirm_absent({"name": "get", "profile": "object-get/1"}, "foreign")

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

    def crud_fixture(self):
        ops = {k: {"name": k, "object_kind": "item", "profile": "mutation/1", "mutation": {
            "kind": k, "delete_operation": "delete", "preflight_get": "get", "target_arg": "id"}}
            for k in ["create", "update", "delete"]}
        ops["list"] = {"name": "list", "profile": "object-list/1", "object_kind": "item"}
        ops["get"] = {"name": "get", "profile": "object-get/1", "object_kind": "item",
                      "fields": [{"name": "name"}]}
        fixture = dict(list="list", create="create", get="get", update="update",
                       update_args={"active": True})
        return ops, fixture

    def test_update_must_match_manifest(self):
        for declared in (True, False):
            ops, fixture = self.crud_fixture()
            if declared:
                del fixture["update"]
            else:
                ops["update"]["object_kind"] = "other"
            with self.subTest(declared=declared), patch.object(
                    m, "call", return_value={"module_answer": {"items": []}}) as invoke:
                with self.assertRaises(ValueError):
                    m.exercise(ops, fixture, "crud_e2e", False)
                invoke.assert_called_once_with(ops["list"], {})

    def test_refusal_is_strict(self):
        ops, _ = self.crud_fixture()
        project = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
        for verb in ("list", "get", "update", "create", "delete"):
            for code, reason, stdout in [(0, "NOT_FOUND", b""), (5, "API_ERROR", b""),
                                         (2, "USAGE", b""), (4, "AUTH_FAILED", b""),
                                         (4, "NOT_FOUND", b"body"), (3, "CONFIRMATION_REQUIRED", b"")]:
                result = subprocess.CompletedProcess([], code, stdout, json.dumps({"error": {"reason": reason}}))
                with self.subTest(verb=verb, code=code), patch.object(
                        subprocess, "run", return_value=result) as run, redirect_stdout(io.StringIO()):
                    guard = ops["get"] if verb in ("update", "delete") else None
                    with self.assertRaises(ValueError):
                        m.confirm_refused(ops[verb], {"id": "other"}, project, guard=guard)
                    self.assertEqual(run.call_count, 1)
                    self.assertNotIn("--yes", run.call_args.args[0])
        with patch.object(subprocess, "run") as run:
            for fn in (m.call, m.confirm_refused):
                with self.assertRaises(ValueError):
                    fn(ops["get"], {"project_id": project})
            run.assert_not_called()

    def test_isolation(self):
        ops, fixture = self.crud_fixture()
        a = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
        b = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
        local, foreign = "private-local", "private-foreign"
        fixture.update(local_id=local, foreign_id=foreign, foreign_project_id=b,
                       foreign_token="private-canary-token")
        m.source = "env"
        os.environ.update(MODULE="ledger", STAGE="isolation_neg", CLOUDRU_PROJECT_ID=a)
        ref = "EVO_MODULE_LEDGER_TOKEN"
        receipts = m.work / ".evo/intents"
        receipts.mkdir(parents=True)

        def run(cmd, **kw):
            verb = cmd[cmd.index("call") + 1]
            args = json.loads(kw["input"])
            target = args.get("id")
            override = cmd[cmd.index("--project-id") + 1] if "--project-id" in cmd else None
            yes = "--yes" in cmd
            self.assertTrue(kw["capture_output"])
            self.assertNotIn("project_id", args)
            self.assertNotIn("confirmed", args)
            self.assertNotIn("private-canary-token", cmd)
            self.assertNotIn("FIXTURES", os.environ)
            self.assertFalse(any(p.exists() for p in homes))

            def answer(obj):
                return subprocess.CompletedProcess(cmd, 0, json.dumps({"module_answer": obj}), b"private-body")

            def denied(code=4, reason="NOT_FOUND"):
                return subprocess.CompletedProcess(cmd, code, b"", json.dumps({"error": {"reason": reason}}))

            if cmd[cmd.index("--module-token-source") + 1] == "file":
                self.assertEqual((verb, target, override, yes), ("get", foreign, b, False))
                self.assertNotIn(ref, kw["env"])
                self.assertNotIn("FIXTURES", kw["env"])
                self.assertNotIn("TOKEN", kw["env"])
                self.assertNotIn("private-canary-token", kw["env"].values())
                home = Path(kw["env"]["XDG_CONFIG_HOME"])
                homes.append(home)
                path = home / "evo/module-tokens" / ref
                self.assertEqual(path.read_text(), "private-canary-token")
                if os.name == "posix":
                    self.assertEqual(path.parent.stat().st_mode & 0o777, 0o700)
                    self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                if mode == "missing" or (mode == "removed" and len(homes) == 2):
                    return denied()
                return answer({"id": foreign, "active": mode == "changed" and len(homes) > 1})

            self.assertEqual(os.environ[ref], "private-primary-token")
            self.assertNotIn("private-canary-token", os.environ.values())
            self.assertEqual(cmd[cmd.index("--module-token-source") + 1], "env")
            calls.append((verb, target, override, yes))
            if not override and verb == "list":
                return answer({"items": []})
            if not override and verb == "get" and target == local:
                return answer({"id": local})
            if mode == "receipt" and verb == "update":
                (receipts / "pending.json").write_text("{}")
            if mode == "accepted" and verb == "delete" and yes:
                return answer({"id": foreign})
            return denied(2, "AUTH_FAILED") if override else denied()

        expected = [("list", None, None, False), ("get", local, None, False),
                    ("get", foreign, None, False), ("list", None, b, False),
                    ("get", local, b, False), ("get", foreign, b, False)]
        for mode in ("success", "missing", "changed", "removed", "accepted", "receipt", "no token", "unguarded"):
            calls, homes = [], []
            log = io.StringIO()
            probe = fixture.copy()
            if mode == "no token":
                del probe["foreign_token"]
            if mode == "unguarded":
                for verb in ("update", "delete"):
                    del ops[verb]["mutation"]["preflight_get"]
            os.environ.update(TOKEN="private-primary-token", FIXTURES=json.dumps({"ledger": probe}))
            with self.subTest(mode=mode), patch.object(m, "manifest", return_value=ops), patch.object(
                    subprocess, "run", run), redirect_stdout(log), redirect_stderr(log):
                if mode in ("success", "no token", "unguarded"):
                    m.main("probe")
                    self.assertEqual(calls[:6], expected)
                    mutations = [(verb, foreign, project, yes) for verb in ("update", "delete")
                                 for project in (None, b) for yes in ([False, True] if mode == "success" else [False])]
                    self.assertCountEqual(calls[6:], mutations + [("create", None, b, False)])
                else:
                    with self.assertRaises(ValueError):
                        m.main("probe")
                    if mode == "missing":
                        self.assertFalse(calls)
                    if mode == "receipt":
                        self.assertEqual(calls[-1], ("update", foreign, None, False))
                        (receipts / "pending.json").unlink()
                self.assertEqual(len(homes), {"missing": 1, "no token": 0}.get(mode, 2))
                self.assertFalse(any(p.exists() for p in homes))
                for value in ("private-", a, b):
                    self.assertNotIn(value, log.getvalue())

    def test_isolation_without_update_or_project_override(self):
        ops, fixture = self.crud_fixture()
        del fixture["update"], fixture["update_args"]
        ops["update"]["object_kind"] = "different"
        fixture.update(local_id="local", foreign_id="foreign")
        absent = subprocess.CompletedProcess([], 4, b"", b'{"error":{"reason":"NOT_FOUND"}}')
        page = subprocess.CompletedProcess([], 0, b'{"module_answer":{"items":[]}}', b"")
        local = subprocess.CompletedProcess([], 0, b'{"module_answer":{"id":"local"}}', b"")
        with patch.object(subprocess, "run", side_effect=[page, local, absent, absent]) as run:
            m.exercise(ops, fixture, "isolation_neg", False)
        commands = [c.args[0] for c in run.call_args_list]
        self.assertEqual([cmd[cmd.index("call") + 1] for cmd in commands], ["list", "get", "get", "delete"])
        for cmd in commands:
            self.assertNotIn("--yes", cmd)
            self.assertNotIn("--project-id", cmd)

    def test_foreign_project_must_be_distinct(self):
        ops, fixture = self.crud_fixture()
        project = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
        os.environ["CLOUDRU_PROJECT_ID"] = project
        fixture.update(local_id="local", foreign_id="foreign")
        for extra in ({"foreign_project_id": project.upper()}, {"foreign_project_id": "invalid"},
                      {"foreign_token": "token"}):
            with patch.object(subprocess, "run") as run, self.assertRaises(ValueError):
                m.exercise(ops, {**fixture, **extra}, "isolation_neg", False)
            run.assert_not_called()

    def test_crud(self):
        self.run_crud(with_update=True)

    def test_crud_without_update(self):
        self.run_crud(with_update=False)

    @patch.object(m.secrets, "token_hex", return_value="0123456789abcdef")
    def run_crud(self, _nonce, *, with_update):
        ops, fixture = self.crud_fixture()
        obj = {"name": "evo-ci-123-1-0123456789abcdef", "id": "private-id"}
        replies = [{"module_answer": {"items": []}}, {"status": "created", **obj},
                   {"module_answer": obj}]
        expected = ["list", "create", "get"]
        if with_update:
            replies.extend([{"status": "updated", **obj}, {"module_answer": obj}])
            expected.extend(["update", "get"])
        else:
            del ops["update"], fixture["update"], fixture["update_args"]
        replies.extend([{"module_answer": obj}, {"status": "deleted"},
                        {"error": {"reason": "NOT_FOUND"}}])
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
        self.assertEqual(calls, expected + ["get", "delete", "get"])
        with patch.object(m, "call", return_value={"module_answer": dict(obj, name="other")}) as call:
            with self.assertRaises(ValueError):
                m.exercise(ops, fixture, "crud_e2e", True)
            self.assertEqual(call.call_count, 1)

    def test_async_budget_includes_reads(self):
        # The first read used the budget. No sleep or second request is allowed.
        with patch.object(m, "time") as clock, patch.object(m, "call") as read:
            clock.monotonic.side_effect = [0, 0, 30]
            read.return_value = {"module_answer": {"id": "owned"}}
            with self.assertRaises(ValueError):
                m.confirm_absent({"name": "get"}, "owned", pending=True)
            read.assert_called_once_with({"name": "get"}, {"id": "owned"}, timeout=30)
            clock.sleep.assert_not_called()

    def test_async_delete(self):
        ops, fixture = self.crud_fixture()
        os.environ["CLEANUP_ONLY"] = "true"
        fixture["cleanup"] = {"id": "owned", "name": "evo-ci-123-1-0123456789abcdef"}
        present = subprocess.CompletedProcess([], 0, json.dumps({"module_answer": fixture["cleanup"]}), b"")
        pending = subprocess.CompletedProcess([], 0, b'{"status":"deletion_requested"}', b"")
        absent = subprocess.CompletedProcess([], 4, b"", b'{"error":{"reason":"NOT_FOUND"}}')
        failed = subprocess.CompletedProcess([], 5, b"", b'{"error":{"reason":"API_ERROR"}}')
        for case, reads, delays, success in [
            ("second read", [present, absent], [1], True),
            ("still present", [present] * 5, [1, 2, 4, 8], False),
            ("provider error", [failed], [], False),
        ]:
            with self.subTest(case=case), patch("time.sleep") as sleep, patch.object(
                    subprocess, "run", side_effect=[present, pending, *reads]) as run:
                if success:
                    m.exercise(ops, fixture, "crud_e2e", True)
                else:
                    with self.assertRaises(ValueError):
                        m.exercise(ops, fixture, "crud_e2e", True)
                self.assertEqual(sleep.call_args_list, [call(delay) for delay in delays])
                commands = [c.args[0] for c in run.call_args_list]
                self.assertEqual([cmd[cmd.index("call") + 1] for cmd in commands],
                                 ["get", "delete"] + ["get"] * len(reads))


if __name__ == "__main__":
    if sys.argv[1:] and sys.argv[1:] != ["[" + " ".join(m.GROUPS) + "]"]:
        sys.exit("workflow choices differ from allowed module groups")
    unittest.main(argv=sys.argv[:1])
