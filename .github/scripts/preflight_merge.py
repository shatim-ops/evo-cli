#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
r"""Offline merge check. Run both Python files from a trusted checkout.

Fetch origin/main, the target branch and the PR head first. Read a trusted JSON snapshot on stdin
from the authenticated collector, never from PR files or a comment. The collector
must bind actor to the authenticated account, CI and evidence to trusted runs
and head to the live PR. Refresh before merging and pin the returned head/tree.

Fields: base, head, author, title, body, auto_merge, audit, gate, ci, review
(required for sensitive paths), evidence and waivers. Decisions have actor,
sha and verdict. Only gate may add carry_from (previous review SHA). CI may
include registry_classes (a list, empty if the registry diff found no changes).
Evidence entries have actor and report (cloud_evidence input or output).
Supply waivers independently even when embedded in an output report.
Policy arguments and the private list of prohibited names (including internal
labels and model names) come from outside the PR. Example:
  python3 -IB preflight_merge.py --auditor LOGIN1 --gate LOGIN2 --risk LOGIN3 --require e2e \
      --deny-file /trusted/terms < snapshot.json
"""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unicodedata

sys.path.insert(0, str(Path(__file__).resolve().parent))
import cloud_evidence as cloud
from cloud_evidence import Invalid, fields, require, valid_sha

BOT = "github-actions[bot]"
CLASSIFIER = ".github/scripts/classify.sh"
REGISTRY = ("policy", "secrets", "breaking", "new-tool", "tool-change")
MARKERS = re.compile(
    r"\bevo[-_]internal\b|#36[12]\b|\b(?:w\d+|r|ор)-\d+[a-z]?\b"
)


def git(*args, data=None):
    command = ["git", "--no-replace-objects", *args]
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
    p = subprocess.run(command, input=data, capture_output=True, env=env)
    require(p.returncode == 0, "git " + args[0] + " failed or conflicted")
    return p.stdout


def rev(ref):
    return git("rev-parse", "--verify", "--end-of-options", ref + "^{commit}").decode().strip()


def branch_sha(name):
    require(name == "main" or re.fullmatch(r"release/[a-zA-Z0-9._/-]+", name), "invalid base ref")
    remote = "refs/remotes/origin/" + name
    git("check-ref-format", remote)
    if git("for-each-ref", "--format=%(refname)", remote).strip() == remote.encode():
        return rev(remote)
    return rev("refs/heads/" + name)


def diff(base, head, *flags, files=()):
    return git("diff", "--no-renames", "--no-ext-diff", "--no-textconv",
               "--ignore-submodules=none", *flags, base + "..." + head, "--", *files)


def registry_classes(paths, ci, extra):
    needed = any(p.startswith((b"internal/tools/", b"cmd/")) and p.endswith(b".go")
                 and not p.endswith(b"_test.go") for p in paths.split(b"\0"))
    require(not needed or "registry_classes" in ci or extra, "missing registry_classes")
    classes = ci.get("registry_classes", [])
    require(isinstance(classes, list) and all(c in REGISTRY for c in classes),
            "invalid registry_classes")
    return sorted(set(classes).union(extra))


def classify(main, paths, script, migration, classes):
    # Read the committed blob even if the PR replaces the file with a symlink.
    trusted = git("cat-file", "blob", main + ":" + CLASSIFIER)
    if script:
        require(script.read_bytes() == trusted, "classifier differs from main")
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp, "classify.sh")
        path.write_bytes(trusted)
        env = {"PATH": "/usr/bin:/bin", "LC_ALL": "C", "MIGRATION": "1" if migration else "0",
               "REGISTRY": " ".join(classes)}
        p = subprocess.run(["bash", str(path), "-z"], input=paths, cwd=tmp,
                           capture_output=True, env=env)
    require(p.returncode == 0, "classifier failed")
    lines = p.stdout.decode().splitlines()
    result = dict(line.split("=", 1) for line in lines)
    fields(result, "sensitive classes before after macos", "classifier output")
    require(len(lines) == len(result) and result["sensitive"] in ("yes", "no"),
            "invalid classifier decision")
    sensitive = result["sensitive"] == "yes" or migration or "breaking" in result["classes"].split()
    return sensitive, set(result["before"].split())


def merge_tree(base, head):
    tree = git("merge-tree", "--write-tree", base, head).decode().strip()
    require(valid_sha(tree), "invalid merge-tree result")
    return tree


def patch_id(base, head):
    patch = diff(base, head, "--binary", "--full-index", "--no-color")
    lines = git("patch-id", "--stable", data=patch).decode().splitlines()
    require(len(lines) == 1 and valid_sha(lines[0].split(" ")[0]), "invalid patch-id")
    return lines[0].split(" ")[0]


def verify_transfer(old, base, head, paths):
    # A stable patch-id ignores whitespace. Require the exact clean merge
    # tree too, and check intervening base commits even for reverted edits.
    require(rev(old) == old, "invalid previous review SHA")
    fork = git("merge-base", "--all", base, old).decode().strip()
    require(valid_sha(fork) and fork != base and
            git("merge-base", "--all", base, head).decode().strip() == base,
            "review SHA transfer requires an updated base")
    require(patch_id(fork, old) == patch_id(base, head), "review patch-id changed")
    old_paths = diff(fork, old, "--name-only", "-z")
    touched = git("log", "--format=", "--name-only", "-z", "--no-renames",
                  "--diff-merges=first-parent", fork + ".." + base, "--")
    require(old_paths == paths and set(paths.split(b"\0")[:-1]).isdisjoint(touched.split(b"\0")),
            "base touched reviewed paths")
    require(merge_tree(base, old) == git("rev-parse", head + "^{tree}").decode().strip(),
            "review transfer tree differs")


def decision(name, record, actors, author, sha, carry=False):
    require(isinstance(record, dict), "missing " + name)
    keys = "actor sha verdict"
    if name == "gate" and "carry_from" in record:
        keys += " carry_from"
        require(valid_sha(record["carry_from"]), "invalid gate SHA")
    if name == "ci" and "registry_classes" in record:
        keys += " registry_classes"
    fields(record, keys, name)
    require(record["actor"] in actors and record["actor"].casefold() != cloud.OWNER,
            "untrusted " + name + " source")
    require(record["actor"].casefold() != author.casefold(), name + " must be independent")
    require(valid_sha(record["sha"]) and (record["sha"] == sha or carry), name + " SHA mismatch")
    if name != "ci":
        require(record["verdict"] == "PASS", name + " approval missing")


def check_evidence(data, head, required):
    waivers = {}
    require(isinstance(data.get("waivers"), list), "missing waiver list")
    for w in data["waivers"]:
        require(isinstance(w, dict) and isinstance(w.get("check"), str), "invalid waiver")
        check = w["check"]
        scope = cloud.validate_waiver(w, check, head)
        require(check != "ci" or scope != "cleanup", "invalid ci waiver scope")
        require(check not in waivers, "duplicate waiver")
        waivers[check] = w

    errors = []
    ci = data["ci"]["verdict"]
    require(ci in cloud.VERDICTS, "invalid ci verdict")
    if ci != "PASS" and not waivers.pop("ci", None):
        errors.append("ci " + ci + " without waiver")
    seen = set()
    require(isinstance(data.get("evidence"), list), "missing evidence")
    for entry in data["evidence"]:
        fields(entry, "actor report", "evidence entry")
        require(entry["actor"] == BOT, "untrusted evidence source")
        report = entry["report"]
        require(isinstance(report, dict) and report.get("sha") == head, "evidence SHA mismatch")
        check = report.get("check")
        require(isinstance(check, str) and check not in seen, "duplicate or invalid evidence check")
        seen.add(check)
        raw = {key: report[key] for key in cloud.REPORT_FIELDS.split() if key in report}
        waiver = waivers.pop(check, None)
        verified, problems = cloud.collect(raw, waiver)
        # Recompute totals from individual kinds. An embedded waiver alone
        # has no authority, even when the report came from an allowed bot.
        if report.keys() != raw.keys():
            expected = verified.copy()
            if "waiver" not in report:
                expected.pop("waiver", None)
            require(json.dumps(report, sort_keys=True) == json.dumps(expected, sort_keys=True),
                    "invalid evidence totals or waiver")
        if verified["remaining"] and data["waivers"]:
            raise Invalid("remaining > 0 forbids all waivers")
        errors.extend(check + " " + problem for problem in problems)
    require(not waivers, "unmatched waiver")
    errors.extend("missing evidence for " + check for check in sorted(required - seen))
    return errors


def normalized(text):
    return unicodedata.normalize("NFKC", text).casefold()


def prohibited_trailer(text):
    if "co-authored-by:" not in text:
        return False
    # Share the repository's trailer rule without publishing a second name list.
    # Read only the trusted checkout containing this script, never the PR tree.
    source = Path(__file__).resolve().parents[2] / "internal/repolayout/public_trace_test.go"
    match = re.search(r"^var modelCoauthor = regexp\.MustCompile\(`([^`]+)`\)$",
                      source.read_text(encoding="utf-8"), re.MULTILINE)
    require(match, "missing public trailer rule")
    return re.search(match[1], text) is not None


def check_text(data, base, head, deny_file):
    terms = [normalized(t.strip()) for t in deny_file.read_text(encoding="utf-8").splitlines() if t.strip()]
    require(terms, "empty private deny list")
    require(isinstance(data.get("title"), str) and isinstance(data.get("body"), str),
            "missing public text")
    commits = git("log", "--format=%B", base + ".." + head, "--").decode()
    for text in (data["title"], data["body"], commits):
        text = normalized(text)
        require(not MARKERS.search(text) and not prohibited_trailer(text)
                and not any(term in text for term in terms),
                "forbidden marker in public text")


def preflight(args, data):
    require(isinstance(data, dict), "invalid snapshot")
    for key in ("audit", "gate", "ci"):
        require(key in data, "missing " + key)
    data = {"review": None, "evidence": [], "waivers": [], **data}
    fields(data, "head base title body author auto_merge audit gate review ci evidence waivers", "snapshot")
    main = branch_sha("main")
    base = main if args.base_ref == "main" else branch_sha(args.base_ref)
    head = rev(args.head)
    require(data.get("head") == head, "HEAD SHA mismatch")
    require(data.get("base") == base, "base SHA mismatch")
    require("auto_merge" in data and data["auto_merge"] is None, "auto_merge must be null")
    author = data.get("author")
    require(isinstance(author, str) and re.fullmatch(r"[a-zA-Z0-9-]+(?:\[bot\])?", author),
            "invalid author")
    roles = {"audit": args.auditor, "gate": args.gate, "review": args.risk}
    require(all(re.fullmatch(r"[a-zA-Z0-9-]+", actor)
                for actors in roles.values() for actor in actors), "invalid reviewer login")
    decision("ci", data["ci"], [BOT], author, head)
    for name in ("audit", "gate"):
        decision(name, data[name], roles[name], author, head)
    check_text(data, base, head, args.deny_file)
    require(valid_sha(git("merge-base", "--all", base, head).decode().strip()),
            "ambiguous merge base")
    paths = diff(base, head, "--name-only", "-z")
    require(paths and paths.endswith(b"\0"), "empty or invalid PR diff")
    classes = registry_classes(paths, data["ci"], args.registry_class)
    changes = diff(base, head, "-U0", "--text", "--no-color",
                   files=(":(top)CHANGELOG.md", ":(top)changelog.d"))
    migration = any(line.startswith("+### Миграция".encode()) for line in changes.splitlines())
    sensitive, before = classify(main, paths, args.classify_script, migration, classes)
    carry = data["gate"].get("carry_from")
    if sensitive or data.get("review") is not None or carry:
        review = data.get("review")
        decision("review", review, roles["review"], author, head, bool(carry))
        if carry:
            require(sensitive and carry == review["sha"] != head, "invalid review transfer SHA")
            verify_transfer(carry, base, head, paths)
    signers = [data[name]["actor"].casefold() for name in roles if data[name] is not None]
    require(len(signers) == len(set(signers)), "approvals must be independent")
    errors = check_evidence(data, head, before.union(args.require))
    require(not errors, "\n".join(errors))
    tree = merge_tree(base, head)
    require(head == rev(args.head) and main == branch_sha("main")
            and (args.base_ref == "main" or base == branch_sha(args.base_ref)), "HEAD or base SHA changed")
    return dict(head=head, base=base, tree=tree, sensitive=sensitive)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--head", default="HEAD", help="local PR ref or full SHA")
    parser.add_argument("--base-ref", default="main", help="main or release/*")
    parser.add_argument("--classify-script", type=Path, help="trusted copy, verified against main")
    parser.add_argument("--auditor", action="append", required=True, help="trusted audit account (repeatable)")
    parser.add_argument("--gate", action="append", required=True, help="trusted gate account (repeatable)")
    parser.add_argument("--risk", action="append", default=[], help="trusted review account (repeatable)")
    parser.add_argument("--registry-class", action="append", default=[], choices=REGISTRY)
    parser.add_argument("--require", action="append", default=[], choices=tuple(cloud.AREAS) + cloud.IMAGES,
                        help="mandatory cloud check (repeatable, in addition to classified areas)")
    parser.add_argument("--deny-file", required=True, type=Path, help="private terms, one per line")
    args = parser.parse_args()
    print(json.dumps(preflight(args, cloud.parse(sys.stdin.read())), sort_keys=True))


if __name__ == "__main__":
    try:
        main()
    except Invalid as exc:
        sys.exit(str(exc))
    except (ValueError, RecursionError, OSError):
        sys.exit("invalid input or inaccessible file")
