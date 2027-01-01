#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
cd "$(dirname "$0")"
export PYTHONDONTWRITEBYTECODE=1
python3 -I - <<'PY'
import copy
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

scripts = Path.cwd()
temporary = tempfile.TemporaryDirectory()
os.chdir(temporary.name)
for key in list(os.environ):
    if key.startswith("GIT_"):
        del os.environ[key]
os.environ.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)


def git(*args):
    return subprocess.check_output(["git", *args], text=True, stderr=subprocess.PIPE).strip()


def commit(path, content, message="Правка"):
    Path(path).write_text(content, encoding="utf-8")
    git("add", path)
    git("commit", "-qm", message)
    return git("rev-parse", "HEAD")


git("init", "-q", "-b", "main")
git("config", "user.name", "Test")
git("config", "user.email", "test@example.org")
Path(".github/scripts").mkdir(parents=True)
classifier = ".github/scripts/classify.sh"
target = ".github/scripts/preflight_merge.py"
initial = commit(classifier, (scripts / "classify.sh").read_text(encoding="utf-8"))
Path("private").write_text("private-term\n")
git("checkout", "-qb", "candidate")
bot = "github-actions[bot]"


def snapshot():
    head = git("rev-parse", "HEAD")
    approval = dict(actor="checker", sha=head, verdict="PASS")
    report = dict(sha=head, check="s3", verdict="PASS", conclusion="success",
                  cleanup=[dict(kind="s3", status="clean", count=0, filtered_live=0)])
    return dict(head=head, base=git("rev-parse", "main"), title="Изменение", body="",
                author="writer", auto_merge=None, audit=approval.copy(), gate=dict(approval, actor="second"),
                review=dict(approval, actor="third"), ci=dict(approval, actor=bot),
                evidence=[dict(actor=bot, report=report)], waivers=[])


def run(data, error="", *extra, required="s3", base_ref="main", risk=True):
    cmd = [sys.executable, "-I", "-B", str(scripts / "preflight_merge.py"),
           "--auditor", "checker", "--gate", "second", "--deny-file", "private", *extra]
    if risk:
        cmd += ["--risk", "third"]
    if required:
        cmd += ["--require", required]
    if base_ref != "main":
        cmd += ["--base-ref", base_ref]
    env = dict(os.environ, GIT_DIR="unrelated", GIT_CONFIG_COUNT="1",
               GIT_CONFIG_KEY_0="diff.external", GIT_CONFIG_VALUE_0="false")
    p = subprocess.run(cmd, input=json.dumps(data), text=True, capture_output=True, env=env)
    assert p.returncode == int(bool(error)), (error, p.returncode, p.stdout, p.stderr)
    assert error in p.stderr and "Traceback" not in p.stderr, (error, p.stderr)
    if not error:
        result = json.loads(p.stdout)
        assert result["tree"] == git("merge-tree", "--write-tree", base_ref, "HEAD")
        return result
    else:
        assert not p.stdout


def collect(report):
    p = subprocess.run([sys.executable, "-I", str(scripts / "cloud_evidence.py")],
                       text=True, input=json.dumps(report), capture_output=True)
    assert p.returncode in (0, 1)
    return json.loads(p.stdout)


commit("readme.md", "doc")
doc = snapshot()
del doc["review"]
run(doc)
plain = dict(doc, review=None, evidence=[])
run(plain, required=None, risk=False)
run(dict(plain, extra=True), "snapshot", required=None)
run(dict(plain, waivers=[{}]), "waiver", required=None)
run(plain, "base", base_ref="candidate")
git("checkout", "-qb", "release/1.12", "main")
release = commit("stable.md", "stable")
git("checkout", "-q", "candidate")
run(dict(plain, base=release), required=None, base_ref="release/1.12")
run(plain, "base SHA", base_ref="release/1.12")
image = dict(sha=doc["head"], check="os-smoke-ubuntu", conclusion="success", verdict="PASS", cleanup=[])
isolated = dict(plain, evidence=[dict(actor=bot, report=image)])
run(isolated, required=image["check"])
image["conclusion"] = "failure"
run(isolated, "conclusion", required=None)
run(dict(plain, body="ru.AZ-2 GO-2026-7052 GH-1234 rc-1 vm-1 sg-1 docs/internal/standalone/DECISIONS.md "
                     "handoff/ release-plan ABC-internal\nCo-authored-by: Alice Smith <a@example.org>"),
    required=None)
run(dict(plain, title="evo" + "-internal/path"), "public")
# Reuse the repository's positive and negative trailer examples.
source = (scripts.parents[1] / "internal/repolayout/public_trace_test.go").read_text(encoding="utf-8")
trailers = re.findall(r'(?im)^\s*"(co-authored-by:[^"]+)":\s*(true|false),', source)
assert {want for _, want in trailers} == {"true", "false"}
for trailer, want in trailers:
    run(dict(plain, body=trailer), "public" if want == "true" else "", required=None)
for prefix in ("R", "ОР"):
    run(dict(plain, body=prefix + "-" + str(123)), "public")

git("checkout", "-qb", "migration")
Path("changelog.d").mkdir()
commit("changelog.d/x.md", "### Миграция\n")
run(dict(snapshot(), review=None), "review")
assert run(snapshot())["sensitive"]
git("checkout", "-qb", "notes", "candidate")
commit("CHANGELOG.md", "### Миграция\n")
run(dict(snapshot(), review=None), "review")
git("checkout", "-qb", "tools", "candidate")
Path("internal/tools").mkdir(parents=True)
commit("internal/tools/tools_dns.go", "package tools")
tools = snapshot()
tools["review"] = None
run(tools, "registry_classes")
run(tools, "review", "--registry-class", "policy")
for classes in (["policy"], ["secrets"], ["breaking"]):
    run(dict(tools, ci=dict(tools["ci"], registry_classes=classes)), "review")
    run(dict(tools, ci=dict(tools["ci"], registry_classes=classes)), "review",
        "--registry-class", "tool-change")
for invalid in (None, "policy", ["unlisted"], [False]):
    run(dict(tools, ci=dict(tools["ci"], registry_classes=invalid)), "registry_classes")
tools["ci"]["registry_classes"] = []
run(tools, "missing evidence for dns", required=None)
run(tools, "review", "--registry-class", "secrets")
dns = tools["evidence"][0]["report"]
dns.update(check="dns", cleanup=[dict(dns["cleanup"][0], kind=k) for k in ("dns", "vpc")])
assert not run(tools, "", "--registry-class", "new-tool", "--registry-class", "tool-change",
               required=None)["sensitive"]
git("checkout", "-qb", "command", "candidate")
Path("cmd").mkdir()
commit("cmd/x_test.go", "package main")
run(dict(snapshot(), review=None))
commit("cmd/x.go", "package main")
run(snapshot(), "registry_classes")
git("checkout", "-q", "candidate")
old = commit(target, "first\n")
good = snapshot()
run(good)
run(good, "", "--classify-script", str(scripts / "classify.sh"))
canonical = copy.deepcopy(good)
canonical["evidence"][0]["report"] = collect(good["evidence"][0]["report"])
run(canonical)
canonical["evidence"][0]["report"]["remaining"] = 1
run(canonical, "totals")
run(good, "missing", "--require", "dns")
run(dict(good, auto_merge=False), "auto_merge")
run(good, "review", risk=False)
run(dict(good, gate=good["audit"]), "independent", "--gate", "checker")
run(dict(good, review=good["gate"]), "independent", "--risk", "second")
run(dict(good, review=good["audit"]), "source")
run(dict(good, audit=dict(good["audit"], actor="shatim-ops")), "source", "--auditor", "shatim-ops")
run(dict(good, review=None), "review", "--registry-class", "new-tool")
run(dict(good, body="PRIVATE-term"), "public")
run(dict(good, title="W" + "7-2b"), "public")
run(dict(good, body="#" + str(360 + 1)), "public")
run(dict(good, author="Checker"), "independent")
run(dict(good, evidence=[]), "missing")
run(dict(good, evidence=good["evidence"]*2), "duplicate")
for name in ("gate", "review", "audit", "ci"):
    data = good.copy()
    del data[name]
    run(data, name)
    run(dict(good, **{name: dict(good[name], sha=initial)}), "SHA")
    run(dict(good, **{name: dict(good[name], actor="stranger")}), "source")
    run(dict(good, **{name: dict(good[name], verdict="FAIL")}), name)

data = copy.deepcopy(good)
entry = data["evidence"][0]
entry["actor"] = "stranger"
run(data, "source")
entry["actor"] = "shatim-ops"
run(data, "source", required=None)
entry["actor"] = bot
report = entry["report"]
report["sha"] = initial
run(data, "SHA")
report["sha"] = old
row = report["cleanup"][0]
row.update(status="unknown")
run(data, "UNKNOWN")
row.update(status="clean", filtered_live=1)
run(data, "cleanup")
row.update(filtered_live=0)
report["verdict"] = "SKIP"
run(data, "SKIP")
waiver = dict(actor="shatim-ops", status="WAIVED", check="s3", sha=old, reason="maintenance")
data["waivers"] = [waiver]
run(data)
forged = copy.deepcopy(data)
forged["evidence"][0]["report"] = dict(collect(report), waiver=waiver)
run(forged)
forged["waivers"] = []
run(forged, "waiver")
run(dict(data, waivers=[dict(waiver, actor="stranger")]), "waiver")
run(dict(data, waivers=[dict(waiver, sha=initial)]), "waiver")
report.update(verdict="FAIL")
run(data)
row.update(status="remaining", count=1)
run(data, "remaining")
row.update(status="unknown", count=0)
run(data, "UNKNOWN")
waiver.update(scope="both")
run(data)
report.update(verdict="PASS")
waiver.update(scope="cleanup")
run(data)
run(dict(good, ci=dict(good["ci"], verdict="FAIL"), waivers=[dict(waiver, check="ci")]), "waiver")

commit(classifier, "echo sensitive=no\n")
run(good, "HEAD SHA")
changed = snapshot()
del changed["review"]
run(changed, "review")
run(changed, "classifier", "--classify-script", classifier)
commit("more.md", "text", "Private-term")
run(snapshot(), "public")

git("checkout", "-q", "main")
base = commit("base.md", "base")
git("checkout", "-qb", "updated", old)
git("rebase", "main")
rebased = snapshot()
rebased["review"] = good["review"]
run(rebased, "SHA")
rebased["gate"]["carry_from"] = old
run(rebased)
commit(target, "first  \n")
spaces = snapshot()
spaces["review"] = good["review"]
spaces["gate"]["carry_from"] = old
run(spaces, "tree differs")
commit(target, "second\n")
changed = snapshot()
changed["review"] = good["review"]
changed["gate"]["carry_from"] = old
run(changed, "patch-id")
run(snapshot())
git("checkout", "-qb", "merged", old)
git("merge", "--no-edit", base)
merged = snapshot()
merged["review"] = good["review"]
merged["gate"]["carry_from"] = old
run(merged)
git("checkout", "-q", "main")
commit(target, "temporary\n")
git("revert", "--no-edit", "HEAD")
git("checkout", "-q", "merged")
git("merge", "--no-edit", "main")
overlap = snapshot()
overlap["review"] = good["review"]
overlap["gate"]["carry_from"] = old
run(overlap, "base touched")
git("checkout", "-q", "main")
commit(target, "conflict\n")
git("checkout", "-q", "merged")
run(snapshot(), "merge-tree")
os.chdir(scripts)
temporary.cleanup()
print("ok merge preflight")
PY
