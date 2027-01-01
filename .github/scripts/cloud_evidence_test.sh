#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
cd "$(dirname "$0")"
python3 -I - <<'PY'
import json
import subprocess
import sys
import tempfile
from pathlib import Path

sha = "a" * 40
skip = dict(check="os-smoke-ubuntu", sha=sha, verdict="SKIP", cleanup=[])
permit = dict(actor="shatim-ops", status="WAIVED", check=skip["check"],
              sha=sha, reason="image-unavailable")
row = dict(kind="s3", status="clean", count=0, filtered_live=0)
good = dict(check="s3", sha=sha, verdict="PASS", cleanup=[row])


def run(data, error="", waiver=None, *options):
    cmd = [sys.executable, "-I", "cloud_evidence.py", *options]
    with tempfile.TemporaryDirectory() as tmp:
        if waiver is not None:
            path = Path(tmp, "permit")
            path.write_text(json.dumps(waiver))
            cmd += ["--waiver", str(path)]
        raw = data if isinstance(data, str) else json.dumps(data)
        p = subprocess.run(cmd, input=raw, text=True, capture_output=True)
    assert p.returncode == int(bool(error)), (p.returncode, p.stderr)
    assert error in p.stderr and "Traceback" not in p.stderr, p.stderr
    return p.stdout


def report(**changes):
    return dict(good, cleanup=[dict(row, **changes)])


assert json.loads(run(good))["cleanup_status"] == "PASS"
for change in [dict(status="unknown"), dict(filtered_live=1)]:
    result = json.loads(run(report(**change), "UNKNOWN"))
    assert result["remaining"] == 0 and result["cleanup_status"] == "UNKNOWN"
    assert result["verdict"] == "PASS"
run(report(status="remaining", count=1), "remaining")
for status in ["remaining", "unknown"]:
    run(dict(report(status=status, count=1), verdict="FAIL"), "remaining",
        dict(permit, check="s3", reason="service-unavailable"))
for change in [dict(status="not_applicable"), dict(status="remaining"),
               dict(count=-1), dict(count=True), dict(count=1), dict(filtered_live=-1)]:
    run(report(**change), "cleanup")
run(dict(good, cleanup=[]), "cleanup")
run(dict(good, cleanup=[row, row]), "cleanup")
run(dict(good, cleanup=[row, dict(row, kind="vm", status="not_applicable")]))
run(dict(good, check="cleanup_only", cleanup=[dict(row, kind="route", status="not_applicable")]), "cleanup")
run('{"sha":null,"sha":null}', "duplicate")
run(dict(skip, verdict="WAIVED"), "verdict")
assert json.loads(run(skip, "SKIP"))["verdict"] == "SKIP"
result = json.loads(run(skip, "", permit))
assert result["verdict"] == "SKIP" and result["waiver"] == permit
for change in [dict(sha="b"*40), dict(check="os-smoke-redos"), dict(reason=""),
               dict(actor="github-actions[bot]"), dict(status="PASS")]:
    run(skip, "waiver", dict(permit, **change))
run(dict(skip, verdict="FAIL"), "FAIL")
run(dict(skip, verdict="UNKNOWN"), "UNKNOWN")
for value in ["-".join("0"*n for n in (8,4,4,4,12)), "test-vm-private", "192.0.2.1", "raw-receipt"]:
    for data in [dict(good, name=value), report(kind=value), dict(good, check=value)]:
        assert not run(data, "invalid")
    assert not run(skip, "waiver", dict(permit, reason=value))

args = ("--sha", sha, "--check")
line = "cleanup kind=s3 status=clean count=0 filtered_live=0"
summary = "~~~\n" + line + "\n~~~\n"
assert json.loads(run(summary, "", None, *args, "s3", "--verdict", "PASS"))["cleanup"] == [row]
run(summary + "raw-receipt", "summary", None, *args, "s3", "--verdict", "PASS")
os_line = "os_smoke_status=SKIP\n"
run(os_line, "SKIP", None, *args, "os-smoke-ubuntu")
run(os_line, "summary", None, *args, "os-smoke-ubuntu", "--verdict", "PASS")
md = run(os_line, "", permit, *args, "os-smoke-ubuntu", "--markdown")
assert "SKIP" in md and "WAIVED" in md and "PASS" not in md
print("ok cloud evidence")
PY
