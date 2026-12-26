"""Manual module gates. No payload, identifier or exception text goes to CI.

MODULE_PROBES_JSON is a protected map keyed by group. Example entry:
{"list":"sample_item_list","list_args":{},"get":"sample_item_get",
 "local_id":"<known ID>","foreign_id":"<known object outside this project>",
 "create":"sample_item_create","create_args":{},"update":"sample_item_update",
 "update_args":{"active":false},"cleanup":{"id":"<verified ID>","name":"evo-ci-123-1-0123456789abcdef"}}

Only the list is needed for readonly. Isolation requires a positive get in
the same project (local_id) and a known foreign_id. CRUD needs an object
with a readable name and uses its signed delete operation. Supply update
and update_args only if this object kind supports updates. Manual cleanup
requires an independently confirmed ID and run name in the environment.
"""
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import time
from urllib.parse import urlsplit

GROUPS = ("cnapp", "wf", "repo")


def require(condition):
    if not condition:
        raise ValueError("gate failed")


def verify(root, relative, digest, group, dest):
    require(group in GROUPS and re.fullmatch("[0-9a-fA-F]{64}", digest))
    require(not Path(relative).is_absolute() and relative)
    bundle = root / relative
    require(bundle.resolve(strict=True) == bundle and bundle.is_relative_to(root))
    dest.mkdir(mode=0o700)
    for f in bundle.iterdir():
        if f.name == "index.sig" or f.suffix == ".json":
            require(not f.is_symlink() and f.is_file() and f.stat().st_size <= 65536)
            (dest / f.name).write_bytes(f.read_bytes())
    index = dest / "index.json"
    actual = subprocess.check_output(["sha256sum", str(index)], stderr=subprocess.PIPE)
    require(actual.split()[0].decode() == digest.lower())
    entries = json.loads(index.read_bytes())["entries"]
    require(entries and (dest / "index.sig").stat().st_size in range(1, 513))
    for entry in entries:
        check_endpoint(entry["endpoint"])
    for f in dest.glob("*.json"):
        if f != index:
            check_endpoint(json.loads(f.read_bytes())["endpoint"])


def check_endpoint(url):
    parsed = urlsplit(url)
    host = (parsed.hostname or "").lower().rstrip(".")
    require(parsed.scheme == "https" and host and "@" not in parsed.netloc
            and host != "invalid" and not host.endswith(".invalid"))


def manifest(catalog, group):
    # Bind the operation profiles used below to the pinned index. The CLI
    # verifies the signature, validity interval and admission on every call.
    entries = json.loads((catalog / "index.json").read_bytes())["entries"]
    matches = []
    for f in catalog.glob("*.json"):
        if f.name == "index.json":
            continue
        raw = f.read_bytes()
        m = json.loads(raw)
        if m["group"] == group:
            require(any(e["manifest_sha256"] == hashlib.sha256(raw).hexdigest()
                        and e["module"] == m["module"] and e["endpoint"] == m["endpoint"]
                        for e in entries))
            matches.append(m)
    selected, = matches
    return {op["name"]: op for op in selected["tools"]}


def credentials(group, source):
    require(group in GROUPS and source in ("profile", "file", "env"))
    token = os.environ.pop("TOKEN", "")
    if source != "profile":
        require(token)
        ref = "EVO_MODULE_" + group.upper() + "_TOKEN"
        if source == "env":
            os.environ[ref] = token
        else:
            directory = Path(os.environ["XDG_CONFIG_HOME"]) / "evo/module-tokens"
            directory.mkdir(parents=True, exist_ok=True, mode=0o700)
            (directory / ref).write_text(token)


class NotFound(Exception):
    """A verified CLI absence response."""


def evo(*args, data=None, timeout=90):
    cmd = ["evo", "--modules", str(catalog), "--module-token-source", source, "--json", *args]
    result = subprocess.run(cmd, cwd=work, input=json.dumps(data).encode() if data is not None else b"",
                            capture_output=True, timeout=timeout)
    print("exit=%d" % result.returncode)
    if result.returncode == 4:
        require(not result.stdout and json.loads(result.stderr)["error"]["reason"] == "NOT_FOUND")
        print("reason=NOT_FOUND")
        raise NotFound
    require(result.returncode == 0)
    return json.loads(result.stdout)


def call(op, args, *, timeout=90):
    require("project_id" not in args)
    flags = ["--yes"] if op["profile"] == "mutation/1" else []
    return evo("tools", "call", op["name"], "--args-file", "-", *flags, data=args, timeout=timeout)


def confirm_absent(get, identifier, *, pending=False):
    # Only an acknowledged asynchronous delete permits another read.
    # Include the CLI calls themselves in the 30-second polling budget.
    deadline = time.monotonic() + 30 if pending else None
    for delay in ((0, 1, 2, 4, 8) if pending else (0,)):
        if delay:
            require(time.monotonic() + delay < deadline)
            time.sleep(delay)
        timeout = deadline - time.monotonic() if pending else 90
        require(timeout > 0)
        try:
            result = call(get, {"id": identifier}, timeout=timeout)
        except NotFound:
            return
        require(pending and result["module_answer"]["id"] == identifier)
    raise ValueError("deletion not confirmed")


def mutation(op, kind):
    require(op["profile"] == "mutation/1" and op["mutation"]["kind"] == kind)
    return op["mutation"]


def recover_id(listing, filters, name):
    # If the create response was lost, search all pages for our random
    # marker. Ambiguity, truncation or no match must fail closed.
    args = dict(filters)
    require("page_token" not in args and listing["profile"] == "object-list/1")
    matches = []
    for _ in range(20):
        page = call(listing, args)["module_answer"]
        matches.extend(item["id"] for item in page["items"] if item.get("name") == name)
        if not page.get("next_page_token"):
            owned, = matches
            return owned
        args["page_token"] = page["next_page_token"]
    raise ValueError("incomplete inventory")


def check_owner(get, record):
    require(record["id"] and re.fullmatch("evo-ci-[0-9]+-[0-9]+-[0-9a-f]{16}", record["name"]))
    obj = call(get, {"id": record["id"]})["module_answer"]
    require(obj["id"] == record["id"] and obj["name"] == record["name"])


def exercise(ops, fixture, stage, cleanup):
    saved = work / "created.json"
    manual = os.environ["CLEANUP_ONLY"] == "true"
    if cleanup and not manual and not saved.exists():
        return
    if not cleanup:
        listing = ops[fixture["list"]]
        require(listing["profile"] == "object-list/1")
        page = call(listing, fixture.get("list_args", {}))["module_answer"]
        require(isinstance(page["items"], list))
        print("items=%d" % len(page["items"]))
        if stage == "readonly":
            return
    get = ops[fixture["get"]]
    require(get["profile"] == "object-get/1")
    if not cleanup and stage == "isolation_neg":
        local, foreign = fixture["local_id"], fixture["foreign_id"]
        require(local and foreign and local != foreign)
        require(call(get, {"id": local})["module_answer"]["id"] == local)
        confirm_absent(get, foreign)
        return
    require(stage == "crud_e2e" or manual)
    create = ops[fixture["create"]]
    delete = ops[mutation(create, "create")["delete_operation"]]
    removal = mutation(delete, "delete")
    require(removal["preflight_get"] == get["name"])
    if cleanup:
        record = fixture["cleanup"] if manual else json.loads(saved.read_bytes())
        if not manual and not record["id"]:
            record["id"] = recover_id(ops[fixture["list"]], fixture.get("list_args", {}), record["name"])
        check_owner(get, record)
        obj = call(delete, {removal["target_arg"]: record["id"]})
        require(obj["status"] in ("deleted", "deletion_requested"))
        confirm_absent(get, record["id"], pending=obj["status"] == "deletion_requested")
        print("removed=1")
        return
    updates = {name for name, op in ops.items()
               if op["profile"] == "mutation/1" and op["mutation"]["kind"] == "update"
               and op["object_kind"] == get["object_kind"]}
    if updates:
        require(fixture.get("update") in updates)
        update = ops[fixture["update"]]
        change = update["mutation"]
        fields = fixture["update_args"]
        require(change["preflight_get"] == get["name"] and fields and "name" not in fields
                and change["target_arg"] not in fields)
    else:
        require("update" not in fixture)
    require(any(f["name"] == "name" for f in get["fields"]))
    require(listing["object_kind"] == get["object_kind"])
    marker = "evo-ci-%s-%s-%s" % (os.environ["GITHUB_RUN_ID"],
                                  os.environ["GITHUB_RUN_ATTEMPT"], secrets.token_hex(8))
    # Persist before dispatch. An indeterminate create must never look clean.
    saved.write_text(json.dumps({"name": marker, "id": None}))
    created = call(create, dict(fixture.get("create_args", {}), name=marker))
    record = {"name": marker, "id": created["id"]}
    saved.write_text(json.dumps(record))
    require(created["status"] == "created")
    check_owner(get, record)
    if updates:
        updated = call(update, {**fields, change["target_arg"]: record["id"]})
        require(updated["status"] == "updated" and updated["id"] == record["id"])
        check_owner(get, record)


def receipts():
    directory = work / ".evo/intents"
    count = sum(p.suffix == ".json" for p in directory.iterdir()) if directory.exists() else 0
    summary = "open_receipts=%d" % count
    print(summary)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as out:
        print(summary, file=out)
    require(count == 0)


def main(action):
    group = os.environ["MODULE"]
    if action == "verify":
        verify(Path(os.environ["CATALOG_ROOT"]).resolve(), os.environ["BUNDLE"],
               os.environ["EXPECTED_INDEX_SHA256"], group, catalog)
        return
    if action == "admit":
        ops = manifest(catalog, group)
        work.mkdir(mode=0o700)
        tools = evo("tools", "list", "--group", group)
        require(ops and set(ops) == {t["name"] for t in tools})
        print("admitted=%d" % len(ops))
        return
    require(action in ("probe", "cleanup"))
    try:
        ops = manifest(catalog, group)
        fixture = json.loads(os.environ.pop("FIXTURES"))[group]
        credentials(group, source)
        exercise(ops, fixture, os.environ["STAGE"], action == "cleanup")
    finally:
        if action == "cleanup":
            receipts()


if __name__ == "__main__":
    os.umask(0o077)
    try:
        base = Path(os.environ["RUNNER_TEMP"])
        catalog, work = base / "catalog", base / "probe"
        source = os.environ["SOURCE"]
        main(sys.argv[1])
    except Exception:
        sys.exit("::error::Module gate failed")
