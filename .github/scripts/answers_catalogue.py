#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-FileContributor: Тимур Шакирбеков
# SPDX-License-Identifier: Apache-2.0
"""Catalogue lines from the file of EVO_RECORD_ANSWERS (plan 1.9, #1716).

The raw file holds the host and the segments of the path that are not ids
(a bucket, a key of S3, a DNS zone): it is never committed or uploaded
(«Риск», conclusion 206, condition У2). What leaves the job is this
output: a line passes only when its host is a service of the inventory
and its path matches a template of scripts/api-contract.json or
scripts/probe-requests.json — the request out is the template, not the
record; a path of the body passes only when scripts/api-contract-fields.json
lists it for that request or an embedded adapter declares the read, and
no field of the remote console passes at all (D110, #1860). What is
dropped is counted on stderr by reason; nothing else of a record reaches
stderr, which goes to a public log (#1862).

usage: answers_catalogue.py --root REPO --source TEXT --date YYYY-MM-DD RAW
"""
import argparse
import json
import os
import re
import sys
from urllib.parse import urlsplit

# The kinds httpretry.AnswerShape writes: the generator lets out a kind of
# this set alone, so a writer that put a value there would not reach the
# artifact («Риск», conclusion 226, У1).
KINDS = {"uuid", "name", "number", "bool", "null", "object", "array"}
# Fields of the remote console of a VM (D110: its link is a secret) stay
# out of the catalogue by name, not only by value, whatever the inventory
# lists for the request: scripts/api-contract-fields.json is the contract
# of the API and keeps them (task #1857, item 2; finding #1860).
CONSOLE_FIELD = re.compile(r"^(remote_console|vnc)_", re.IGNORECASE)


def templates(root):
    """Keep the wire origin and base path separate from spec-relative keys."""
    out, origins, reads = {}, {}, {}
    with open(os.path.join(root, "scripts", "api-contract.json"), encoding="utf-8") as f:
        for s in json.load(f)["services"]:
            svc = s["name"]
            base = urlsplit(s.get("base_url", f"https://{svc}.api.cloud.ru"))
            origins[base.netloc] = (svc, base.path.rstrip("/"))
            for q in s["requests"]:
                out.setdefault((svc, q["method"]), set()).add(q["path"])
                if "base_url" in s:
                    reads[svc, q["method"], q["path"]] = set(q.get("reads", ()))
    with open(os.path.join(root, "scripts", "probe-requests.json"), encoding="utf-8") as f:
        for p in json.load(f)["probes"]:
            for q in p["requests"]:
                svc = q["spec"].split("/", 1)[0]
                origins.setdefault(f"{svc}.api.cloud.ru", (svc, ""))
                out.setdefault((svc, q["method"]), set()).add(q["path"])
    return out, origins, reads


def match(tmpls, path):
    """The template path matches, the most literal one; None when none."""
    segs = path.strip("/").split("/")
    best, best_params = None, None
    for t in tmpls:
        ts = t.strip("/").split("/")
        if len(ts) != len(segs):
            continue
        params = 0
        for a, b in zip(ts, segs):
            if a.startswith("{") and a.endswith("}"):
                params += 1
            elif a != b:
                break
        else:
            if best is None or params < best_params:
                best, best_params = t, params
    return best


def slug(text):
    return re.sub(r"[^a-z0-9]+", "-", text.lower()).strip("-")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", required=True)
    ap.add_argument("--source", required=True)
    ap.add_argument("--date", required=True)
    ap.add_argument("raw")
    a = ap.parse_args()

    tmpl, origins, reads = templates(a.root)
    with open(os.path.join(a.root, "scripts", "api-contract-fields.json"), encoding="utf-8") as f:
        fields = json.load(f)["requests"]

    count = {"строк": 0, "принято": 0, "не JSON": 0, "хост вне описи": 0, "путь вне описи": 0, "полей вне описи": 0, "полей с разным типом": 0, "видов вне набора": 0, "полей консоли": 0}
    entries = {}
    lines = []
    if os.path.exists(a.raw):
        with open(a.raw, encoding="utf-8", errors="replace") as f:
            lines = f.read().splitlines()
    for raw in lines:
        if not raw.strip():
            continue
        count["строк"] += 1
        try:
            rec = json.loads(raw)
            method, url = rec["request"].split(" ", 1)
            status = int(rec["status"])
            paths = rec.get("paths") or {}
            if not isinstance(paths, dict):
                raise TypeError("paths")
            # Inside the guard: urlsplit names the netloc in its error, and
            # the error of a line must not carry the line (#1862).
            u = urlsplit(url)
        except (ValueError, KeyError, TypeError, AttributeError):
            count["не JSON"] += 1
            continue
        host = u.netloc.lower()
        if u.scheme != "https" or host not in origins:
            count["хост вне описи"] += 1
            continue
        svc, prefix = origins[host]
        t = None
        if u.path.startswith(prefix + "/"):
            t = match(tmpl.get((svc, method), ()), u.path[len(prefix):])
        if t is None:
            count["путь вне описи"] += 1
            continue
        allowed = set(fields.get(f"{svc} {method} {t}", ()))
        # For writes the field baseline describes the request body.
        if (svc, method, t) in reads:
            if method != "GET":
                allowed.clear()
            allowed.update(reads[svc, method, t])
        kept = {}
        for p, kind in paths.items():
            if any(CONSOLE_FIELD.match(seg.removesuffix("[]")) for seg in p.split(".")):
                count["полей консоли"] += 1
                continue
            if "*" in p.split(".") or p.replace(".[]", "[]") not in allowed:
                count["полей вне описи"] += 1
                continue
            if not isinstance(kind, str) or kind not in KINDS:
                count["видов вне набора"] += 1
                continue
            kept[p] = kind
        count["принято"] += 1
        request = f"{method} https://{host}{prefix}{t}"
        key = (request, status)
        e = entries.setdefault(key, {
            "id": slug(f"{svc}-{method}-{t}-{status}"),
            "request": request,
            "status": status,
            "source": a.source,
            "recorded": a.date,
            "paths": {},
        })
        for p, kind in kept.items():
            prev = e["paths"].get(p)
            # Two records that disagree on a kind leave it unknown.
            if prev not in (None, kind, "?"):
                count["полей с разным типом"] += 1
            e["paths"][p] = kind if prev in (None, kind) else "?"

    print(json.dumps(sorted(entries.values(), key=lambda e: e["id"]), ensure_ascii=False, indent=2, sort_keys=True))
    print("answers-catalogue: " + ", ".join(f"{k}: {v}" for k, v in count.items()), file=sys.stderr)


if __name__ == "__main__":
    try:
        main()
    except Exception as e:  # noqa: BLE001
        # The message and the traceback of an error may quote a record, and
        # stderr goes to a public log (#1862): the kind of the error alone.
        print(f"answers-catalogue: сбой генератора ({type(e).__name__})", file=sys.stderr)
        sys.exit(1)
