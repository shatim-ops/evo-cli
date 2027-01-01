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
skip = dict(check="os-smoke-ubuntu", sha=sha, verdict="SKIP", conclusion="success", cleanup=[])
permit = dict(actor="shatim-ops", status="WAIVED", check=skip["check"],
              sha=sha, reason="image-unavailable")
row = dict(kind="s3", status="clean", count=0, filtered_live=0)
good = dict(check="s3", sha=sha, verdict="PASS", conclusion="success", cleanup=[row])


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


assert json.loads(run(good))["cleanup_status"] == "CLEAN"
run(good, "summary", None, "--sha", "")
missing = good.copy()
del missing["conclusion"]
run(missing, "fields")
for conclusion in ("cancelled", "failure", "in_progress", None):
    run(dict(good, conclusion=conclusion), "conclusion")
    run(dict(skip, verdict="PASS", conclusion=conclusion), "conclusion")
run(report(filtered_live=1), "cleanup")
for change in [dict(status="unknown"), dict(status="unknown", filtered_live=1)]:
    result = json.loads(run(report(**change), "UNKNOWN"))
    assert result["remaining"] == 0 and result["cleanup_status"] == "UNKNOWN"
    assert result["verdict"] == "PASS"
    assert result["filtered_live"] == change.get("filtered_live", 0)
area_permit = dict(permit, check="s3", reason="maintenance")
run(good, "invalid waiver for PASS", area_permit)
run(dict(good, verdict="FAIL"), "", area_permit)
run(dict(good, verdict="FAIL"), "", dict(area_permit, scope="both"))
run(dict(good, verdict="FAIL"), "waiver", dict(area_permit, scope="cleanup"))
run(skip, "waiver", dict(permit, scope="invalid"))

kinds = "pplan backup ca ar lb tg vm snat fip disk image route subnet vpc dns s3 secret cert sg tag net_sg"
rows = [dict(row, kind=k, status="unknown" if k in ("route", "net_sg") else "clean")
        for k in kinds.split()]
full = dict(good, check="cleanup_only", cleanup=rows)
override = dict(area_permit, check="cleanup_only", scope="cleanup")
run(full, "cleanup UNKNOWN")
run(full, "waiver", dict(override, sha="b"*40))
run(full, "cleanup UNKNOWN", dict(override, scope="verdict"))
for scope in ("cleanup", "both"):
    accepted = json.loads(run(full, "", dict(override, scope=scope)))
    assert accepted["verdict"] == "PASS" and accepted["cleanup_status"] == "UNKNOWN"
    assert accepted["unknown"] == 2 and accepted["remaining"] == 0
    assert accepted["waiver"]["scope"] == scope
failed = dict(full, verdict="FAIL", conclusion="failure")
run(failed, "cleanup UNKNOWN", dict(override, scope="verdict"))
run(failed, "without waiver", override)
assert json.loads(run(failed, "", dict(override, scope="both")))["verdict"] == "FAIL"
rows[-1]["count"] = 1
run(full, "cleanup remaining > 0")
run(full, "waiver forbidden with remaining > 0", override)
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

args = ("--conclusion", "success", "--sha", sha, "--check")
line = "cleanup kind=s3 status=clean count=0 filtered_live=0"
summary = "~~~\n" + line + "\n~~~\n"
assert json.loads(run(summary, "", None, *args, "s3", "--verdict", "PASS"))["cleanup"] == [row]
run(summary + "raw-receipt", "summary", None, *args, "s3", "--verdict", "PASS")
run(summary, "conclusion", None, "--sha", sha, "--check", "s3", "--verdict", "PASS")
run(line.replace("live=0", "live=1"), "cleanup", None, *args, "s3", "--verdict", "PASS")
for check in ("os-smoke-astra", "readonly-os-astra", "readonly-os-macos-latest", "readonly-os-windows-latest"):
    opts = ("--sha", sha, "--check", check)
    run("os_smoke_status=PASS", "conclusion", None, *opts, "--conclusion", "failure")
    run("os_smoke_status=PASS", "conclusion", None, *opts)
    run("os_smoke_status=PASS", "", None, *args, check)
    run("os_smoke_status_" + check.split("-", 2)[2] + "=PASS", "", None, *args, check)
    run("os_smoke_status_ubuntu=PASS", "summary", None, *args, check)
    run("", "summary", None, *args, check, "--verdict", "PASS")
os_line = "os_smoke_status=SKIP\n"
run(os_line, "SKIP", None, *args, "os-smoke-ubuntu")
run(os_line, "summary", None, *args, "os-smoke-ubuntu", "--verdict", "PASS")
md = run(os_line, "", permit, *args, "os-smoke-ubuntu", "--markdown")
assert "SKIP" in md and "WAIVED" in md and "PASS" not in md
print("ok cloud evidence")
PY
