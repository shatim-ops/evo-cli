#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Validate one final check on stdin. Exit 1 also emits valid but blocking reports.

JSON input: sha, check, verdict and cleanup (list of kind/status/count/filtered_live).
Alternatively pass --sha and --check with the final cleanup block(s) on stdin
and --verdict from the job, or the os_smoke_status line for one matrix entry.
Only supply the final steps, including both core and disk for e2e.
--waiver reads a separate authenticated owner record, never a comment body.
"""

import argparse
import json
import re
import sys
from pathlib import Path

OWNER = "shatim-ops"
VERDICTS = ("PASS", "FAIL", "SKIP", "UNKNOWN")
# Fixed reason codes keep arbitrary resource names out of public reports.
REASONS = ("image-unavailable", "service-unavailable", "quota-exhausted",
           "known-failure", "runner-unavailable", "maintenance")
# Match area_kinds in cloud-live.sh. Omitted applicable kinds are never clean.
AREAS = {
    "e2e": "vm fip disk",
    "disk": "vm fip disk image",
    "net": "lb tg vm snat fip disk route subnet vpc net_sg",
    "dns": "dns vpc",
    "s3": "s3",
    "secrets": "secret cert",
    "ca": "ca ar",
    "stack": "lb tg vm fip secret",
    "mcp": "vm fip",
    "pgnet": "vm fip subnet",
    "ops": "pplan backup vm fip disk subnet sg tag",
    "opsevo": "backup vm fip disk sg",
}
KINDS = set(" ".join(AREAS.values()).split())
AREAS["cleanup_only"] = " ".join(sorted(KINDS))
IMAGES = ("os-smoke-astra", "os-smoke-redos", "os-smoke-ubuntu")


class Invalid(ValueError):
    """Only fixed messages and validated tokens may reach stderr."""


def require(condition, message):
    if not condition:
        raise Invalid(message)


def fields(obj, names, context):
    require(isinstance(obj, dict) and obj.keys() == set(names.split()), "invalid " + context)


def unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), "duplicate JSON key")
    return obj


def parse(raw):
    return json.loads(raw, object_pairs_hook=unique)


def valid_sha(sha):
    return isinstance(sha, str) and re.fullmatch("[0-9a-f]{40}", sha) and sha != "0"*40


def validate_waiver(waiver, check, sha):
    fields(waiver, "actor status check sha reason", "waiver fields")
    require(waiver["actor"] == OWNER and waiver["status"] == "WAIVED"
            and waiver["check"] == check and waiver["sha"] == sha
            and waiver["reason"] in REASONS, "invalid waiver actor, check, SHA or reason")


def from_summary(raw, args):
    rows = []
    verdict = args.verdict
    for line in raw.splitlines():
        if line in ("", "~~~"):
            continue
        if args.check in IMAGES:
            match = re.fullmatch(r"os_smoke_status=([A-Z]+)", line)
            require(match and verdict is None, "invalid os-smoke summary")
            verdict = match[1]
        else:
            match = re.fullmatch(r"cleanup kind=(\w+) status=(\w+) count=([0-9]+) filtered_live=([0-9]+)", line)
            require(match, "invalid cleanup summary")
            rows.append(dict(kind=match[1], status=match[2], count=int(match[3]), filtered_live=int(match[4])))
    return dict(check=args.check, sha=args.sha, verdict=verdict, cleanup=rows)


def cleanup(check, rows):
    require(isinstance(rows, list), "invalid cleanup list")
    if check in IMAGES:
        require(not rows, "invalid os-smoke cleanup")
        return dict(cleanup_status=None, remaining=0, unknown=0, filtered_live=0)

    applicable = set(AREAS[check].split())
    seen = set()
    remaining = unknown = live = 0
    for row in rows:
        fields(row, "kind status count filtered_live", "cleanup fields")
        kind, state = row["kind"], row["status"]
        count, filtered = row["count"], row["filtered_live"]
        require(isinstance(kind, str) and kind in KINDS and kind not in seen, "invalid cleanup kind")
        seen.add(kind)
        require(all(type(n) is int and 0 <= n <= 2147483647 for n in (count, filtered)),
                "invalid cleanup count")
        if kind not in applicable:
            require(state == "not_applicable" and not count and not filtered, "invalid cleanup scope")
        else:
            require((state == "clean" and count == 0) or (state == "remaining" and count > 0)
                    or state == "unknown", "invalid cleanup status or count")
        remaining += count  # Even an incomplete read may have known leftovers.
        unknown += state == "unknown"
        live += filtered
    require(applicable <= seen, "incomplete cleanup coverage")
    status = "FAIL" if remaining else "UNKNOWN" if unknown or live else "PASS"
    return dict(cleanup_status=status, remaining=remaining, unknown=unknown, filtered_live=live)


def collect(data, waiver=None):
    fields(data, "sha check verdict cleanup", "report fields")
    check, sha, verdict = data["check"], data["sha"], data["verdict"]
    require(valid_sha(sha), "invalid report SHA")
    require(isinstance(check, str) and (check in AREAS or check in IMAGES), "invalid check")
    require(verdict in VERDICTS, "invalid verdict")
    result = dict(data, **cleanup(check, data["cleanup"]))
    errors = []
    if result["remaining"]:
        errors.append("cleanup remaining > 0")
    elif result["cleanup_status"] == "UNKNOWN":
        errors.append("cleanup UNKNOWN")
    if waiver is not None:
        require(not result["remaining"], "waiver forbidden with remaining > 0")
        validate_waiver(waiver, check, sha)
        require(verdict != "PASS", "invalid waiver for PASS")
        result["waiver"] = waiver
    elif verdict != "PASS":
        errors.append(verdict + " without waiver")
    return result, errors


def markdown(report):
    print("###", report["check"], report["sha"], report["verdict"])
    if "waiver" in report:
        w = report["waiver"]
        print("WAIVED", w["actor"], w["check"], w["sha"], w["reason"])
    if report["cleanup"]:
        print("\nCleanup", report["cleanup_status"], "remaining", report["remaining"],
              "unknown", report["unknown"], "filtered_live", report["filtered_live"])
        print("\n| kind | status | count | filtered_live |\n|---|---|---:|---:|")
        for row in report["cleanup"]:
            print("| {kind} | {status} | {count} | {filtered_live} |".format(**row))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sha")
    parser.add_argument("--check")
    parser.add_argument("--verdict")
    parser.add_argument("--waiver", type=Path, help="reason codes: " + ", ".join(REASONS))
    parser.add_argument("--markdown", action="store_true")
    args = parser.parse_args()
    raw = sys.stdin.read()
    data = from_summary(raw, args) if any((args.sha, args.check, args.verdict)) else parse(raw)
    waiver = None
    if args.waiver:
        waiver = parse(args.waiver.read_text(encoding="utf-8"))
        require(waiver is not None, "invalid waiver")
    result, errors = collect(data, waiver)
    if args.markdown:
        markdown(result)
    else:
        print(json.dumps(result, sort_keys=True))
    for error in errors:
        print(error, file=sys.stderr)
    return int(bool(errors))


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Invalid as exc:
        sys.exit(str(exc))
    except (ValueError, RecursionError, OSError):
        sys.exit("invalid input")
