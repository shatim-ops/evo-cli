#!/usr/bin/env python3
"""Exercise the contract checker with a local OpenAPI fixture."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


CHECK = Path(__file__).with_name("api-contract-check.py")


class ContractCheck(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.req = {"method": "GET", "path": "/v1/list"}
        self.response = {"schema": {"type": "object", "properties": {}}}

    def check(self, *flags):
        service = {"name": "sample", "spec": "api.json", "requests": [self.req]}
        operation = {"responses": {"200": self.response}}
        for name, doc in {
            "contract.json": {"services": [service]},
            "api.json": {"paths": {"/v1/list": {"get": operation}}},
            "fields.json": {"requests": {"sample GET /v1/list": ["items[]", "items[].id"]}},
        }.items():
            (self.root / name).write_text(json.dumps(doc), encoding="utf-8")
        result = subprocess.run(
            [sys.executable, str(CHECK.resolve()), "--root", ".", "--contract", "contract.json",
             "--fields", "fields.json", "--states", "no-states.json", *flags],
            cwd=self.root, capture_output=True, text=True,
        )
        self.assertIn("error=", result.stderr, result.stderr)
        return result.returncode, result.stdout

    def test_literal_keys(self):
        for read, key in [("items[].id", "itemsa.id"), ("itemsa.id", "items[].id"),
                          ("itemsa.id", "items[ab].id"), ("items[].id", "items*.id")]:
            with self.subTest(read=read, key=key):
                self.req.update(reads=[read], accepted={"read-unknown:" + key: "fixture"})
                rc, out = self.check("--specs", ".")
                self.assertEqual(rc, 1, out)
                self.assertIn("read-unknown:" + read, out)
                self.assertNotIn("[accepted]", out)
        self.req.update(reads=["items[].id"], accepted={"read-unknown:items[].id": "fixture"})
        rc, out = self.check("--specs", ".")
        self.assertEqual(rc, 0, out)
        self.assertIn("[accepted]", out)

    def test_critical_reads(self):
        fields = ["id", "items[].project_id", "projectId", "status", "items[].state",
                  "price", "cost", "total_price_hour", "total_price_month"]
        self.req["reads"] = ["description", *fields]
        rc, out = self.check("--specs", ".")
        self.assertEqual(rc, 1, out)
        errors = [line for line in out.splitlines() if line.startswith("[error")]
        self.assertEqual(len(errors), len(fields), out)
        for field in fields:
            self.assertTrue(any("read-unknown:" + field in line.split() for line in errors), field)
        self.assertRegex(out, r"\[warn .*read-unknown:description")
        self.response.clear()
        rc, out = self.check("--specs", ".")
        self.assertEqual(rc, 1, out)
        self.assertRegex(out, r"\[error .*response-undeclared")

    def test_state_exception_covers_only_one_value(self):
        self.req.update(reads=["state"], enums={"state": ["ready", "active", "pending"]},
                        accepted={"enum-unknown:state:active": "compatibility"})
        self.response["schema"]["properties"]["state"] = {"type": "string", "enum": ["ready"]}
        rc, out = self.check("--specs", ".")
        self.assertEqual(rc, 1, out)
        self.assertRegex(out, r"\[accepted\].*enum-unknown:state:active")
        self.assertRegex(out, r"\[error .*enum-unknown:state:pending")

    def test_stale_only_after_spec_check(self):
        self.req.update(reads=["items[].id"], accepted={"read-unknown:items[].id": "fixture"})
        self.response["schema"]["properties"]["items"] = {
            "type": "array", "items": {"properties": {"id": {"type": "string"}}},
        }
        rc, out = self.check("--specs", ".")
        self.assertEqual(rc, 1, out)
        self.assertIn("accepted-stale:read-unknown:items[].id", out)
        rc, out = self.check("--code-only")
        self.assertEqual(rc, 0, out)
        self.assertNotIn("accepted-stale", out)


if __name__ == "__main__":
    unittest.main()
