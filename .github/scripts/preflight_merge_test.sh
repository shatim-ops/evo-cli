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
    report = dict(sha=head, check="s3", verdict="PASS",
                  cleanup=[dict(kind="s3", status="clean", count=0, filtered_live=0)])
    return dict(head=head, base=git("rev-parse", "main"), title="Изменение", body="",
                author="writer", auto_merge=None, audit=approval.copy(), gate=approval.copy(),
                review=approval.copy(), ci=dict(approval, actor=bot),
                evidence=[dict(actor=bot, report=report)], waivers=[])


def run(data, error="", *extra):
    cmd = [sys.executable, "-I", "-B", str(scripts / "preflight_merge.py"),
           "--reviewer", "checker", "--require", "s3", "--deny-file", "private", *extra]
    p = subprocess.run(cmd, input=json.dumps(data), text=True, capture_output=True)
    assert p.returncode == int(bool(error)), (error, p.returncode, p.stdout, p.stderr)
    assert error in p.stderr and "Traceback" not in p.stderr, (error, p.stderr)
    if not error:
        assert json.loads(p.stdout)["tree"] == git("merge-tree", "--write-tree", "main", "HEAD")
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
run(dict(good, title="ABC-internal/path"), "public")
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
entry["actor"] = bot
report = entry["report"]
report["sha"] = initial
run(data, "SHA")
report["sha"] = old
row = report["cleanup"][0]
row.update(status="unknown")
run(data, "UNKNOWN")
row.update(status="clean", filtered_live=1)
run(data, "UNKNOWN")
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
