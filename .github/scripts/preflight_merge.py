#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
r"""Offline merge check. Run both Python files from a trusted checkout.

Fetch origin/main and the PR head first. Read a trusted JSON snapshot on stdin
from the authenticated collector, never from PR files or a comment. The collector
must bind actor to the authenticated account, CI and evidence to trusted runs
and head to the live PR. Refresh before merging and pin the returned head/tree.

Fields: base, head, author, title, body, auto_merge, audit, gate, ci, review
(required for sensitive paths), evidence and waivers. Decisions have actor,
sha and verdict. Only gate may add carry_from (previous review SHA).
Evidence entries have actor and report (cloud_evidence input or output).
Supply waivers independently even when embedded in an output report.
Policy arguments and the private list of prohibited names (including internal
labels and model names) come from outside the PR. Example:
  python3 -IB preflight_merge.py --reviewer LOGIN --require e2e \
      --deny-file /trusted/terms < snapshot.json
"""

import argparse
import json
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
MARKERS = re.compile(
    r"[-_]internal\b|#36[12]\b|\b(?:w\d+|[a-zа-я]{1,2})-\d+[a-z]?\b"
    r"|^\s*co-authored-by\s*:|docs/internal/|\bhandoff/|\brelease-plan\b",
    re.MULTILINE,
)


def git(*args, data=None):
    command = ["git", "--no-replace-objects", *args]
    p = subprocess.run(command, input=data, capture_output=True)
    require(p.returncode == 0, "git " + args[0] + " failed or conflicted")
    return p.stdout


def rev(ref):
    return git("rev-parse", "--verify", "--end-of-options", ref + "^{commit}").decode().strip()


def main_sha():
    if git("for-each-ref", "--format=%(objectname)", "refs/remotes/origin/main"):
        return rev("refs/remotes/origin/main")
    return rev("refs/heads/main")


def diff(base, head, *flags):
    return git("diff", "--no-renames", "--no-ext-diff", "--no-textconv",
               "--ignore-submodules=none", *flags, base + "..." + head, "--")


def classify(base, paths, script):
    # Read the committed blob even if the PR replaces the file with a symlink.
    trusted = git("cat-file", "blob", base + ":" + CLASSIFIER)
    if script:
        require(script.read_bytes() == trusted, "classifier differs from main")
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp, "classify.sh")
        path.write_bytes(trusted)
        p = subprocess.run(["bash", str(path), "-z"], input=paths, cwd=tmp,
                           capture_output=True, env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"})
    require(p.returncode == 0, "classifier failed")
    lines = p.stdout.decode().splitlines()
    result = dict(line.split("=", 1) for line in lines)
    fields(result, "sensitive classes before after macos", "classifier output")
    require(len(lines) == len(result) and result["sensitive"] in ("yes", "no"),
            "invalid classifier decision")
    return result["sensitive"] == "yes", set(result["before"].split())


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
    fields(record, keys, name)
    require(record["actor"] in actors, "untrusted " + name + " source")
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
        cloud.validate_waiver(w, check, head)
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
        require(entry["actor"] in (BOT, cloud.OWNER), "untrusted evidence source")
        report = entry["report"]
        require(isinstance(report, dict) and report.get("sha") == head, "evidence SHA mismatch")
        check = report.get("check")
        require(isinstance(check, str) and check not in seen, "duplicate or invalid evidence check")
        seen.add(check)
        raw = {key: report[key] for key in ("sha", "check", "verdict", "cleanup") if key in report}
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
    require(seen.intersection(cloud.AREAS), "missing cleanup evidence")
    errors.extend("missing evidence for " + check for check in sorted(required - seen))
    return errors


def normalized(text):
    return unicodedata.normalize("NFKC", text).casefold()


def check_text(data, base, head, deny_file):
    terms = [normalized(t.strip()) for t in deny_file.read_text(encoding="utf-8").splitlines() if t.strip()]
    require(terms, "empty private deny list")
    require(isinstance(data.get("title"), str) and isinstance(data.get("body"), str),
            "missing public text")
    commits = git("log", "--format=%B", base + ".." + head, "--").decode()
    for text in (data["title"], data["body"], commits):
        text = normalized(text)
        require(not MARKERS.search(text) and not any(term in text for term in terms),
                "forbidden marker in public text")


def preflight(args, data):
    require(isinstance(data, dict), "invalid snapshot")
    base, head = main_sha(), rev(args.head)
    require(data.get("head") == head, "HEAD SHA mismatch")
    require(data.get("base") == base, "base SHA mismatch")
    require("auto_merge" in data and data["auto_merge"] is None, "auto_merge must be null")
    author = data.get("author")
    require(isinstance(author, str) and re.fullmatch(r"[a-zA-Z0-9-]+(?:\[bot\])?", author),
            "invalid author")
    require(all(re.fullmatch(r"[a-zA-Z0-9-]+", actor) for actor in args.reviewer),
            "invalid reviewer login")
    check_text(data, base, head, args.deny_file)
    require(valid_sha(git("merge-base", "--all", base, head).decode().strip()),
            "ambiguous merge base")
    paths = diff(base, head, "--name-only", "-z")
    require(paths and paths.endswith(b"\0"), "empty or invalid PR diff")
    sensitive, before = classify(base, paths, args.classify_script)
    for name in ("audit", "gate", "ci"):
        actors = [BOT] if name == "ci" else args.reviewer
        decision(name, data.get(name), actors, author, head)
    carry = data["gate"].get("carry_from")
    if sensitive or "review" in data or carry:
        review = data.get("review")
        decision("review", review, args.reviewer, author, head, bool(carry))
        if carry:
            require(sensitive and carry == review["sha"] != head, "invalid review transfer SHA")
            verify_transfer(carry, base, head, paths)
    errors = check_evidence(data, head, before.union(args.require))
    require(not errors, "\n".join(errors))
    tree = merge_tree(base, head)
    require(head == rev(args.head) and base == main_sha(), "HEAD or base SHA changed")
    return dict(head=head, base=base, tree=tree, sensitive=sensitive)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--head", default="HEAD", help="local PR ref or full SHA")
    parser.add_argument("--classify-script", type=Path, help="trusted copy, verified against main")
    parser.add_argument("--reviewer", action="append", required=True, help="trusted account (repeatable)")
    parser.add_argument("--require", action="append", required=True, choices=tuple(cloud.AREAS) + cloud.IMAGES,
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
