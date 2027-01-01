#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-FileContributor: Тимур Шакирбеков
# SPDX-License-Identifier: Apache-2.0
"""Offline checks for the public cleanup and OS results in cloud workflows."""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
SCRIPTS = ROOT / ".github/scripts"
KINDS = set("pplan backup ca ar lb tg vm snat fip disk image route subnet vpc dns s3 secret cert sg tag net_sg".split())
ROW = re.compile(r"cleanup kind=(\w+) status=(clean|remaining|unknown|not_applicable) count=(\d+) filtered_live=(\d+)")
CLEAN = ("clean", 0, 0)
UNKNOWN = ("unknown", 0, 0)
NA = ("not_applicable", 0, 0)
VM = {"id": "00000000-1111-2222-3333-444455556666", "name": "evo-e2e-app-r7a1-private"}
LIVE = {"id": "unmasked-id", "name": "evo-e2e-app-r8a1-live"}


def find_bash():
    for path in (shutil.which("bash"), "/opt/homebrew/bin/bash", "/usr/local/bin/bash"):
        if path and os.access(path, os.X_OK):
            if subprocess.run([path, "-c", "(( BASH_VERSINFO[0] >= 4 ))"]).returncode == 0:
                return path
    return None


BASH = find_bash()


def jobs(name):
    source = (ROOT / ".github/workflows" / name).read_text()
    try:
        import yaml
    except ImportError:
        # macOS has a YAML parser in the system Ruby even without PyYAML.
        parsed = subprocess.check_output(
            ["ruby", "-ryaml", "-rjson", "-e", "puts JSON.generate(YAML.safe_load(STDIN.read))"],
            input=source, text=True)
        return json.loads(parsed)["jobs"]
    return yaml.safe_load(source)["jobs"]


def step(job, key):
    result, = [s for s in job["steps"] if s.get("id") == key]
    return result


@unittest.skipUnless(BASH, "requires bash >= 4")
class Sandbox(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.summary = self.root / "summary"
        self.output = self.root / "output"
        # The stubs also use Bash via /usr/bin/env.
        self.env = dict(PATH=f"{self.root}:{Path(BASH).parent}:{os.environ['PATH']}", RUN="r7a1", PROJECT="test",
                        GITHUB_RUN_NUMBER="7", GITHUB_RUN_ATTEMPT="1", GITHUB_WORKSPACE=str(ROOT),
                        GITHUB_STEP_SUMMARY=str(self.summary), GITHUB_OUTPUT=str(self.output),
                        GITHUB_ENV=str(self.root / "env"), RUNNER_TEMP=tmp.name, FAKE_DIR=tmp.name,
                        SWEEP_WAIT="0", SWEEP_PAUSE="0", TOKEN="fixture")
        subprocess.run([BASH, "-c", '. "$1"; fake_evo_install "$FAKE_DIR"', "install",
                        SCRIPTS / "fake_evo.sh"], env=self.env, check=True)
        self.stub("curl", """while [ "$#" -gt 0 ]; do
    if [ "$1" = -o ]; then dest=$2; fi
    shift
done
printf '{"items":[],"total":0,"tags":[]}' > "${dest:?}"
printf 200
""")

    def stub(self, name, body):
        path = self.root / name
        path.write_text("#!/usr/bin/env bash\nset -eu\n" + body)
        path.chmod(0o700)

    def answer(self, tool, payload, index=0, rc=0):
        if index == 0:
            (self.root / f".n.{tool}").write_text("0")
        data = payload if isinstance(payload, str) else json.dumps(payload)
        (self.root / f"{tool}.{index}.json").write_text(data)
        (self.root / f"{tool}.{index}.rc").write_text(str(rc))

    def execute(self, args, rc, **env):
        self.summary.write_text("")
        self.output.write_text("")
        result = subprocess.run([BASH, "-eo", "pipefail", *args], cwd=self.root, timeout=30,
                                env={**self.env, **env}, capture_output=True, text=True)
        self.assertEqual(result.returncode, rc, result.stdout + result.stderr)
        return result.stdout

    def report(self, stdout):
        block = self.summary.read_text().strip()
        self.assertIn(block, stdout)
        fence, *lines, end = block.splitlines()
        self.assertEqual((fence, end), ("~~~", "~~~"))
        rows = {}
        for line in lines:
            match = ROW.fullmatch(line)
            self.assertIsNotNone(match, line)
            kind, state, count, live = match.groups()
            self.assertIn(kind, KINDS)
            self.assertNotIn(kind, rows)
            rows[kind] = (state, int(count), int(live))
        return rows


class Sweep(Sandbox):
    def setUp(self):
        super().setUp()
        for filename in ("cloud-live.sh", "mcp_stdio.sh", "cloud_live_dns.sh", "bound-check.sh",
                         "e2e_quota.sh", "redact.sed"):
            shutil.copy(SCRIPTS / filename, self.root)
        self.stub("e2e_live_runs.sh", """
case "$1" in
  keep) awk -F '\t' '$2 !~ /(^|-)g20(-|$)/' ;;
  drop) awk -F '\t' '$2 !~ /-r8a1-/' ;;
  *) exit 2 ;;
esac
""")
        for pair in """ca_list:containers ar_list:registries lb_list:load_balancers tg_list:target_groups
                       vm_list:vms snat_list:nat_gateways list_floating_ips:floating_ips disk_list:disks
                       image_list:images list_subnets:subnets vpc_list:vpcs dns_zones:zones s3_buckets:buckets
                       secret_list:secrets cert_list:certificates list_security_groups:security_groups""".split():
            tool, key = pair.split(":")
            self.answer(tool, {key: []})

    def sweep(self, area, prefix="evo-e2e-app-r7a1", rc=0, **env):
        args = ["cloud-live.sh", "sweep", prefix]
        if area:
            args.append(area)
        stdout = self.execute(args, rc, **env)
        rows = self.report(stdout)
        self.assertEqual(set(rows), KINDS - ({"disk"} if area == "cleanupcore" else set()))
        return rows

    def test_closed_table(self):
        rows = self.sweep("disk", "evo-e2e-disk-r7a1")
        for kind in KINDS:
            self.assertEqual(rows[kind], CLEAN if kind in {"vm", "fip", "disk", "image"} else NA)
        self.assertEqual(set(self.sweep("dbchange", "evo-e2e-dbchange-r7a1").values()), {NA})
        self.assertEqual(self.sweep("cleanupcore", PROJECT="", rc=1)["vm"], UNKNOWN)
        calls = (self.root / "evo-calls").read_text()
        out = self.execute(["cloud-live.sh", "sweep", "evo-e2e-", "typo"], 1)
        self.assertNotIn("not_applicable", out)
        self.assertEqual((self.root / "evo-calls").read_text(), calls)

    def test_unreliable_collection(self):
        for data, code in [
            ("", 0), ("bad", 0), ("{}{}", 0), ({}, 0), ({"vms": None}, 0), ({"vms": [VM, VM]}, 0),
            ({"vms": [], "error": {"code": 404}}, 0), ({"error": {"code": 404}}, 4),
            ({"vms": [], "total": 1}, 0), ({"vms": [], "partial": True}, 0),
            ({"vms": [], "truncated": True}, 0), ({"vms": [], "next_page_token": "private"}, 0),
            ({"vms": [], "nextPageToken": "private"}, 0),
        ]:
            with self.subTest(data=data):
                self.answer("vm_list", data, rc=code)
                self.assertEqual(self.sweep("cleanupcore", rc=1)["vm"], UNKNOWN)
        self.assertNotIn("destroy", (self.root / "evo-calls").read_text())

    def test_failed_delete_and_final_list_are_counted_once(self):
        self.answer("vm_list", {"vms": [VM, dict(VM, id="vanished")]})
        self.answer("destroy", {"error": {"message": "private"}}, rc=5)
        self.answer("vm_list", {"vms": [VM, dict(VM, id="appeared")]}, 1)
        self.assertEqual(self.sweep("cleanupcore", rc=1)["vm"], ("remaining", 3, 0))

    def test_network_receipts(self):
        prefix = "evo-e2e-net-r7a1"
        for receipt in (None, "{", '{"project":"test","run":"7","attempt":"1","group":"private"}'):
            with self.subTest(receipt=receipt):
                if receipt:
                    for suffix in (".sg.json", "-route.json"):
                        (self.root / (prefix + suffix)).write_text(receipt)
                rows = self.sweep("net", prefix, 1)
                self.assertEqual(rows["route"], UNKNOWN)
                self.assertEqual(rows["net_sg"], UNKNOWN)
                self.assertEqual(rows["vm"], CLEAN)

    def test_receipted_network(self):
        prefix = "evo-e2e-net-r7a1"
        scope = dict(project="test", run="7", attempt="1", seen=True)
        route = dict(scope, vpc="private-vpc", operation="private-operation", route="private-route")
        group = dict(scope, group="private-group", defaults=["private-rule"])
        (self.root / (prefix + "-route.json")).write_text(json.dumps(route))
        (self.root / (prefix + ".sg.json")).write_text(json.dumps(group))
        self.answer("vpc_routes", {"routes": []})
        self.stub("curl", """
while [ "$#" -gt 0 ]; do
    case $1 in
      -o) dest=$2 ;;
      -X) method=$2 ;;
      https://*) url=$1 ;;
    esac
    shift
done
case "$method $url" in
  'GET '*/private-group/rules[?]*) echo '{"items":[],"total":0}' > "$dest"; echo 200 ;;
  'GET '*/private-group)
    echo '{"id":"private-group","name":"evo-e2e-net-r7a1-sg","has_interfaces":false}' > "$dest"
    echo 200 ;;
  'DELETE '*/private-group) echo 409 ;;
  *) exit 2 ;;
esac
""")
        rows = self.sweep("net", prefix, 1)
        self.assertEqual(rows["net_sg"], ("remaining", 1, 0))
        self.assertEqual(rows["route"], CLEAN)
        self.answer("vpc_routes", {"routes": [], "total": 1})
        self.assertEqual(self.sweep("net", prefix, 1)["route"], UNKNOWN)

    def test_cleanup_only(self):
        for area in ("cleanupvm", "cleanupfip", None):
            with self.subTest(area=area):
                rows = self.sweep(area, "evo-e2e-", 1 if area is None else 0)
                self.assertEqual(rows["route"], UNKNOWN)
                self.assertEqual(rows["net_sg"], UNKNOWN)
                if area is None:
                    self.assertNotIn(NA, rows.values())
                    for kind in KINDS - {"route", "net_sg"}:
                        self.assertEqual(rows[kind], CLEAN, kind)

    def test_filtered_live(self):
        self.answer("vm_list", {"vms": [LIVE, dict(LIVE, id="second", name=LIVE["name"] + "-two")]})
        self.answer("vm_list", {"vms": []}, 1)
        rows = self.sweep("cleanupvm", "evo-e2e-")
        self.assertEqual(rows["vm"], ("unknown", 0, 2))
        self.assertNotIn("destroy", (self.root / "evo-calls").read_text())

    def test_keep_current_run(self):
        prefix = "evo-e2e-ops-r7a1"
        name = prefix + "-g20"
        self.answer("vm_list", {"vms": [dict(VM, name=name)]})
        self.answer("disk_list", {"disks": [dict(id="disk", name=name + "-boot", state="in_use")]})
        self.answer("list_floating_ips", {"floating_ips": [
            dict(id="address", name="fip-" + name, state="in_use", available=False)]})
        stdout = self.execute(["cloud-live.sh", "sweep", prefix, "ops"], 0, PROBES="g10 g20")
        rows = self.report(stdout)
        for kind in ("vm", "disk", "fip"):
            self.assertEqual(rows[kind], ("unknown", 0, 1), kind)
            self.assertNotIn(f"{kind}: clean", stdout)
        self.assertNotIn(f"остатков {prefix}* нет", stdout)
        self.assertNotIn("yes=1", (self.root / "evo-calls").read_text())

    def test_mixed_and_repeated_filter(self):
        self.answer("vm_list", {"vms": [LIVE, VM]})
        self.answer("destroy", {})
        rows = self.sweep("cleanupvm", "evo-e2e-", 1)
        self.assertEqual(rows["vm"], ("remaining", 1, 1))
        self.assertEqual((self.root / "evo-calls").read_text().count("destroy"), 1)

    def test_filter_failure(self):
        self.stub("e2e_live_runs.sh", "exit 1\n")
        self.assertEqual(self.sweep("cleanupvm", "evo-e2e-", 1)["vm"], UNKNOWN)


class Workflows(Sandbox):
    @classmethod
    def setUpClass(cls):
        cls.cloud = jobs("cloud-e2e.yml")
        cls.readonly = jobs("cloud-readonly-os.yml")

    def test_sweep_steps(self):
        for job, key, suffix in [
            ("e2e", "cleanup_core", " cleanupcore"),
            ("live", "cleanup_area", ' "$AREA"'),
            ("cleanup", "cleanup_vm", " evo-e2e- cleanupvm"),
            ("cleanup", "cleanup_fip", " evo-e2e- cleanupfip"),
            ("cleanup", "cleanup_all", " evo-e2e-"),
        ]:
            with self.subTest(key=key):
                check = step(self.cloud[job], key)
                self.assertIn("cloud-live.sh sweep ", check["run"])
                self.assertTrue(check["run"].rstrip().endswith(suffix))
                self.assertFalse(check.get("continue-on-error"))
                if key != "cleanup_vm":
                    self.assertEqual(check["if"], "always()")

    def test_disk_report(self):
        disk = dict(VM, state="available")
        script = step(self.cloud["e2e"], "cleanup_disk")["run"]
        for data, expected in [
            ({"disks": []}, CLEAN),
            ({"disks": [disk, dict(disk, id="other")]}, ("remaining", 2, 0)),
            ({"disks": [], "total": 1}, UNKNOWN),
        ]:
            with self.subTest(data=data):
                self.answer("disk_list", data)
                out = self.execute(["-c", script], int(expected != CLEAN))
                self.assertEqual(self.report(out), {"disk": expected})

    def assert_status(self, job, label, expected, **env):
        result = step(job, "os_result")
        self.assertEqual(result["if"], "always()")
        self.assertEqual(result["env"]["JOB_STATUS"], "${{ job.status }}")
        stdout = self.execute(["-c", result["run"]], int(expected == "FAIL"), **env)
        marker = "os_smoke_status=" + expected
        self.assertIn(marker, stdout.splitlines())
        if "OS_ID" in env:
            self.assertIn(f"os_smoke_status_{label}={expected}", stdout.splitlines())
        self.assertEqual(self.summary.read_text().splitlines()[0], marker)
        self.assertIn(f"| {label} | {expected} |", self.summary.read_text())
        self.assertIn(marker, self.output.read_text().splitlines())

    def test_os_matrix(self):
        job = self.cloud["os-smoke"]
        result = step(job, "os_result")
        self.assertEqual(result["env"]["CREATE_STATUS"], "${{ steps.create_vm.outcome }}")
        self.assertEqual(result["env"]["SSH_STATUS"], "${{ steps.check_os.outcome }}")
        self.assertIn("cat /etc/os-release", step(job, "check_os")["run"])
        self.assertEqual(job["steps"][-2], result)
        for entry in job["strategy"]["matrix"]["include"]:
            label = entry["os_id"]
            key = "os_smoke_status_" + label
            self.assertEqual(job["outputs"][key], "${{ steps.os_result.outputs." + key + " }}")
            for available, create, ssh, overall, expected in [
                ("false", "success", "skipped", "success", "SKIP"),
                ("true", "success", "success", "success", "PASS"),
                ("true", "success", "success", "failure", "FAIL"),
                ("false", "failure", "skipped", "failure", "FAIL"),
                ("true", "success", "skipped", "success", "FAIL"),
                ("true", "success", "failure", "failure", "FAIL"),
                ("", "skipped", "skipped", "cancelled", "FAIL"),
            ]:
                with self.subTest(label=label, available=available, status=expected):
                    self.assert_status(job, label, expected, AVAILABLE=available, OS_ID=label,
                                       JOB_STATUS=overall, CREATE_STATUS=create, SSH_STATUS=ssh)
                    self.assertIn(f"{key}={expected}", self.output.read_text().splitlines())

    def test_unavailable_image_checks_both_refusals(self):
        job = self.cloud["os-smoke"]
        image, = [s["run"] for s in job["steps"] if "available_in_project" in s.get("run", "")]
        create = step(job, "create_vm")["run"]
        self.stub("evo", """
case "$1" in
  image) echo '{"available_in_project":false,"fields":[]}' ;;
  init) exit "$CODE" ;;
  list-zones) echo '[{"name":"zone","id":"z"}]' ;;
  --json) echo '{}'; exit "$CODE" ;;
  *) exit 2 ;;
esac
""")
        env = dict(IMAGE="example", VM="example", FLAVOR="small", ZONE="zone", PORT="8080")
        self.execute(["-c", image], 0, CODE="4", **env)
        self.assertIn("AVAILABLE=false", (self.root / "env").read_text().splitlines())
        self.assertNotIn("os_smoke_status=PASS", self.summary.read_text())
        self.execute(["-c", create], 0, CODE="4", AVAILABLE="false", **env)
        self.execute(["-c", image], 1, CODE="5", **env)
        self.execute(["-c", create], 1, CODE="5", AVAILABLE="false", **env)
        self.execute(["-c", create], 1, CODE="0", AVAILABLE="true", **env)

    def test_readonly(self):
        job = self.readonly["readonly"]
        self.assertEqual(job["if"], "${{ github.ref == 'refs/heads/main' }}")
        self.assertEqual(step(job, "os_result")["env"]["READ_STATUS"], "${{ steps.readings.outcome }}")
        self.assertIn("cloud-readonly.sh", step(job, "readings")["run"])
        for overall, readings, expected in [
            ("success", "success", "PASS"), ("success", "skipped", "SKIP"),
            ("failure", "skipped", "FAIL"), ("failure", "failure", "FAIL"),
        ]:
            self.assert_status(job, "macos-latest", expected, JOB_STATUS=overall,
                               READ_STATUS=readings, OS="macos-latest")
        skipped = self.readonly["readonly-skipped"]
        self.assertEqual(skipped["if"], "${{ github.ref != 'refs/heads/main' }}")
        self.assertEqual(skipped["permissions"], {})
        self.assertNotIn("secrets.", str(skipped))
        self.execute(["-c", skipped["steps"][0]["run"]], 0)
        self.assertEqual(self.summary.read_text().splitlines()[0], "os_smoke_status=SKIP")


if __name__ == "__main__":
    unittest.main()
