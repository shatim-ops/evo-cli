"""Manual module gates. No payload, identifier or exception text goes to CI.

MODULE_PROBES_JSON is a protected map keyed by group. Example entry:
{"list":"sample_item_list","list_args":{},"get":"sample_item_get",
 "local_id":"<known ID>","foreign_id":"<known object outside this project>",
 "foreign_project_id":"<other project UUID>","foreign_token":"<read-only canary token>",
 "create":"sample_item_create","create_args":{},"update":"sample_item_update",
 "update_args":{"active":false},"cleanup":{"id":"<verified ID>","name":"evo-ci-123-1-0123456789abcdef"}}

Only the list is needed for readonly. Isolation requires a positive get in
the same project (local_id) and a known foreign_id. Optional foreign_project_id
adds explicit project overrides. With foreign_token too, an independent GET
must see the same object before and after the probes. Only then can guarded
update/delete refusals also be checked with --yes. CRUD needs an object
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
import tempfile
import time
from urllib.parse import urlsplit
from uuid import UUID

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


def invoke(*args, data=None, timeout=90, project=None, token_source=None, env=None):
    cmd = ["evo", "--modules", str(catalog), "--module-token-source", token_source or source, "--json"]
    if project is not None:
        cmd.extend(["--project-id", project])
    cmd.extend(args)
    result = subprocess.run(cmd, cwd=work, input=json.dumps(data).encode() if data is not None else b"",
                            capture_output=True, timeout=timeout, env=env)
    print("exit=%d" % result.returncode)
    return result


def evo(*args, data=None, timeout=90):
    result = invoke(*args, data=data, timeout=timeout)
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


def project_uuid(value):
    require(isinstance(value, str))
    uid = UUID(value)
    require(uid.int and str(uid) == value.lower())
    return uid


def canary_snapshot(get, foreign, project, token):
    # A separate config home and a minimal child environment keep both
    # credentials isolated, including when the regular source is file.
    group = os.environ["MODULE"]
    require(group in GROUPS and get["profile"] == "object-get/1")
    with tempfile.TemporaryDirectory(dir=work) as home:
        directory = Path(home) / "evo/module-tokens"
        directory.mkdir(mode=0o700, parents=True)
        path = directory / ("EVO_MODULE_" + group.upper() + "_TOKEN")
        with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w",
                       encoding="utf-8") as out:
            out.write(token)
        env = {"PATH": os.environ["PATH"], "HOME": home, "XDG_CONFIG_HOME": home}
        result = invoke("tools", "call", get["name"], "--args-file", "-", data={"id": foreign},
                        project=project, token_source="file", env=env)
    require(result.returncode == 0)
    obj = json.loads(result.stdout)["module_answer"]
    require(obj["id"] == foreign)
    return json.dumps(obj, sort_keys=True, allow_nan=False)


def confirm_refused(op, args, project=None, *, guard=None):
    require({"project_id", "confirmed", "preview_id", "retry_confirmation"}.isdisjoint(args))

    def probe(*flags):
        result = invoke("tools", "call", op["name"], "--args-file", "-", *flags,
                        data=args, project=project)
        require(open_receipts() == 0)
        require(not result.stdout and result.returncode in (2, 4))
        reason = json.loads(result.stderr)["error"]["reason"]
        require((result.returncode, reason) in ((4, "NOT_FOUND"), (2, "AUTH_FAILED")))
        print("reason=" + reason)

    # Never approve a create. Even for a monitored target, require a
    # refusal before consent and bind the second call to the signed GET.
    probe()
    if guard is not None:
        require(op["profile"] == "mutation/1" and op["mutation"]["kind"] in ("update", "delete")
                and op["mutation"]["preflight_get"] == guard["name"]
                and op["object_kind"] == guard["object_kind"])
        probe("--yes")


def isolation_mutations(ops, fixture, get, project, monitored):
    for kind in ("update", "create", "delete"):
        candidates = [op for op in ops.values() if op["profile"] == "mutation/1"
                      and op["object_kind"] == get["object_kind"] and op["mutation"]["kind"] == kind]
        if not candidates:
            require(kind not in fixture)
            continue
        if kind in fixture:
            op = ops[fixture[kind]]
            require(op in candidates)
        else:
            op, = candidates
        if kind == "create":
            if project:
                args = dict(fixture.get("create_args", {}))
                args.setdefault("name", "evo-ci-" + secrets.token_hex(8))
                confirm_refused(op, args, project)
            continue
        route = mutation(op, kind)
        args = dict(fixture["update_args"]) if kind == "update" else {}
        require((kind != "update" or args) and route["target_arg"] not in args)
        args[route["target_arg"]] = fixture["foreign_id"]
        guard = get if monitored and route.get("preflight_get") == get["name"] else None
        confirm_refused(op, args, guard=guard)
        if project:
            confirm_refused(op, args, project, guard=guard)


def isolation(ops, fixture, listing):
    get = ops[fixture["get"]]
    require(get["profile"] == "object-get/1" and listing["object_kind"] == get["object_kind"])
    local, foreign = fixture["local_id"], fixture["foreign_id"]
    require(all(isinstance(v, str) and v.strip() for v in (local, foreign)) and local != foreign)
    project = fixture.get("foreign_project_id")
    if "foreign_project_id" in fixture:
        require(project_uuid(project) != project_uuid(os.environ["CLOUDRU_PROJECT_ID"]))
    token = fixture.get("foreign_token")
    if "foreign_token" in fixture:
        require(project and isinstance(token, str) and token.strip())
    require(open_receipts() == 0)
    before = canary_snapshot(get, foreign, project, token) if token else None
    try:
        filters = fixture.get("list_args", {})
        check_list(listing, filters)
        require(call(get, {"id": local})["module_answer"]["id"] == local)
        confirm_absent(get, foreign)
        require(open_receipts() == 0)
        if project:
            confirm_refused(listing, filters, project)
            for identifier in (local, foreign):
                confirm_refused(get, {"id": identifier}, project)

        isolation_mutations(ops, fixture, get, project, monitored=before is not None)
    finally:
        if before is not None:
            require(canary_snapshot(get, foreign, project, token) == before)
        receipts()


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


def check_list(listing, filters):
    page = call(listing, filters)["module_answer"]
    require(isinstance(page["items"], list))
    print("items=%d" % len(page["items"]))


def exercise(ops, fixture, stage, cleanup):
    saved = work / "created.json"
    manual = os.environ["CLEANUP_ONLY"] == "true"
    if cleanup and not manual and not saved.exists():
        return
    if not cleanup:
        listing = ops[fixture["list"]]
        require(listing["profile"] == "object-list/1")
        if stage == "isolation_neg":
            isolation(ops, fixture, listing)
            return
        check_list(listing, fixture.get("list_args", {}))
        if stage == "readonly":
            return
    get = ops[fixture["get"]]
    require(get["profile"] == "object-get/1")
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


def open_receipts():
    directory = work / ".evo/intents"
    return sum(p.suffix == ".json" for p in directory.iterdir()) if directory.exists() else 0


def receipts():
    count = open_receipts()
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
