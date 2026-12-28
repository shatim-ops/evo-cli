#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-FileContributor: Тимур Шакирбеков
# SPDX-License-Identifier: Apache-2.0
"""Offline gateway checks. Requires Go, Git and deadcode on PATH.

Run from a checkout with all new Go sources staged. Each negative control
uses a separate directory. Only a failure of the named test with the
expected diagnostic counts. Compilation and tool failures abort the run.
"""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parents[1]
ENV = dict(os.environ, GOPROXY="off", GOTOOLCHAIN="local", GOWORK="off",
           GOFLAGS="-mod=readonly", GOENV="off")

GUARD = """\tif err := httpretry.NoteWriteStrict(s.ctx); err != nil {
\t\treturn nil, err
\t}
"""
PROJECT = """\twant, got := args["project_id"].(string), obj["project_id"].(string)
\tif !strings.EqualFold(want, got) {
\t\treturn nil, errIdentity
\t}
"""
BIND = "input, err := json.Marshal(externalArgs(args))"
SEND = "result.out, err = s.sendMutation(op, args)"
EXCHANGE = "m.exchange(ctx, mod, op, args, secrets, mutationBudget, begin)"
CONTROLS = [
    ("receipt", "gateway/client.go",
     [(GUARD, "")],
     "gateway", "TestLedgerOutcomes/created/tree", "missing durable Sent at provider"),
    ("project", "gateway/schema.go", [(PROJECT, "")],
     "gateway", "TestLedgerOutcomes/foreign/tree", "exit=0 want 5"),
    ("secret", "tools/gate.go",
     [(BIND, """visible := externalArgs(args)
    for _, field := range op.SecretArgs { delete(visible, field) }
    input, err := json.Marshal(visible)""")],
     "gateway", "TestLedgerConsent", "isError=false, want true"),
    ("duplicate", "gateway/mount.go", [(SEND, SEND + "\n\t\t" + SEND)],
     "testrules", "TestGatewaySend", "unexpected gateway edge catalogTransport.invoke sendMutation"),
    ("exchange", "gateway/mutation.go",
     [(EXCHANGE, EXCHANGE + "\n\tresult, err = " + EXCHANGE)],
     "testrules", "TestGatewaySend", "unexpected gateway edge mount.send exchange write"),
    ("reserve", "gateway/verify.go",
     [("IsEmbedded(m.Group) || IsEmbedded(m.Module) || IsEmbeddedTool(m.Module)", "false")],
     "gateway", "TestEmbeddedReservation", "reserved namespace admitted"),
    ("source", "cli/modules.go",
     [('if source == "profile" && !directory {', 'if source == "env" || source == "profile" && !directory {')],
     "cli", "TestEmbeddedSourceAndHTTPRefusals", "catalog opened before checking server selection"),
    ("rest-write", "gateway/adapter_transport.go",
     [("if err := begin(); err != nil {", "if err := error(nil); err != nil {")],
     "testrules", "TestGatewaySend", "unsafe adapter path adapter.roundTrip"),
    ("rest-read", "gateway/adapter_transport.go",
     [("req.Method != http.MethodGet", "req.Method == http.MethodGet")],
     "testrules", "TestGatewaySend", "unsafe adapter path adapter.roundTrip"),
    ("dialer", "gateway/client.go",
     [("dialer.DialContext", "(&net.Dialer{Timeout: dialer.Timeout}).DialContext")],
     "testrules", "TestGatewaySend", "indirect send at client.go"),
]


def output(*args, cwd=ROOT):
    return subprocess.run(args, cwd=cwd, env=ENV, check=True, text=True,
                          stdout=subprocess.PIPE).stdout


def analyze():
    packages = output("go", "list", "./...").splitlines()
    for name in ("gateway", "cli", "tools", "mcp", "testrules"):
        if not any(p.endswith("/internal/" + name) for p in packages):
            raise ValueError("missing package " + name)
    servers = json.loads((ROOT / "scripts/fake-servers.json").read_text(encoding="utf-8"))
    ignored = tuple(path + "/" for path in servers if path != "_comment")
    # Check the analyzer's exit status before filtering any of its output.
    for line in output("deadcode", "./...").splitlines():
        if not line.replace("\\", "/").startswith(ignored):
            raise ValueError(line)
    print(f"checked {len(packages)} packages and deadcode", flush=True)


def check(directory, package, test, diagnostic=None):
    pattern = "/".join("^" + part + "$" for part in test.split("/"))
    run = subprocess.run(["go", "test", "-count=1", "-json", "-run", pattern,
                          "./internal/" + package], cwd=directory, env=ENV,
                         text=True, stdout=subprocess.PIPE)
    events = [json.loads(line) for line in run.stdout.splitlines()]
    if any(e["Action"] == "build-fail" or e.get("FailedBuild") for e in events):
        raise ValueError("build failed for " + test)
    actual = [e for e in events if e.get("Test") == test]
    want, code = ("fail", 1) if diagnostic else ("pass", 0)
    if run.returncode != code or not actual or actual[-1]["Action"] != want:
        raise ValueError(f"{test} exit {run.returncode}, expected {want}")
    if diagnostic:
        for event in actual:
            if diagnostic in event.get("Output", ""):
                print(f"{test} exit 1: {event['Output'].strip()}", flush=True)
                return
        raise ValueError("unexpected failure of " + test)


def main():
    analyze()
    paths = output("git", "ls-files", "-z", "--", "go.mod", "go.sum", "internal").split("\0")
    with tempfile.TemporaryDirectory(prefix="gateway-check-") as base:
        clean = Path(base) / "clean"
        for name in filter(None, paths):
            src = ROOT / name
            if src.is_symlink():
                raise ValueError("unexpected symlink " + name)
            dst = clean / name
            dst.parent.mkdir(exist_ok=True, parents=True)
            shutil.copyfile(src, dst)
        expected = {f"packs/{group}/{kind}.json" for group in ("cnapp", "wf", "repo")
                    for kind in ("adapter", "manifest")}
        actual = json.loads(output("go", "list", "-json", "./internal/gateway", cwd=clean))
        if set(actual.get("EmbedFiles", [])) != expected:
            raise ValueError("unexpected or missing embedded gateway files")
        for package, test in sorted({(c[3], c[4]) for c in CONTROLS}):
            check(clean, package, test)
        for label, path, edits, package, test, diagnostic in CONTROLS:
            copy = Path(base) / label
            shutil.copytree(clean, copy)
            source = copy / "internal" / path
            text = source.read_text(encoding="utf-8")
            for old, new in edits:
                if text.count(old) != 1:
                    raise ValueError("ambiguous edit in " + path)
                text = text.replace(old, new)
            source.write_text(text, encoding="utf-8")
            output("go", "build", "./internal/gateway", cwd=copy)
            check(copy, package, test, diagnostic)


if __name__ == "__main__":
    try:
        main()
    except (subprocess.CalledProcessError, OSError, ValueError) as error:
        sys.exit(f"gateway check failed: {error}")
