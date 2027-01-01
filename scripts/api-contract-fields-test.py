#!/usr/bin/env python3
"""Tests of the field ratchet and of the state ratchet of
scripts/api-contract-check.py, offline.

A fake spec of one service and a fake contract: a field the spec gains after
the baseline fails the check unless evo reads or sends it, it is of an
ignored class or the request accepts it; a new object is one finding, not
one per field under it; --update-fields writes the baseline (release plan
1.6, the ratchet of the specs in job contract).

Usage: python3 scripts/api-contract-fields-test.py
"""
import importlib.util
import io
import json
import os
import shutil
import sys
import tempfile
import time
import unittest
from contextlib import redirect_stdout, redirect_stderr

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("api_contract_check", os.path.join(HERE, "api-contract-check.py"))
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)

SPEC = """
openapi: 3.0.0
paths:
  /v1/things/{id}:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  id: {type: string}
                  name: {type: string}
                  size: {type: integer}
                  created_at: {type: string}
                  displayName: {type: string}
                  legacy: {type: string, deprecated: true}
                  zone:
                    type: object
                    properties:
                      id: {type: string}
                      name: {type: string}
                  network:
                    type: object
                    properties:
                      subnet: {type: string}
                      vpc: {type: string}
                  tags:
                    type: array
                    items: {type: string}
  /v1/things:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                name: {type: string}
                size: {type: integer}
                state: {type: string, readOnly: true}
                encrypted: {type: boolean}
                options:
                  type: object
                  properties:
                    fast: {type: boolean}
      responses:
        "200": {description: ok}
"""


class FieldRatchet(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.dir, "specs", "svc"))
        with open(os.path.join(self.dir, "specs", "svc", "api.yaml"), "w") as f:
            f.write(SPEC)
        self.contract = {"services": [{"name": "svc", "spec": "svc/api.yaml", "requests": [
            {"method": "GET", "path": "/v1/things/{id}", "reads": ["id", "name"]},
            {"method": "POST", "path": "/v1/things", "body": ["name"]},
        ]}]}
        self.baseline = {"requests": {
            "svc GET /v1/things/{id}": ["id", "name"],
            "svc POST /v1/things": ["name"],
        }}

    def tearDown(self):
        shutil.rmtree(self.dir)

    def run_check(self, *extra):
        cp = os.path.join(self.dir, "contract.json")
        fp = os.path.join(self.dir, "fields.json")
        with open(cp, "w") as f:
            json.dump(self.contract, f)
        with open(fp, "w") as f:
            json.dump(self.baseline, f)
        # No states: the fake spec has none (StateRatchet tests them).
        argv = ["api-contract-check.py", "--specs", os.path.join(self.dir, "specs"), "--contract", cp,
                "--root", self.dir, "--fields", fp, "--states", os.path.join(self.dir, "no-states.json"), *extra]
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = argv
        try:
            with redirect_stdout(out), redirect_stderr(err):
                rc = check.main()
        finally:
            sys.argv = old
        with open(fp) as f:
            return rc, out.getvalue(), json.load(f)

    def test_new_fields(self):
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 1, out)
        # A new field of the answer evo does not read, and a new object once.
        self.assertIn("field-new:size", out)
        self.assertIn("field-new:network", out)
        self.assertNotIn("field-new:network.subnet", out)
        self.assertIn("field-new:tags[]", out)
        # Ignored classes: *_at, display*, deprecated, a mini reference.
        for ignored in ("created_at", "displayName", "legacy", "zone.id", "zone.name"):
            self.assertNotIn("field-new:" + ignored, out)
        # The body: a new field evo does not send; readOnly is ignored.
        self.assertIn("field-new:encrypted", out)
        self.assertNotIn("field-new:state", out)
        # zone itself is an object of a mini reference: new, reported.
        self.assertRegex(out, r"field-new:zone\b(?!\.)")

    def test_read_or_accepted(self):
        req = self.contract["services"][0]["requests"]
        req[0]["reads"] += ["size", "network.subnet", "tags[]", "zone.id"]
        req[0]["accepted"] = {"field-new:network.vpc": "the VPC is named by the subnet"}
        req[1]["body"] += ["size"]
        req[1]["accepted"] = {"field-new:encrypted": "evo creates unencrypted things (declared, #496)",
                              "field-new:options": "evo leaves the options to the platform's defaults"}
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 0, out)
        self.assertNotIn("[error", out)

    def test_gone_and_missing(self):
        self.baseline["requests"]["svc GET /v1/things/{id}"] += ["old_field"]
        del self.baseline["requests"]["svc POST /v1/things"]
        _, out, _ = self.run_check()
        self.assertIn("field-gone:old_field", out)
        self.assertIn("field-baseline-missing", out)

    def test_impact_unknown(self):
        # A field of impact the body of the spec does not have: an error.
        req = self.contract["services"][0]["requests"][1]
        req["impact"] = {"size": "цена", "encrypt": "безопасность; пропуск: план"}
        req["impact"].update({"options.fast": "работа", "options.nope": "работа"})
        _, out, _ = self.run_check()
        self.assertIn("impact-unknown:encrypt", out)
        self.assertNotIn("impact-unknown:size", out)
        # A nested field is looked up through the schema, as body-unknown.
        self.assertNotIn("impact-unknown:options.fast", out)
        self.assertIn("impact-unknown:options.nope", out)

    def test_update(self):
        rc, out, written = self.run_check("--update-fields")
        self.assertEqual(rc, 0, out)
        self.assertIn("network.subnet", written["requests"]["svc GET /v1/things/{id}"])
        self.assertIn("encrypted", written["requests"]["svc POST /v1/things"])
        self.assertIn("_comment", written)
        self.baseline = written
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 0, out)


STATES_SPEC = """
openapi: 3.0.0
paths: {}
components:
  schemas:
    ThingState:
      type: string
      enum: [creating, ready, deleting]
    acme.v1.Thing:
      type: object
      properties:
        status:
          allOf:
            - $ref: "#/components/schemas/ThingState"
        phases:
          type: array
          items: {type: string, enum: [one, two]}
        name: {type: string}
"""


class StateRatchet(unittest.TestCase):
    """The states of scripts/api-contract-states.json against the specs
    (release plan 1.9, «мир несёт каждое состояние из спецификации»): a
    state the spec gains fails the check until the file has it, and the test
    of the worlds then asks for its row."""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.dir, "specs", "svc"))
        with open(os.path.join(self.dir, "specs", "svc", "api.yaml"), "w") as f:
            f.write(STATES_SPEC)
        self.states = {"_comment": "kept", "states": {
            "svc:ThingState": ["creating", "ready", "deleting"],
            "svc:acme.v1.Thing.status": ["creating", "ready", "deleting"],
            "svc:acme.v1.Thing.phases": ["one", "two"],
        }}

    def tearDown(self):
        shutil.rmtree(self.dir)

    def run_check(self, *extra):
        cp = os.path.join(self.dir, "contract.json")
        fp = os.path.join(self.dir, "fields.json")
        sp = os.path.join(self.dir, "states.json")
        with open(cp, "w") as f:
            json.dump({"services": [{"name": "svc", "spec": "svc/api.yaml", "requests": []}]}, f)
        with open(fp, "w") as f:
            json.dump({"requests": {}}, f)
        with open(sp, "w") as f:
            json.dump(self.states, f)
        argv = ["api-contract-check.py", "--specs", os.path.join(self.dir, "specs"), "--contract", cp,
                "--root", self.dir, "--fields", fp, "--states", sp, *extra]
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = argv
        try:
            with redirect_stdout(out), redirect_stderr(err):
                rc = check.main()
        finally:
            sys.argv = old
        with open(sp) as f:
            return rc, out.getvalue(), json.load(f)

    def test_as_the_spec(self):
        # A schema, a field behind allOf and $ref, an array of an enum.
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 0, out)
        self.assertNotIn("state-", out)

    def test_new_state(self):
        self.states["states"]["svc:ThingState"].remove("deleting")
        self.states["states"]["svc:acme.v1.Thing.phases"].remove("two")
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 1, out)
        self.assertIn("state-new:deleting", out)
        self.assertIn("state-new:two", out)
        self.assertEqual(out.count("state-new:"), 2, out)

    def test_guard_state_is_the_response_enum(self):
        paths = """
paths:
  /resource/{id}:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  job:
                    $ref: "#/components/schemas/acme.v1.Thing"
"""
        with open(os.path.join(self.dir, "specs", "svc", "api.yaml"), "w") as f:
            f.write(STATES_SPEC.replace("paths: {}", paths))
        key = "svc:GET /resource/{id} job.status"
        self.states["states"][key] = ["creating", "ready", "deleting"]
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 0, out)
        self.states["states"][key].remove("deleting")
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 1, out)
        self.assertIn("state-new:deleting", out)
        self.states["states"] = {"svc:GET /resource/{id} job.name": ["creating"]}
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 1, out)
        self.assertIn("state-enum-missing", out)

    def test_gone_state_is_no_failure(self):
        self.states["states"]["svc:ThingState"].append("paused")
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 0, out)
        self.assertIn("state-gone:paused", out)

    def test_key_that_names_nothing(self):
        # A schema renamed, a field that is no enum, a service not in the
        # contract: the key holds nothing, and that is an error, not a pass.
        for key, want in (("svc:ThingStatus", "state-enum-missing"), ("svc:acme.v1.Thing.name", "state-enum-missing"),
                          ("other:ThingState", "state-spec-missing")):
            self.states["states"] = {key: ["creating"]}
            rc, out, _ = self.run_check()
            self.assertEqual(rc, 1, key + out)
            self.assertIn(want, out)

    def test_code_only_reads_no_states(self):
        self.states["states"]["svc:ThingState"].remove("deleting")
        rc, out, _ = self.run_check("--code-only")
        self.assertEqual(rc, 0, out)
        self.assertNotIn("state-new", out)

    def test_update(self):
        self.states["states"]["svc:ThingState"] = ["creating", "paused"]
        self.states["states"]["svc:ThingStatus"] = ["kept as it is"]
        rc, out, written = self.run_check("--update-states")
        # The key that names nothing stays an error and stays as it was.
        self.assertEqual(rc, 1, out)
        self.assertEqual(written["states"]["svc:ThingState"], ["creating", "ready", "deleting"])
        self.assertEqual(written["states"]["svc:ThingStatus"], ["kept as it is"])
        self.assertEqual(written["_comment"], "kept")
        del written["states"]["svc:ThingStatus"]
        self.states = written
        rc, out, _ = self.run_check()
        self.assertEqual(rc, 0, out)


CREATE_SPEC = """
openapi: 3.0.0
paths:
  /v1/things:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {id: {type: string}, name: {type: string}}}}}}
  /v1/wrapped:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {thing: {type: object, properties: {id: {type: string}}}}}}}}
  /v1/named:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
  /v1/things/{id}/action:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {id: {type: string}}}}}}
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}}}}
  /v2/secret:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}}}}}}
"""


class CreateAnswer(unittest.TestCase):
    """create-answer-no-id: a create whose answer does not name what it made
    says what holds its repeat (release plan 1.9, «запрос принят, ресурса
    ещё нет — повтор не шлёт второй»; backup_restore, #1580)."""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.dir, "specs", "svc"))
        with open(os.path.join(self.dir, "specs", "svc", "api.yaml"), "w") as f:
            f.write(CREATE_SPEC)
        self.requests = [{"method": "POST", "path": p, "creates": ["thing_create"], "body": ["name"]}
                         for p in ("/v1/things", "/v1/wrapped", "/v1/named", "/v1/things/{id}/action")]

    def tearDown(self):
        shutil.rmtree(self.dir)

    def run_check(self):
        cp = os.path.join(self.dir, "contract.json")
        with open(cp, "w") as f:
            json.dump({"services": [{"name": "svc", "spec": "svc/api.yaml", "requests": self.requests}]}, f)
        argv = ["api-contract-check.py", "--specs", os.path.join(self.dir, "specs"), "--contract", cp, "--root", self.dir,
                "--fields", os.path.join(self.dir, "no-fields.json"), "--states", os.path.join(self.dir, "no-states.json")]
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = argv
        try:
            with redirect_stdout(out), redirect_stderr(err):
                rc = check.main()
        finally:
            sys.argv = old
        return rc, [l for l in out.getvalue().splitlines() if "create-answer-no-id" in l]

    def test_answer_without_the_id_of_what_is_made(self):
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        text = "\n".join(lines)
        # An id of its own, or of the one object the answer wraps: named.
        self.assertNotIn("POST /v1/things ", text)
        self.assertNotIn("/v1/wrapped", text)
        # No id; an action on another resource, whose id the answer has.
        self.assertIn("/v1/named", text)
        self.assertIn("/v1/things/{id}/action", text)
        self.assertEqual(len(lines), 2, text)

    def test_accepted_with_what_holds_the_repeat(self):
        for r in self.requests[2:]:
            r["accepted"] = {"create-answer-no-id": "TestThing_TakenAndNotListedSendsNoSecond"}
        rc, lines = self.run_check()
        self.assertEqual(rc, 0, lines)
        self.assertTrue(all("[accepted]" in l for l in lines), lines)

    def test_a_request_that_creates_nothing_is_not_asked(self):
        for r in self.requests:
            del r["creates"]
        _, lines = self.run_check()
        self.assertEqual(lines, [])

    def test_wrapped_leaf_object_with_read_id_is_named(self):
        # POST /v2/version (secret_add_version) names what it made when evo reads
        # version.id and every 2xx response object types version.id as a non-null
        # positive integer matching receipt.Number("version.id").
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        rc, lines = self.run_check()
        self.assertEqual(rc, 0, lines)
        self.assertEqual(lines, [])
        # Without reading version.id, the check still fails.
        self.requests[0]["reads"] = ["secret.id"]
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        self.assertEqual(len(lines), 1, lines)

    def test_wrapped_leaf_object_id_schema_types(self):
        # Only non-null positive integer satisfies POST /v2/version's version.id;
        # string, number, object, boolean, array, zero-bounded and nullable integer must fail.
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        cases = [
            ("{type: integer}", 0),
            ("{type: integer, format: int32}", 0),
            ("{type: integer, format: int64}", 0),
            ("{type: integer, minimum: 1, maximum: 5}", 0),
            ("{type: string}", 1),
            ("{type: number}", 1),
            ("{type: object}", 1),
            ("{type: object, properties: {value: {type: string}}}", 1),
            ("{type: boolean}", 1),
            ("{type: array, items: {type: integer}}", 1),
            ("{type: integer, nullable: true}", 1),
            ('{type: [integer, "null"]}', 1),
            ("{type: integer, maximum: 0}", 1),
            ("{type: integer, enum: [0, 1]}", 1),
            ("{oneOf: [{type: integer}, {type: boolean}]}", 1),
            ("{oneOf: [{type: boolean}, {type: integer}]}", 1),
            ("{oneOf: [{type: integer}, {type: string}]}", 1),
            ("{oneOf: [{type: integer, format: int32}, {type: integer, format: int64}]}", 1),
        ]
        for id_schema, want_rc in cases:
            with self.subTest(id_schema=id_schema):
                spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + id_schema)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, want_rc, (id_schema, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], id_schema)
                else:
                    self.assertEqual(len(lines), 1, (id_schema, lines))
                    self.assertIn("create-answer-no-id", lines[0])

    def test_wrapped_leaf_object_composite_variants_order_independent(self):
        # Mixed oneOf/anyOf at root or nested object must fail regardless of branch order;
        # a nullable wrapper object or missing branch must also fail.
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        base_schema = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}"
        br_int = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}"
        br_bool = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: boolean}}}}}"
        br_str = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: string}}}}}"
        br_no_ver = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}}}"
        br_int_low = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer, minimum: 1, maximum: 5}}}}}"
        br_int_high = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer, minimum: 10, maximum: 20}}}}}"
        br_int_v1 = '{type: object, required: [kind], properties: {kind: {type: string, const: "v1"}, secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}'
        br_int_v2 = '{type: object, required: [kind], properties: {kind: {type: string, const: "v2"}, secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}'
        cases = [
            ("root_oneOf_int_then_bool", f"{{oneOf: [{br_int}, {br_bool}]}}", 1),
            ("root_oneOf_bool_then_int", f"{{oneOf: [{br_bool}, {br_int}]}}", 1),
            ("root_oneOf_int_then_str", f"{{oneOf: [{br_int}, {br_str}]}}", 1),
            ("root_oneOf_str_then_int", f"{{oneOf: [{br_str}, {br_int}]}}", 1),
            ("root_oneOf_missing_version", f"{{oneOf: [{br_int}, {br_no_ver}]}}", 1),
            ("root_anyOf_int_then_bool", f"{{anyOf: [{br_int}, {br_bool}]}}", 1),
            ("root_anyOf_all_int", f"{{anyOf: [{br_int}, {br_int}]}}", 1),
            ("root_oneOf_duplicate_unsatisfiable", f"{{oneOf: [{br_int}, {br_int}]}}", 1),
            ("root_oneOf_disjoint_ranges_all_int", f"{{oneOf: [{br_int_low}, {br_int_high}]}}", 1),
            ("root_oneOf_disjoint_discriminator_all_int", f"{{oneOf: [{br_int_v1}, {br_int_v2}]}}", 1),
            ("nested_version_oneOf_int_then_bool", "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {oneOf: [{type: object, properties: {id: {type: integer}}}, {type: object, properties: {id: {type: boolean}}}]}}}", 1),
            ("nested_version_oneOf_bool_then_int", "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {oneOf: [{type: object, properties: {id: {type: boolean}}}, {type: object, properties: {id: {type: integer}}}]}}}", 1),
            ("nullable_version_object", "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, nullable: true, properties: {id: {type: integer}}}}}", 1),
        ]
        for label, resp_schema, want_rc in cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_schema, resp_schema)
                self.assertNotEqual(spec, CREATE_SPEC, label)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, want_rc, (label, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], label)
                else:
                    self.assertEqual(len(lines), 1, (label, lines))
                    self.assertIn("create-answer-no-id", lines[0])


    def test_explicit_receipt_contracts_reject_incompatible_schemas(self):
        # Explicit receipt contracts bind each create path to its Go decoder:
        # /v2/secret requires string secret.id, /v2/version requires integer version.id,
        # both require a root JSON object across every 2xx response, and generic
        # `named` heuristics (top-level id, single wrapper, root array) cannot bypass them.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        cases = [
            (
                "secret_two_objects_integer_id",
                "/v2/secret", "secret_create", ["secret.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {parent: {type: object, properties: {id: {type: string}}}, secret: {type: object, properties: {id: {type: integer}}}}}}}}',
                1,
            ),
            (
                "secret_single_wrapper_string_id",
                "/v2/secret", "secret_create", ["secret.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}}}}}}',
                0,
            ),
            (
                "secret_single_wrapper_integer_id",
                "/v2/secret", "secret_create", ["secret.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: integer}}}}}}}}',
                1,
            ),
            (
                "secret_root_array_string_id",
                "/v2/secret", "secret_create", ["secret.id"],
                '        "200": {content: {application/json: {schema: {type: array, items: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}}}}}}}',
                1,
            ),
            (
                "secret_top_id_and_integer_secret_id",
                "/v2/secret", "secret_create", ["secret.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {id: {type: string}, secret: {type: object, properties: {id: {type: integer}}}}}}}}',
                1,
            ),
            (
                "version_two_objects_integer_id",
                "/v2/version", "secret_add_version", ["version.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}}}}',
                0,
            ),
            (
                "version_root_array_integer_id",
                "/v2/version", "secret_add_version", ["version.id"],
                '        "200": {content: {application/json: {schema: {type: array, items: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}}}}}',
                1,
            ),
            (
                "version_single_wrapper_string_id",
                "/v2/version", "secret_add_version", ["version.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {version: {type: object, properties: {id: {type: string}}}}}}}}',
                1,
            ),
            (
                "version_top_id_and_string_version_id",
                "/v2/version", "secret_add_version", ["version.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {id: {type: string}, version: {type: object, properties: {id: {type: string}}}}}}}}',
                1,
            ),
            (
                "version_second_2xx_string_id",
                "/v2/version", "secret_add_version", ["version.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}}}}\n'
                '        "201": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: string}}}}}}}}',
                1,
            ),
            (
                "version_second_2xx_without_schema",
                "/v2/version", "secret_add_version", ["version.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}}}}\n'
                '        "204": {description: no content}',
                1,
            ),
            (
                "unrelated_path_two_objects_integer_leaf_id",
                "/v1/other", "thing_create", ["other.id"],
                '        "200": {content: {application/json: {schema: {type: object, properties: {parent: {type: object, properties: {id: {type: string}}}, other: {type: object, properties: {id: {type: integer}}}}}}}}',
                1,
            ),
        ]
        for label, path, tool, reads, responses, want_rc in cases:
            with self.subTest(label=label):
                spec = (
                    "openapi: 3.0.0\n"
                    "paths:\n"
                    f"  {path}:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    f"{responses}\n"
                )
                with open(spec_path, "w") as f:
                    f.write(spec)
                self.requests = [{"method": "POST", "path": path, "creates": [tool], "body": ["name"], "reads": reads}]
                rc, lines = self.run_check()
                self.assertEqual(rc, want_rc, (label, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], label)
                else:
                    self.assertEqual(len(lines), 1, (label, lines))
                    self.assertIn("create-answer-no-id", lines[0])


    def test_receipt_allowlist_positive_real_schemas(self):
        # Simple real-world OpenAPI 3.0 / Swagger 2.0 schemas (plain objects,
        # $ref, trivial single-item allOf $ref wrapper, annotations, safe bounds)
        # must pass with rc=0.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        int_ok = [
            ("int_plain", "{type: integer}"),
            ("int_int32", "{type: integer, format: int32}"),
            ("int_int64", "{type: integer, format: int64, description: Version ID, readOnly: true, x-custom: 1}"),
            ("int_min0", "{type: integer, minimum: 0}"),
            ("int_min1_max5", "{type: integer, minimum: 1, maximum: 5}"),
            ("int_excl_max_bool", "{type: integer, maximum: 2, exclusiveMaximum: true}"),
            ("int_excl_max_num", "{type: integer, exclusiveMaximum: 2}"),
            ("int_nullable_false", "{type: integer, nullable: false, x-nullable: false}"),
        ]
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        for label, id_schema in int_ok:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + id_schema)
                if id_schema != "{type: integer}":
                    self.assertNotEqual(spec, CREATE_SPEC, label)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 0, (label, lines))
                self.assertEqual(lines, [], label)

        str_ok = [
            ("str_plain", "{type: string}"),
            ("str_uuid", "{type: string, format: uuid, description: Secret ID, example: sec-1, readOnly: true}"),
            ("str_len_0_64", "{type: string, minLength: 0, maxLength: 64}"),
            ("str_len_1_64", "{type: string, minLength: 1, maxLength: 64, nullable: false}"),
        ]
        self.requests = [{"method": "POST", "path": "/v2/secret", "creates": ["secret_create"], "body": ["name"], "reads": ["secret.id"]}]
        for label, id_schema in str_ok:
            with self.subTest(label=label):
                spec = (
                    "openapi: 3.0.0\n"
                    "paths:\n"
                    "  /v2/secret:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    f'        "200": {{content: {{application/json: {{schema: {{type: object, required: [secret], additionalProperties: true, properties: {{secret: {{properties: {{id: {id_schema}}}, required: [id]}}}}}}}}}}}}\n'
                )
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 0, (label, lines))
                self.assertEqual(lines, [], label)

        # Swagger 2.0 with $ref + grpc-gateway annotations + OpenAPI 3.0 single-item allOf $ref wrapper.
        ref_specs = [
            (
                "swagger2_refs_version",
                "/v2/version", "secret_add_version", ["version.id"],
                """swagger: "2.0"
paths:
  /v2/version:
    post:
      parameters:
        - in: body
          name: body
          schema: {type: object, properties: {name: {type: string}}}
      responses:
        "200":
          description: ok
          schema:
            $ref: "#/definitions/v2AddVersionResponse"
definitions:
  v2AddVersionResponse:
    type: object
    description: AddVersionResponse
    properties:
      secret:
        $ref: "#/definitions/v2Secret"
      version:
        type: object
        $ref: "#/definitions/v2Version"
        description: Created version
        readOnly: true
  v2Secret:
    type: object
    properties:
      id: {type: string}
      state: {type: string, enum: [ACTIVE, DELETED]}
  v2Version:
    type: object
    required: [id]
    properties:
      id:
        type: integer
        format: int64
        description: Version ID
""",
            ),
            (
                "openapi3_single_allof_ref_wrapper",
                "/v2/version", "secret_add_version", ["version.id"],
                """openapi: 3.0.0
paths:
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200":
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/AddVersionResponse"
components:
  schemas:
    AddVersionResponse:
      type: object
      properties:
        version:
          description: Created version
          allOf:
            - $ref: "#/components/schemas/Version"
    Version:
      type: object
      properties:
        id:
          description: Version ID
          allOf:
            - $ref: "#/components/schemas/VersionId"
    VersionId:
      type: integer
      format: int64
      minimum: 1
""",
            ),
        ]
        for label, path, tool, reads, spec in ref_specs:
            with self.subTest(label=label):
                with open(spec_path, "w") as f:
                    f.write(spec)
                self.requests = [{"method": "POST", "path": path, "creates": [tool], "body": ["name"], "reads": reads}]
                rc, lines = self.run_check()
                self.assertEqual(rc, 0, (label, lines))
                self.assertEqual(lines, [], label)

    def test_receipt_allowlist_fail_closed_rejections(self):
        # Every combinator (allOf/oneOf/anyOf/not/if-then-else), pattern, enum,
        # const, multipleOf, restrictive additionalProperties, maxProperties/minProperties,
        # unsupported keyword, invalid numeric/string bound, or unsafe $ref must fail
        # closed with rc=1 and create-answer-no-id.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        int_rejects = [
            ("allOf_two_branches", "{allOf: [{type: integer, minimum: 1, maximum: 10}, {type: integer, minimum: 1, maximum: 5}]}"),
            ("allOf_max_0_then_5", "{allOf: [{type: integer, maximum: 0}, {type: integer, maximum: 5}]}"),
            ("allOf_max_5_then_0", "{allOf: [{type: integer, maximum: 5}, {type: integer, maximum: 0}]}"),
            ("allOf_single_with_sibling_validator", "{type: integer, allOf: [{minimum: 1}]}"),
            ("allOf_nullable_outer", "{nullable: true, allOf: [{type: integer}]}"),
            ("allOf_nullable_inner", "{allOf: [{type: integer, nullable: true}]}"),
            ("oneOf_disjoint_pos", "{type: integer, oneOf: [{minimum: 1, maximum: 5}, {minimum: 10, maximum: 20}]}"),
            ("oneOf_overlap_0_5", "{type: integer, minimum: 0, maximum: 5, oneOf: [{minimum: 0}, {minimum: 1}]}"),
            ("anyOf_outer_enum_zero", "{enum: [0], anyOf: [{type: integer}, {type: integer, format: int64}]}"),
            ("anyOf_pos", "{type: integer, minimum: 1, anyOf: [{format: int32}, {format: int64}]}"),
            ("enum_zero", "{type: integer, enum: [0]}"),
            ("enum_pos", "{type: integer, enum: [1, 2]}"),
            ("const_zero", "{type: integer, const: 0}"),
            ("const_pos", "{type: integer, const: 1}"),
            ("multipleOf_2", "{type: integer, multipleOf: 2, minimum: 1, maximum: 4}"),
            ("multipleOf_10_max5", "{type: integer, multipleOf: 10, maximum: 5}"),
            ("exclusiveMinimum", "{type: integer, exclusiveMinimum: 0}"),
            ("not_positive", "{type: integer, not: {minimum: 1}}"),
            ("if_then_else", "{type: integer, if: {minimum: 1}, then: {maximum: 0}}"),
            ("x_nullable_true", "{type: integer, x-nullable: true}"),
            ("unknown_keyword", "{type: integer, unknownConstraint: 1}"),
            ("negative_minimum", "{type: integer, minimum: -1}"),
            ("min_gt_max", "{type: integer, minimum: 5, maximum: 3}"),
            ("fractional_empty_int_range", "{type: integer, minimum: 1.5, maximum: 1.8}"),
            ("excl_max_bool_1", "{type: integer, maximum: 1, exclusiveMaximum: true}"),
            ("excl_max_bool_no_max", "{type: integer, exclusiveMaximum: true}"),
            ("excl_max_num_1", "{type: integer, exclusiveMaximum: 1}"),
            ("int32_overflow_min", "{type: integer, format: int32, minimum: 3000000000}"),
            ("unknown_int_format", "{type: integer, format: uint64}"),
        ]
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        for label, id_schema in int_rejects:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + id_schema)
                if id_schema != "{type: integer}":
                    self.assertNotEqual(spec, CREATE_SPEC, label)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 1, (label, lines))
                self.assertEqual(len(lines), 1, (label, lines))
                self.assertIn("create-answer-no-id", lines[0])

        base_ver = "version: {type: object, properties: {id: {type: integer}}}"
        obj_rejects = [
            ("obj_addl_false", "version: {type: object, properties: {id: {type: integer}}, additionalProperties: false}"),
            ("obj_addl_schema", "version: {type: object, properties: {id: {type: integer}}, additionalProperties: {type: integer, minimum: 1}}"),
            ("obj_allOf_addl_zero", "version: {allOf: [{type: object, required: [id], properties: {id: {type: integer}}}, {type: object, additionalProperties: {type: integer, minimum: 0, maximum: 0}}]}"),
            ("obj_allOf_addl_false", "version: {allOf: [{type: object, required: [id], properties: {id: {type: integer}}}, {type: object, additionalProperties: false}]}"),
            ("obj_maxProperties_1_two_required", "version: {type: object, required: [id, other], maxProperties: 1, properties: {id: {type: integer}, other: {type: string}}}"),
            ("obj_minProperties_1", "version: {type: object, minProperties: 1, properties: {id: {type: integer}}}"),
            ("obj_patternProperties", 'version: {type: object, properties: {id: {type: integer}}, patternProperties: {"^id$": {type: integer, maximum: 0}}}'),
            ("obj_propertyNames", "version: {type: object, properties: {id: {type: integer}}, propertyNames: {maxLength: 1}}"),
            ("obj_unevaluatedProperties", "version: {type: object, properties: {id: {type: integer}}, unevaluatedProperties: false}"),
            ("obj_dependentSchemas", "version: {type: object, properties: {id: {type: integer}}, dependentSchemas: {id: {properties: {id: {maximum: 0}}}}}"),
            ("obj_dependentRequired", "version: {type: object, properties: {id: {type: integer}}, dependentRequired: {id: [other]}}"),
            ("obj_dependencies", "version: {type: object, properties: {id: {type: integer}}, dependencies: {id: [other]}}"),
            ("obj_not", "version: {type: object, properties: {id: {type: integer}}, not: {required: [id]}}"),
            ("obj_if_then", "version: {type: object, properties: {id: {type: integer}}, if: {required: [id]}, then: {properties: {id: {maximum: 0}}}}"),
            ("obj_oneOf", "version: {type: object, properties: {id: {type: integer, minimum: 1}}, oneOf: [{properties: {id: {maximum: 5}}}, {properties: {id: {minimum: 10}}}]}"),
            ("obj_unknown_keyword", "version: {type: object, properties: {id: {type: integer}}, customRestriction: true}"),
        ]
        for label, ver_schema in obj_rejects:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_ver, ver_schema)
                self.assertNotEqual(spec, CREATE_SPEC, label)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 1, (label, lines))
                self.assertEqual(len(lines), 1, (label, lines))
                self.assertIn("create-answer-no-id", lines[0])

        base_root = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}"
        root_rejects = [
            ("root_maxProperties_1_two_required", "{type: object, required: [secret, version], maxProperties: 1, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}"),
            ("root_addl_false", "{type: object, additionalProperties: false, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}"),
            ("root_allOf_addl_false", f"{{allOf: [{base_root}, {{type: object, properties: {{secret: {{type: object, properties: {{id: {{type: string}}}}}}}}, additionalProperties: false}}]}}"),
        ]
        for label, root_schema in root_rejects:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_root, root_schema)
                self.assertNotEqual(spec, CREATE_SPEC, label)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 1, (label, lines))
                self.assertEqual(len(lines), 1, (label, lines))
                self.assertIn("create-answer-no-id", lines[0])

        str_rejects = [
            ("str_pattern_empty", '{type: string, pattern: "^$"}'),
            ("str_pattern_alpha", '{type: string, pattern: "^[a-z]+$"}'),
            ("str_enum_empty", '{type: string, enum: [""]}'),
            ("str_const_empty", '{type: string, const: ""}'),
            ("str_maxLen_0", "{type: string, maxLength: 0}"),
            ("str_minLen_gt_maxLen", "{type: string, minLength: 5, maxLength: 3}"),
            ("str_minLen_neg", "{type: string, minLength: -1}"),
            ("str_allOf", "{allOf: [{type: string, minLength: 1}, {type: string, maxLength: 10}]}"),
            ("str_oneOf", "{type: string, oneOf: [{minLength: 1, maxLength: 5}, {minLength: 10, maxLength: 20}]}"),
            ("str_anyOf", '{enum: [""], anyOf: [{type: string}, {type: string, maxLength: 10}]}'),
        ]
        self.requests = [{"method": "POST", "path": "/v2/secret", "creates": ["secret_create"], "body": ["name"], "reads": ["secret.id"]}]
        for label, id_schema in str_rejects:
            with self.subTest(label=label):
                spec = (
                    "openapi: 3.0.0\n"
                    "paths:\n"
                    "  /v2/secret:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    f'        "200": {{content: {{application/json: {{schema: {{type: object, properties: {{secret: {{type: object, properties: {{id: {id_schema}}}}}}}}}}}}}}}\n'
                )
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 1, (label, lines))
                self.assertEqual(len(lines), 1, (label, lines))
                self.assertIn("create-answer-no-id", lines[0])

        # Unsafe $ref cases: cycle, missing target, constraining sibling beside $ref.
        ref_rejects = [
            (
                "ref_cycle",
                """openapi: 3.0.0
paths:
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {version: {$ref: "#/components/schemas/Cycle"}}}}}}
components:
  schemas:
    Cycle:
      $ref: "#/components/schemas/Cycle"
""",
            ),
            (
                "ref_sibling_maximum_zero",
                """openapi: 3.0.0
paths:
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {version: {type: object, properties: {id: {$ref: "#/components/schemas/PosInt", maximum: 0}}}}}}}}
components:
  schemas:
    PosInt:
      type: integer
      format: int64
""",
            ),
            (
                "ref_sibling_nullable_true",
                """openapi: 3.0.0
paths:
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200": {content: {application/json: {schema: {type: object, properties: {version: {$ref: "#/components/schemas/Version", nullable: true}}}}}}
components:
  schemas:
    Version:
      type: object
      properties:
        id: {type: integer}
""",
            ),
        ]
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        for label, spec in ref_rejects:
            with self.subTest(label=label):
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, 1, (label, lines))
                self.assertEqual(len(lines), 1, (label, lines))
                self.assertIn("create-answer-no-id", lines[0])

    def test_receipt_combinatorial_bomb_fails_closed_fast(self):
        # A 24-clause allOf of 2-branch oneOfs (2^24 combinations) must be
        # rejected in O(1) time and O(1) memory without expanding branches.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        clauses = ", ".join(
            f"{{oneOf: [{{type: integer, minimum: {k}}}, {{type: integer, minimum: {k + 1}}}]}}"
            for k in range(1, 25)
        )
        bomb_leaf = f"{{allOf: [{clauses}]}}"
        spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + bomb_leaf)
        self.assertNotEqual(spec, CREATE_SPEC)
        with open(spec_path, "w") as f:
            f.write(spec)
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        t0 = time.monotonic()
        rc, lines = self.run_check()
        elapsed = time.monotonic() - t0
        self.assertEqual(rc, 1, lines)
        self.assertEqual(len(lines), 1, lines)
        self.assertIn("create-answer-no-id", lines[0])
        self.assertLess(elapsed, 1.0, f"combinatorial bomb took {elapsed:.3f}s")

    def test_receipt_required_sibling_properties_allowlist(self):
        # Every required sibling property on both root and intermediate
        # receipt objects must satisfy the fail-closed allowlist for both
        # POST /v2/version and POST /v2/secret.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        sibling_cases = [
            ("str_min_gt_max", "{type: string, minLength: 3, maxLength: 1}", 1),
            ("not_empty", "{not: {}}", 1),
            ("oneOf_identical", "{oneOf: [{type: string}, {type: string}]}", 1),
            ("false_schema", "false", 1),
            ("int_min_gt_max", "{type: integer, minimum: 5, maximum: 3}", 1),
            ("int_excl_max_empty", "{type: integer, minimum: 1, maximum: 1, exclusiveMaximum: true}", 1),
            ("int_excl_both_empty", "{type: integer, exclusiveMinimum: 1, exclusiveMaximum: 2}", 1),
            ("num_excl_min_empty", "{type: number, minimum: 2, maximum: 2, exclusiveMinimum: true}", 1),
            ("arr_min_gt_max", "{type: array, minItems: 3, maxItems: 1}", 1),
            ("obj_min_gt_max", "{type: object, minProperties: 3, maxProperties: 1}", 1),
            ("empty_enum", "{type: string, enum: []}", 1),
            ("enum_contradicts_minLen", '{type: string, minLength: 5, enum: ["ab"]}', 1),
            ("obj_patternProperties", '{type: object, patternProperties: {"^a": {type: string}}}', 1),
            ("if_then", "{if: {type: string}, then: {minLength: 1}}", 1),
            ("nested_req_unsatisfiable", "{type: object, required: [inner], properties: {inner: {type: string, minLength: 3, maxLength: 1}}}", 1),
            ("req_missing_addl_false", "{type: object, required: [missing], properties: {}, additionalProperties: false}", 1),
            ("ok_plain_string", "{type: string}", 0),
            ("ok_enum_string", '{type: string, minLength: 1, maxLength: 10, enum: ["active", "draft"]}', 0),
            ("ok_int_bounds", "{type: integer, minimum: 1, maximum: 10}", 0),
            ("ok_array_bounds", "{type: array, minItems: 0, maxItems: 5, items: {type: string}}", 0),
            ("ok_nested_obj", "{type: object, minProperties: 1, maxProperties: 3, required: [k], properties: {k: {type: string}}}", 0),
            ("ok_string_map", "{type: object, additionalProperties: {type: string}}", 0),
        ]
        endpoints = [
            ("/v2/version", "secret_add_version", "version", "{type: integer}"),
            ("/v2/secret", "secret_create", "secret", "{type: string}"),
        ]
        for path, tool, obj_name, id_type in endpoints:
            self.requests = [{"method": "POST", "path": path, "creates": [tool], "body": ["name"], "reads": [f"{obj_name}.id"]}]
            for where in ("intermediate", "root"):
                for label, kind_schema, want_rc in sibling_cases:
                    with self.subTest(path=path, where=where, label=label):
                        if where == "intermediate":
                            resp_schema = (
                                f"{{type: object, properties: {{{obj_name}: "
                                f"{{type: object, required: [id, kind], properties: {{id: {id_type}, kind: {kind_schema}}}}}}}}}"
                            )
                        else:
                            resp_schema = (
                                f"{{type: object, required: [{obj_name}, kind], properties: "
                                f"{{{obj_name}: {{type: object, properties: {{id: {id_type}}}}}, kind: {kind_schema}}}}}"
                            )
                        spec = (
                            "openapi: 3.0.0\n"
                            "paths:\n"
                            f"  {path}:\n"
                            "    post:\n"
                            "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                            "      responses:\n"
                            f'        "200": {{content: {{application/json: {{schema: {resp_schema}}}}}}}\n'
                        )
                        with open(spec_path, "w") as f:
                            f.write(spec)
                        rc, lines = self.run_check()
                        self.assertEqual(rc, want_rc, (path, where, label, lines))
                        if want_rc == 0:
                            self.assertEqual(lines, [], (path, where, label))
                        else:
                            self.assertEqual(len(lines), 1, (path, where, label, lines))
                            self.assertIn("create-answer-no-id", lines[0])

        # Cyclic required sibling via $ref must fail closed.
        cyclic_spec = """openapi: 3.0.0
paths:
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  version:
                    type: object
                    required: [id, self]
                    properties:
                      id: {type: integer}
                      self: {$ref: "#/components/schemas/Loop"}
components:
  schemas:
    Loop:
      type: object
      required: [next]
      properties:
        next: {$ref: "#/components/schemas/Loop"}
"""
        with open(spec_path, "w") as f:
            f.write(cyclic_spec)
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        self.assertEqual(len(lines), 1, lines)
        self.assertIn("create-answer-no-id", lines[0])

    def test_receipt_repeated_local_ref_dag_bounded(self):
        # Repeated local $ref DAGs of depth >= 16 (and beyond depth limit)
        # must run in bounded O(spec size) resolve() calls, evaluate receipts on
        # the raw schema before full Spec.resolve(), and report exact diagnostics.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]

        def build_oneof_dag(depth):
            lines = [
                "openapi: 3.0.0",
                "paths:",
                "  /v2/version:",
                "    post:",
                "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}",
                "      responses:",
                '        "200": {content: {application/json: {schema: {type: object, properties: {version: {type: object, properties: {id: {$ref: "#/components/schemas/N0"}}}}}}}}',
                "components:",
                "  schemas:",
            ]
            for i in range(depth):
                lines.append(f"    N{i}:")
                lines.append(f'      oneOf: [{{$ref: "#/components/schemas/N{i + 1}"}}, {{$ref: "#/components/schemas/N{i + 1}"}}]')
            lines.append(f"    N{depth}: {{type: integer}}")
            return "\n".join(lines) + "\n"

        def build_sibling_dag(depth, leaf_schema):
            lines = [
                "openapi: 3.0.0",
                "paths:",
                "  /v2/version:",
                "    post:",
                "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}",
                "      responses:",
                '        "200": {content: {application/json: {schema: {type: object, properties: {version: {type: object, required: [id, meta], properties: {id: {type: integer}, meta: {$ref: "#/components/schemas/N0"}}}}}}}}',
                "components:",
                "  schemas:",
            ]
            for i in range(depth):
                lines.append(f"    N{i}:")
                lines.append("      type: object")
                lines.append("      required: [a, b]")
                lines.append("      properties:")
                lines.append(f'        a: {{$ref: "#/components/schemas/N{i + 1}"}}')
                lines.append(f'        b: {{$ref: "#/components/schemas/N{i + 1}"}}')
            lines.append(f"    N{depth}: {leaf_schema}")
            return "\n".join(lines) + "\n"

        cases = [
            ("oneof_dag_depth_16", build_oneof_dag(16), 1),
            ("oneof_dag_depth_24", build_oneof_dag(24), 1),
            ("sibling_dag_depth_16_valid", build_sibling_dag(16, "{type: string}"), 0),
            ("sibling_dag_depth_16_unsatisfiable", build_sibling_dag(16, "{type: string, minLength: 3, maxLength: 1}"), 1),
            ("sibling_dag_depth_24_over_depth", build_sibling_dag(24, "{type: string}"), 1),
        ]
        orig_resolve = check.Spec.resolve
        orig_receipt = check.receipt_matches
        orig_unwrap = check._unwrap_receipt_schema
        for label, spec_text, want_rc in cases:
            with self.subTest(label=label):
                with open(spec_path, "w") as f:
                    f.write(spec_text)
                resolve_calls = 0
                unwrap_calls = 0
                events = []

                def counted_resolve(spec_self, *args, **kwargs):
                    nonlocal resolve_calls
                    resolve_calls += 1
                    node = args[0] if args else kwargs.get("node")
                    if isinstance(node, dict) and "responses" in node:
                        events.append("resolve_op")
                    return orig_resolve(spec_self, *args, **kwargs)

                def traced_receipt(*args, **kwargs):
                    events.append("receipt_matches")
                    return orig_receipt(*args, **kwargs)

                def counted_unwrap(*args, **kwargs):
                    nonlocal unwrap_calls
                    unwrap_calls += 1
                    return orig_unwrap(*args, **kwargs)

                check.Spec.resolve = counted_resolve
                check.receipt_matches = traced_receipt
                check._unwrap_receipt_schema = counted_unwrap
                try:
                    t0 = time.monotonic()
                    rc, lines = self.run_check()
                    elapsed = time.monotonic() - t0
                finally:
                    check.Spec.resolve = orig_resolve
                    check.receipt_matches = orig_receipt
                    check._unwrap_receipt_schema = orig_unwrap

                self.assertEqual(rc, want_rc, (label, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], label)
                else:
                    self.assertEqual(len(lines), 1, (label, lines))
                    self.assertIn("create-answer-no-id", lines[0])

                # Verify receipt_matches runs before Spec.resolve expands the operation.
                self.assertIn("receipt_matches", events, label)
                if "resolve_op" in events:
                    self.assertLess(events.index("receipt_matches"), events.index("resolve_op"), (label, events))
                # Depth 16..24 binary DAG without memoization would exceed 2^16 = 65536 calls;
                # with memoization + budget it must stay tightly bounded.
                self.assertLess(resolve_calls, 500, (label, resolve_calls))
                self.assertLess(unwrap_calls, 200, (label, unwrap_calls))
                self.assertLess(elapsed, 1.0, (label, elapsed))

    def test_receipt_malformed_schema_types_fail_closed_without_traceback(self):
        # Non-string format (list) and boolean subschemas in allOf (on
        # intermediate or root object) must produce create-answer-no-id without
        # TypeError/AttributeError and without aborting remaining requests.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        cases = [
            (
                "format_as_list",
                '        "200": {content: {application/json: {schema: {type: object, properties: {version: {type: object, properties: {id: {type: integer, format: ["int64"]}}}}}}}}',
            ),
            (
                "intermediate_allof_true",
                '        "200": {content: {application/json: {schema: {type: object, properties: {version: {allOf: [true]}}}}}}',
            ),
            (
                "intermediate_allof_false",
                '        "200": {content: {application/json: {schema: {type: object, properties: {version: {allOf: [false]}}}}}}',
            ),
            (
                "root_allof_true",
                '        "200": {content: {application/json: {schema: {allOf: [true]}}}}',
            ),
            (
                "root_allof_false",
                '        "200": {content: {application/json: {schema: {allOf: [false]}}}}',
            ),
        ]
        for label, version_resp in cases:
            with self.subTest(label=label):
                spec = (
                    "openapi: 3.0.0\n"
                    "paths:\n"
                    "  /v2/version:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    f"{version_resp}\n"
                    "  /v1/named:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    '        "200": {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n'
                    "  /v2/secret:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string}}}}}}}}\n'
                )
                with open(spec_path, "w") as f:
                    f.write(spec)
                self.requests = [
                    {"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]},
                    {"method": "POST", "path": "/v1/named", "creates": ["thing_create"], "body": ["name"]},
                    {"method": "POST", "path": "/v2/secret", "creates": ["secret_create"], "body": ["name"], "reads": ["secret.id"]},
                ]
                cp = os.path.join(self.dir, "contract.json")
                with open(cp, "w") as f:
                    json.dump({"services": [{"name": "svc", "spec": "svc/api.yaml", "requests": self.requests}]}, f)
                argv = ["api-contract-check.py", "--specs", os.path.join(self.dir, "specs"), "--contract", cp,
                        "--root", self.dir, "--fields", os.path.join(self.dir, "no-fields.json"),
                        "--states", os.path.join(self.dir, "no-states.json")]
                out, err = io.StringIO(), io.StringIO()
                old = sys.argv
                sys.argv = argv
                try:
                    with redirect_stdout(out), redirect_stderr(err):
                        rc = check.main()
                finally:
                    sys.argv = old
                self.assertNotIn("Traceback", out.getvalue() + err.getvalue(), (label, err.getvalue()))
                lines = [l for l in out.getvalue().splitlines() if "create-answer-no-id" in l]
                self.assertEqual(rc, 1, (label, lines))
                text = "\n".join(lines)
                self.assertIn("/v2/version", text, (label, lines))
                self.assertIn("/v1/named", text, (label, lines))
                self.assertNotIn("/v2/secret", text, (label, lines))
                self.assertEqual(len(lines), 2, (label, lines))

        # Non-string format on POST /v2/secret must also fail closed without TypeError.
        spec_secret_fmt = (
            "openapi: 3.0.0\n"
            "paths:\n"
            "  /v2/secret:\n"
            "    post:\n"
            "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
            "      responses:\n"
            '        "200": {content: {application/json: {schema: {type: object, properties: {secret: {type: object, properties: {id: {type: string, format: ["uuid"]}}}}}}}}\n'
        )
        with open(spec_path, "w") as f:
            f.write(spec_secret_fmt)
        self.requests = [{"method": "POST", "path": "/v2/secret", "creates": ["secret_create"], "body": ["name"], "reads": ["secret.id"]}]
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        self.assertEqual(len(lines), 1, lines)
        self.assertIn("create-answer-no-id", lines[0])

    def test_receipt_write_only_rejected_on_read_path(self):
        # writeOnly: true on any node along the mandatory receipt read
        # path must be rejected (rc=1, create-answer-no-id), while writeOnly:
        # false and readOnly: true remain accepted (rc=0).
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        cases = [
            (
                "version_obj_writeOnly_true",
                "/v2/version", "secret_add_version", ["version.id"],
                "{type: object, properties: {version: {type: object, writeOnly: true, properties: {id: {type: integer}}}}}",
                1,
            ),
            (
                "version_id_writeOnly_true",
                "/v2/version", "secret_add_version", ["version.id"],
                "{type: object, properties: {version: {type: object, properties: {id: {type: integer, writeOnly: true}}}}}",
                1,
            ),
            (
                "version_root_writeOnly_true",
                "/v2/version", "secret_add_version", ["version.id"],
                "{type: object, writeOnly: true, properties: {version: {type: object, properties: {id: {type: integer}}}}}",
                1,
            ),
            (
                "secret_obj_writeOnly_true",
                "/v2/secret", "secret_create", ["secret.id"],
                "{type: object, properties: {secret: {type: object, writeOnly: true, properties: {id: {type: string}}}}}",
                1,
            ),
            (
                "secret_id_writeOnly_true",
                "/v2/secret", "secret_create", ["secret.id"],
                "{type: object, properties: {secret: {type: object, properties: {id: {type: string, writeOnly: true}}}}}",
                1,
            ),
            (
                "secret_root_writeOnly_true",
                "/v2/secret", "secret_create", ["secret.id"],
                "{type: object, writeOnly: true, properties: {secret: {type: object, properties: {id: {type: string}}}}}",
                1,
            ),
            (
                "version_writeOnly_false_readOnly_true",
                "/v2/version", "secret_add_version", ["version.id"],
                "{type: object, writeOnly: false, readOnly: true, properties: {version: {type: object, writeOnly: false, readOnly: true, properties: {id: {type: integer, writeOnly: false, readOnly: true}}}}}",
                0,
            ),
            (
                "secret_writeOnly_false_readOnly_true",
                "/v2/secret", "secret_create", ["secret.id"],
                "{type: object, writeOnly: false, readOnly: true, properties: {secret: {type: object, writeOnly: false, readOnly: true, properties: {id: {type: string, writeOnly: false, readOnly: true}}}}}",
                0,
            ),
        ]
        for label, path, tool, reads, resp_schema, want_rc in cases:
            with self.subTest(label=label):
                spec = (
                    "openapi: 3.0.0\n"
                    "paths:\n"
                    f"  {path}:\n"
                    "    post:\n"
                    "      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}\n"
                    "      responses:\n"
                    f'        "200": {{content: {{application/json: {{schema: {resp_schema}}}}}}}\n'
                )
                with open(spec_path, "w") as f:
                    f.write(spec)
                self.requests = [{"method": "POST", "path": path, "creates": [tool], "body": ["name"], "reads": reads}]
                rc, lines = self.run_check()
                self.assertEqual(rc, want_rc, (label, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], label)
                else:
                    self.assertEqual(len(lines), 1, (label, lines))
                    self.assertIn("create-answer-no-id", lines[0])

        # writeOnly: true on a $ref wrapper along the read path must also fail closed.
        ref_writeonly_spec = """openapi: 3.0.0
paths:
  /v2/version:
    post:
      requestBody: {content: {application/json: {schema: {type: object, properties: {name: {type: string}}}}}}
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  version:
                    $ref: "#/components/schemas/Version"
                    writeOnly: true
components:
  schemas:
    Version:
      type: object
      properties:
        id: {type: integer}
"""
        with open(spec_path, "w") as f:
            f.write(ref_writeonly_spec)
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        self.assertEqual(len(lines), 1, lines)
        self.assertIn("create-answer-no-id", lines[0])


CONSOLE_SPEC = """
openapi: 3.0.0
paths:
  /api/v1/vms/{vm_id}:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  id: {type: string}
                  name: {type: string}
                  is_serial_ready: {type: boolean}
                  vnc_url: {type: string}
                  remote_console_url: {type: string}
  /api/v1/vms:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  items:
                    type: array
                    items:
                      type: object
                      properties:
                        id: {type: string}
                        vnc_url: {type: string}
  /v1/console-logs:
    get:
      responses:
        "200":
          content:
            application/json:
              schema:
                type: object
                properties:
                  console_text: {type: string}
"""


class ConsoleFields(unittest.TestCase):
    """console-field-*: the console fields of the answers of the VM paths of
    Compute are the list of provision (brief vm-console.md §5; «Риск»,
    conclusion 244)."""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.dir, "specs", "compute"))
        os.makedirs(os.path.join(self.dir, "internal", "provision"))
        self.spec = CONSOLE_SPEC
        self.declare("console.go", ["vnc_url", "remote_console_url"])
        # Another path of Compute: a console-like name there is not a VM's.
        self.requests = [{"method": "GET", "path": "/api/v1/vms/{vm_id}", "reads": ["id", "name"]},
                         {"method": "GET", "path": "/api/v1/vms", "reads": ["items[].id"]},
                         {"method": "GET", "path": "/v1/console-logs"}]

    def tearDown(self):
        shutil.rmtree(self.dir)

    def declare(self, name, fields):
        with open(os.path.join(self.dir, "internal", "provision", name), "w") as f:
            f.write("package provision\n\n// consoleFields …\nvar consoleFields = []string{" +
                    ", ".join('"%s"' % x for x in fields) + "}\n")

    def run_check(self, *extra, fields="no-fields.json"):
        with open(os.path.join(self.dir, "specs", "compute", "api.yaml"), "w") as f:
            f.write(self.spec)
        cp = os.path.join(self.dir, "contract.json")
        with open(cp, "w") as f:
            json.dump({"services": [{"name": "compute", "spec": "compute/api.yaml", "requests": self.requests}]}, f)
        argv = ["api-contract-check.py", "--specs", os.path.join(self.dir, "specs"), "--contract", cp, "--root", self.dir,
                "--fields", os.path.join(self.dir, fields), "--states", os.path.join(self.dir, "no-states.json"), *extra]
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = argv
        try:
            with redirect_stdout(out), redirect_stderr(err):
                rc = check.main()
        finally:
            sys.argv = old
        return rc, [l for l in out.getvalue().splitlines() if "console-field" in l]

    def test_declared_as_the_spec(self):
        rc, lines = self.run_check()
        self.assertEqual(lines, [])
        self.assertEqual(rc, 0)

    def test_new_console_field(self):
        self.spec = self.spec.replace("                  remote_console_url: {type: string}",
                                      "                  remote_console_url: {type: string}\n                  spice_ws: {type: string}")
        self.spec = self.spec.replace("                        vnc_url: {type: string}",
                                      "                        vnc_url: {type: string}\n                        remote_console_ws: {type: string}")
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        text = "\n".join(lines)
        self.assertIn("console-field-undeclared:spice_ws", text)
        self.assertIn("console-field-undeclared:items[].remote_console_ws", text)
        self.assertNotIn("console_text", text)
        self.assertEqual(len(lines), 2, text)

    def test_name_gone_from_the_spec(self):
        self.declare("console.go", ["vnc_url", "remote_console_url", "vnc_ws"])
        rc, lines = self.run_check()
        self.assertEqual(rc, 1, lines)
        self.assertEqual(len(lines), 1, lines)
        self.assertIn("console-field-gone:vnc_ws", lines[0])

    def test_list_not_declared_once(self):
        for files in (["console_test.go"], ["console.go", "types.go"]):
            shutil.rmtree(os.path.join(self.dir, "internal", "provision"))
            os.makedirs(os.path.join(self.dir, "internal", "provision"))
            for name in files:
                self.declare(name, ["vnc_url", "remote_console_url"])
            rc, lines = self.run_check()
            self.assertEqual(rc, 1, files)
            self.assertTrue(any("console-fields-missing" in l for l in lines), (files, lines))

    def test_baseline_keeps_no_console_field(self):
        # The baseline without the console fields: they are not new (the
        # list declares them), and an update does not write them (#1860).
        fp = os.path.join(self.dir, "fields.json")
        with open(fp, "w") as f:
            json.dump({"requests": {"compute GET /api/v1/vms/{vm_id}": ["id", "is_serial_ready", "name"],
                                    "compute GET /api/v1/vms": ["items[].id"],
                                    "compute GET /v1/console-logs": ["console_text"]}}, f)
        rc, _ = self.run_check(fields="fields.json")
        self.assertEqual(rc, 0)
        self.run_check("--update-fields", fields="fields.json")
        with open(fp) as f:
            text = f.read()
        for name in ("vnc_url", "remote_console_url"):
            self.assertNotIn(name, text)
        self.assertIn("is_serial_ready", text)
        self.assertIn("console_text", text)

    def test_no_vm_path_asks_nothing(self):
        shutil.rmtree(os.path.join(self.dir, "internal", "provision"))
        self.requests = [{"method": "GET", "path": "/v1/console-logs"}]
        rc, lines = self.run_check()
        self.assertEqual((rc, lines), (0, []))


class SchemaBudgetExhaustion(unittest.TestCase):
    """NO_SILENT_SKIP when Spec.resolve() or schema_fields() exhausts its node
    budget: report an explicit schema-budget-exceeded error (rc=1), do not mark
    unchecked fields as field-gone, refuse to overwrite the baseline on
    --update-fields, and keep checking subsequent independent operations."""

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        os.makedirs(os.path.join(self.dir, "specs", "svc"))

    def tearDown(self):
        shutil.rmtree(self.dir)

    def _run(self, spec_doc, requests, baseline_bytes, *extra):
        sp = os.path.join(self.dir, "specs", "svc", "api.yaml")
        cp = os.path.join(self.dir, "contract.json")
        fp = os.path.join(self.dir, "fields.json")
        with open(sp, "w", encoding="utf-8") as f:
            json.dump(spec_doc, f)
        with open(cp, "w", encoding="utf-8") as f:
            json.dump({"services": [{"name": "svc", "spec": "svc/api.yaml", "requests": requests}]}, f)
        with open(fp, "wb") as f:
            f.write(baseline_bytes)
        argv = [
            "api-contract-check.py",
            "--specs", os.path.join(self.dir, "specs"),
            "--contract", cp,
            "--root", self.dir,
            "--fields", fp,
            "--states", os.path.join(self.dir, "no-states.json"),
            *extra,
        ]
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = argv
        try:
            with redirect_stdout(out), redirect_stderr(err):
                rc = check.main()
        finally:
            sys.argv = old
        with open(fp, "rb") as f:
            after_bytes = f.read()
        return rc, out.getvalue(), err.getvalue(), after_bytes

    def test_normal_schema_passes(self):
        spec_doc = {
            "openapi": "3.0.0",
            "paths": {
                "/v1/normal": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {
                                                "id": {"type": "string"},
                                                "name": {"type": "string"},
                                            },
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
                "/v1/other": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {
                                                "id": {"type": "string"},
                                            },
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
            },
        }
        requests = [
            {"method": "GET", "path": "/v1/normal", "reads": ["id", "name"]},
            {"method": "GET", "path": "/v1/other", "reads": ["id"]},
        ]
        baseline_bytes = json.dumps({
            "requests": {
                "svc GET /v1/normal": ["id", "name"],
                "svc GET /v1/other": ["id"],
            }
        }).encode("utf-8")
        rc, out, _, _ = self._run(spec_doc, requests, baseline_bytes)
        self.assertEqual(rc, 0, out)
        self.assertNotIn("schema-budget-exceeded", out)
        self.assertNotIn("[error", out)

        rc_upd, out_upd, _, written = self._run(spec_doc, requests, baseline_bytes, "--update-fields")
        self.assertEqual(rc_upd, 0, out_upd)
        self.assertEqual(
            json.loads(written.decode("utf-8"))["requests"],
            {"svc GET /v1/normal": ["id", "name"], "svc GET /v1/other": ["id"]},
        )

    def test_resolve_budget_exceeded_flat_schema(self):
        # 5100 flat string properties exceed _MAX_RESOLVE_NODES (10000) in
        # Spec.resolve() because each property dict + type string consumes >2 nodes.
        flat_names = [f"f_{i:04d}" for i in range(5100)]
        flat_props = {name: {"type": "string"} for name in flat_names}
        spec_doc = {
            "openapi": "3.0.0",
            "paths": {
                "/v1/big-flat": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {"type": "object", "properties": flat_props}
                                    }
                                }
                            }
                        }
                    }
                },
                "/v1/after": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {
                                                "id": {"type": "string"},
                                                "added": {"type": "string"},
                                            },
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
                "/v1/clean": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {"id": {"type": "string"}},
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
            },
        }
        requests = [
            {"method": "GET", "path": "/v1/big-flat", "reads": ["f_0000", "f_5099"]},
            {"method": "GET", "path": "/v1/after", "reads": ["id"]},
            {"method": "GET", "path": "/v1/clean", "reads": ["id"]},
        ]
        baseline_bytes = (json.dumps({
            "_comment": "preserve-exact-bytes",
            "requests": {
                "svc GET /v1/big-flat": flat_names,
                "svc GET /v1/after": ["id"],
                "svc GET /v1/clean": ["id"],
            },
        }, indent=2) + "\n").encode("utf-8")

        rc, out, _, _ = self._run(spec_doc, requests, baseline_bytes)
        self.assertEqual(rc, 1, out)
        big_lines = [l for l in out.splitlines() if "/v1/big-flat" in l]
        self.assertTrue(any("[error" in l and "schema-budget-exceeded" in l and "resolve" in l for l in big_lines), big_lines)
        self.assertFalse(any("field-gone" in l for l in big_lines), big_lines)
        self.assertFalse(any("read-unknown" in l for l in big_lines), big_lines)
        self.assertFalse(any("[ok" in l for l in big_lines), big_lines)
        # Subsequent independent operations are still checked.
        after_lines = [l for l in out.splitlines() if "/v1/after" in l]
        self.assertTrue(any("field-new:added" in l for l in after_lines), after_lines)
        clean_lines = [l for l in out.splitlines() if "/v1/clean" in l]
        self.assertTrue(clean_lines, out)
        self.assertFalse(any("[error" in l or "field-" in l or "schema-budget-exceeded" in l for l in clean_lines), clean_lines)

        # Even if accepted tries to suppress schema-budget-exceeded, it must stay an error.
        accepted_requests = [dict(r) for r in requests]
        accepted_requests[0]["accepted"] = {"schema-budget-exceeded": "cannot hide incomplete check"}
        rc_acc, out_acc, _, _ = self._run(spec_doc, accepted_requests, baseline_bytes)
        self.assertEqual(rc_acc, 1, out_acc)
        self.assertTrue(
            any("/v1/big-flat" in l and "[error" in l and "schema-budget-exceeded" in l for l in out_acc.splitlines()),
            out_acc,
        )

        # --update-fields must NOT overwrite the baseline and must return rc=1.
        rc_upd, out_upd, err_upd, after_bytes = self._run(spec_doc, requests, baseline_bytes, "--update-fields")
        self.assertEqual(rc_upd, 1, out_upd)
        self.assertEqual(after_bytes, baseline_bytes)
        self.assertIn("schema-budget-exceeded", out_upd)
        self.assertIn("эталон полей не обновлён", err_upd)

    def test_schema_fields_budget_exceeded_reused_objects(self):
        # 101 properties referencing a single 100-field component schema stay well
        # under Spec.resolve()'s node budget thanks to _ref_cache, while expanding
        # 101 * 100 + 101 = 10201 paths exceeds _MAX_SCHEMA_FIELDS_NODES (10000).
        leaf_names = [f"p_{j:02d}" for j in range(100)]
        block_props = {p: {"type": "string"} for p in leaf_names}
        reused_props = {f"b_{i:03d}": {"$ref": "#/components/schemas/Block"} for i in range(101)}
        reused_props["extra_new"] = {"type": "string"}
        known_reused = []
        for i in range(101):
            known_reused.append(f"b_{i:03d}")
            for p in leaf_names:
                known_reused.append(f"b_{i:03d}.{p}")
        spec_doc = {
            "openapi": "3.0.0",
            "paths": {
                "/v1/big-reused": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {"type": "object", "properties": reused_props}
                                    }
                                }
                            }
                        }
                    }
                },
                "/v1/after": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {
                                                "id": {"type": "string"},
                                                "added": {"type": "string"},
                                            },
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
                "/v1/clean": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {"id": {"type": "string"}},
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
            },
            "components": {
                "schemas": {
                    "Block": {"type": "object", "properties": block_props},
                }
            },
        }
        requests = [
            {"method": "GET", "path": "/v1/big-reused", "reads": ["b_000.p_00"]},
            {"method": "GET", "path": "/v1/after", "reads": ["id"]},
            {"method": "GET", "path": "/v1/clean", "reads": ["id"]},
        ]
        baseline_bytes = (json.dumps({
            "_comment": "preserve-exact-bytes",
            "requests": {
                "svc GET /v1/big-reused": sorted(known_reused),
                "svc GET /v1/after": ["id"],
                "svc GET /v1/clean": ["id"],
            },
        }, indent=2) + "\n").encode("utf-8")

        rc, out, _, _ = self._run(spec_doc, requests, baseline_bytes)
        self.assertEqual(rc, 1, out)
        big_lines = [l for l in out.splitlines() if "/v1/big-reused" in l]
        self.assertTrue(
            any("[error" in l and "schema-budget-exceeded" in l and "schema_fields" in l and "resolve" not in l for l in big_lines),
            big_lines,
        )
        self.assertFalse(any("field-gone" in l for l in big_lines), big_lines)
        self.assertFalse(any("[ok" in l for l in big_lines), big_lines)
        # Subsequent independent operations are still checked.
        after_lines = [l for l in out.splitlines() if "/v1/after" in l]
        self.assertTrue(any("field-new:added" in l for l in after_lines), after_lines)
        clean_lines = [l for l in out.splitlines() if "/v1/clean" in l]
        self.assertTrue(clean_lines, out)
        self.assertFalse(any("[error" in l or "field-" in l or "schema-budget-exceeded" in l for l in clean_lines), clean_lines)

        # --update-fields must NOT overwrite the baseline and must return rc=1.
        rc_upd, out_upd, err_upd, after_bytes = self._run(spec_doc, requests, baseline_bytes, "--update-fields")
        self.assertEqual(rc_upd, 1, out_upd)
        self.assertEqual(after_bytes, baseline_bytes)
        self.assertIn("schema-budget-exceeded", out_upd)
        self.assertIn("эталон полей не обновлён", err_upd)

    def test_post_request_body_budget_exceeded_preserves_baseline(self):
        # Both resolve and schema_fields budget exhaustion on POST requestBody
        # must fail with schema-budget-exceeded, avoid field-gone, preserve
        # fields.json byte-for-byte on --update-fields, and keep checking later ops.
        flat_names = [f"f_{i:04d}" for i in range(5100)]
        flat_props = {name: {"type": "string"} for name in flat_names}
        leaf_names = [f"p_{j:02d}" for j in range(100)]
        block_props = {p: {"type": "string"} for p in leaf_names}
        reused_props = {f"b_{i:03d}": {"$ref": "#/components/schemas/Block"} for i in range(101)}
        known_reused = []
        for i in range(101):
            known_reused.append(f"b_{i:03d}")
            for p in leaf_names:
                known_reused.append(f"b_{i:03d}.{p}")

        for label, body_props, known_paths, want_reason in (
            ("post_resolve", flat_props, flat_names, "resolve"),
            ("post_schema_fields", reused_props, sorted(known_reused), "schema_fields"),
        ):
            with self.subTest(label=label):
                spec_doc = {
                    "openapi": "3.0.0",
                    "paths": {
                        "/v1/big-post": {
                            "post": {
                                "requestBody": {
                                    "content": {
                                        "application/json": {
                                            "schema": {"type": "object", "properties": body_props}
                                        }
                                    }
                                },
                                "responses": {"200": {"description": "ok"}},
                            }
                        },
                        "/v1/after": {
                            "get": {
                                "responses": {
                                    "200": {
                                        "content": {
                                            "application/json": {
                                                "schema": {
                                                    "type": "object",
                                                    "properties": {
                                                        "id": {"type": "string"},
                                                        "added": {"type": "string"},
                                                    },
                                                }
                                            }
                                        }
                                    }
                                }
                            }
                        },
                    },
                    "components": {"schemas": {"Block": {"type": "object", "properties": block_props}}},
                }
                requests = [
                    {"method": "POST", "path": "/v1/big-post", "body": [known_paths[0]]},
                    {"method": "GET", "path": "/v1/after", "reads": ["id"]},
                ]
                baseline_bytes = (json.dumps({
                    "requests": {
                        "svc POST /v1/big-post": known_paths,
                        "svc GET /v1/after": ["id"],
                    }
                }) + "\n").encode("utf-8")

                rc, out, _, _ = self._run(spec_doc, requests, baseline_bytes)
                self.assertEqual(rc, 1, (label, out))
                post_lines = [l for l in out.splitlines() if "/v1/big-post" in l]
                self.assertTrue(
                    any("[error" in l and "schema-budget-exceeded" in l and want_reason in l for l in post_lines),
                    (label, post_lines),
                )
                self.assertFalse(any("field-gone" in l for l in post_lines), (label, post_lines))
                after_lines = [l for l in out.splitlines() if "/v1/after" in l]
                self.assertTrue(any("field-new:added" in l for l in after_lines), (label, after_lines))

                rc_upd, out_upd, _, after_bytes = self._run(spec_doc, requests, baseline_bytes, "--update-fields")
                self.assertEqual(rc_upd, 1, (label, out_upd))
                self.assertEqual(after_bytes, baseline_bytes, label)
                self.assertIn("schema-budget-exceeded", out_upd, label)

    def _run_with_states(self, spec_doc, requests, fields_bytes, states_bytes, *extra):
        sp = os.path.join(self.dir, "specs", "svc", "api.yaml")
        cp = os.path.join(self.dir, "contract.json")
        fp = os.path.join(self.dir, "fields.json")
        stp = os.path.join(self.dir, "states.json")
        with open(sp, "w", encoding="utf-8") as f:
            json.dump(spec_doc, f)
        with open(cp, "w", encoding="utf-8") as f:
            json.dump({"services": [{"name": "svc", "spec": "svc/api.yaml", "requests": requests}]}, f)
        with open(fp, "wb") as f:
            f.write(fields_bytes)
        with open(stp, "wb") as f:
            f.write(states_bytes)
        argv = [
            "api-contract-check.py",
            "--specs", os.path.join(self.dir, "specs"),
            "--contract", cp,
            "--root", self.dir,
            "--fields", fp,
            "--states", stp,
            *extra,
        ]
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = argv
        try:
            with redirect_stdout(out), redirect_stderr(err):
                rc = check.main()
        finally:
            sys.argv = old
        with open(fp, "rb") as f:
            after_fields = f.read()
        with open(stp, "rb") as f:
            after_states = f.read()
        return rc, out.getvalue(), err.getvalue(), after_fields, after_states

    def test_states_resolve_budget_exceeded_preserves_fields_baseline(self):
        # Two normal GET operations (the second adds a new field `added`) plus a
        # standalone Status enum with 10001 values that exhausts Spec.resolve()
        # during check_states(): --update-fields must fail with rc=1 and
        # schema-budget-exceeded and leave both fields.json and states.json
        # byte-for-byte intact.
        big_enum = [f"S_{i:05d}" for i in range(10001)]
        spec_doc = {
            "openapi": "3.0.0",
            "paths": {
                "/v1/first": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {"id": {"type": "string"}},
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
                "/v1/second": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {
                                            "type": "object",
                                            "properties": {
                                                "id": {"type": "string"},
                                                "added": {"type": "string"},
                                            },
                                        }
                                    }
                                }
                            }
                        }
                    }
                },
            },
            "components": {
                "schemas": {
                    "Status": {"type": "string", "enum": big_enum},
                    "Mode": {"type": "string", "enum": ["OLD", "NEW"]},
                }
            },
        }
        requests = [
            {"method": "GET", "path": "/v1/first", "reads": ["id"]},
            {"method": "GET", "path": "/v1/second", "reads": ["id"]},
        ]
        fields_bytes = (json.dumps({
            "_comment": "preserve-fields-exact-bytes",
            "requests": {
                "svc GET /v1/first": ["id"],
                "svc GET /v1/second": ["id"],
            },
        }, indent=2) + "\n").encode("utf-8")
        states_bytes = (json.dumps({
            "_comment": "preserve-states-exact-bytes",
            "states": {
                "svc:Status": ["S_00000"],
                "svc:Mode": ["OLD"],
            },
        }, indent=2) + "\n").encode("utf-8")

        # Normal check reports both field-new:added and schema-budget-exceeded.
        rc, out, _, after_fields, after_states = self._run_with_states(
            spec_doc, requests, fields_bytes, states_bytes
        )
        self.assertEqual(rc, 1, out)
        self.assertTrue(any("/v1/second" in l and "field-new:added" in l for l in out.splitlines()), out)
        self.assertTrue(
            any("Status" in l and "[error" in l and "schema-budget-exceeded" in l and "resolve" in l for l in out.splitlines()),
            out,
        )
        self.assertEqual(after_fields, fields_bytes)
        self.assertEqual(after_states, states_bytes)

        # --update-fields must return rc=1 + schema-budget-exceeded and keep fields.json byte-for-byte intact.
        rc_upd, out_upd, err_upd, after_fields, after_states = self._run_with_states(
            spec_doc, requests, fields_bytes, states_bytes, "--update-fields"
        )
        self.assertEqual(rc_upd, 1, out_upd)
        self.assertIn("schema-budget-exceeded", out_upd)
        self.assertIn("эталон полей не обновлён", err_upd)
        self.assertEqual(after_fields, fields_bytes)
        self.assertEqual(after_states, states_bytes)

        # --update-fields --update-states must keep BOTH baselines byte-for-byte intact.
        rc_both, out_both, err_both, after_fields, after_states = self._run_with_states(
            spec_doc, requests, fields_bytes, states_bytes, "--update-fields", "--update-states"
        )
        self.assertEqual(rc_both, 1, out_both)
        self.assertIn("schema-budget-exceeded", out_both)
        self.assertIn("эталон полей не обновлён", err_both)
        self.assertIn("состояния не обновлены", err_both)
        self.assertEqual(after_fields, fields_bytes)
        self.assertEqual(after_states, states_bytes)

        # After shrinking Status back to normal size, a regular check still detects field-new:added.
        small_spec = json.loads(json.dumps(spec_doc))
        small_spec["components"]["schemas"]["Status"]["enum"] = ["S_00000"]
        small_spec["components"]["schemas"]["Mode"]["enum"] = ["OLD"]
        rc_after, out_after, _, _, _ = self._run_with_states(
            small_spec, requests, after_fields, after_states
        )
        self.assertEqual(rc_after, 1, out_after)
        self.assertNotIn("schema-budget-exceeded", out_after)
        self.assertTrue(any("/v1/second" in l and "field-new:added" in l for l in out_after.splitlines()), out_after)

    def test_operations_budget_exceeded_preserves_states_baseline(self):
        # Conversely, when an operation exhausts resolve budget, --update-states
        # must also refuse to rewrite states.json and return rc=1.
        flat_names = [f"f_{i:04d}" for i in range(5100)]
        flat_props = {name: {"type": "string"} for name in flat_names}
        spec_doc = {
            "openapi": "3.0.0",
            "paths": {
                "/v1/big-flat": {
                    "get": {
                        "responses": {
                            "200": {
                                "content": {
                                    "application/json": {
                                        "schema": {"type": "object", "properties": flat_props}
                                    }
                                }
                            }
                        }
                    }
                },
            },
            "components": {
                "schemas": {
                    "Mode": {"type": "string", "enum": ["OLD", "NEW"]},
                }
            },
        }
        requests = [{"method": "GET", "path": "/v1/big-flat", "reads": ["f_0000"]}]
        fields_bytes = (json.dumps({
            "requests": {"svc GET /v1/big-flat": flat_names},
        }, indent=2) + "\n").encode("utf-8")
        states_bytes = (json.dumps({
            "_comment": "preserve-states-exact-bytes",
            "states": {"svc:Mode": ["OLD"]},
        }, indent=2) + "\n").encode("utf-8")

        rc, out, err, after_fields, after_states = self._run_with_states(
            spec_doc, requests, fields_bytes, states_bytes, "--update-states"
        )
        self.assertEqual(rc, 1, out)
        self.assertIn("schema-budget-exceeded", out)
        self.assertIn("состояния не обновлены", err)
        self.assertEqual(after_fields, fields_bytes)
        self.assertEqual(after_states, states_bytes)


class AdapterCoverage(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = tmp.name
        self.path = "internal/gateway/packs/demo/adapter.json"
        self.filename = os.path.join(self.root, self.path)
        os.makedirs(os.path.dirname(self.filename))
        self.route = {
            "name": "item.list",
            "request": {"method": "GET", "path": "/items", "query": {"view": {"const": "basic"}},
                        "page": {"limit": "size", "cursor": "cursor", "next": "/more"}},
            "response": {"items": "/items", "project": {"path": "/parent/project"},
                         "fields": {"id": "/id"}, "success": [200]},
        }
        self.req = {"code": self.path + ":item.list", "method": "GET", "path": "/items",
                    "query": ["view=basic", "cursor", "size"], "paginates": True,
                    "reads": ["more", "items[].parent.project", "items[].id"], "statuses": [200, 401, 403, 404, 429]}
        self.service = {"name": "demo", "base_url": "https://demo.test", "requests": [self.req]}
        self.adapter = {"module": "demo", "schema": "adapter/2",
                        "upstream": {"base_url": "https://demo.test"}, "operations": [self.route]}

    def findings(self):
        with open(self.filename, "w", encoding="utf-8") as f:
            json.dump(self.adapter, f)
        rows, used = check.check_coverage({"services": [self.service]}, self.root)
        return [row[4] for row in rows if row[3] == "error"]

    def test_adapter_and_inventory_must_agree(self):
        self.assertEqual(self.findings(), [])
        for key, val in (("method", "POST"), ("path", "/other"), ("query", ["view=all", "size", "cursor"]),
                         ("paginates", False), ("reads", ["items[].id", "more"]), ("statuses", [204])):
            with self.subTest(key=key):
                previous = self.req[key]
                self.req[key] = val
                self.assertTrue(self.findings())
                self.req[key] = previous
        self.route["request"]["body"] = {"/mode": {"const": "git"}}
        self.assertTrue(self.findings())
        self.req.update(body=["mode"], constants={"mode": "git"})
        self.assertEqual(self.findings(), [])
        self.req["constants"]["mode"] = "other"
        self.assertTrue(self.findings())

    def test_project_prefix_is_a_required_read(self):
        self.route["response"]["project"] = {"kind": "object", "prefix_path": "/location/key"}
        self.assertIn("adapter-reads", self.findings())
        self.req["reads"].remove("items[].parent.project")
        self.assertIn("adapter-reads", self.findings())
        self.req["reads"].append("items[].location.key")
        self.assertEqual(self.findings(), [])

    def test_extra_and_missing_operation(self):
        self.service["requests"].clear()
        self.assertIn("adapter-uncovered", self.findings())
        self.service["requests"].append(self.req)
        self.adapter["operations"].clear()
        self.assertIn("adapter-unused", self.findings())

    def test_go_and_adapter_references_cannot_cover_each_other(self):
        code = self.req["code"]
        adapter_sites = {code: [code]}
        go_sites = {("GET", check.path_key("/items")): ["internal/demo.go:12"]}
        self.assertEqual(check.check_code_ref(self.req, adapter_sites, embedded=True), [])
        self.assertEqual(check.check_code_ref(self.req, adapter_sites)[0][1], "contract-unused")
        self.assertEqual(check.check_code_ref(self.req, go_sites, embedded=True)[0][1], "contract-unused")
        self.assertEqual(check.check_code_ref(self.req, {**adapter_sites, **go_sites})[0][1], "code-ref")

    def test_exact_origin(self):
        self.adapter["upstream"]["base_url"] += "/extra"
        self.assertIn("adapter-base", self.findings())

    def test_duplicate_route(self):
        self.adapter["operations"].append(self.route)
        self.assertTrue(self.findings())

    def test_state_checks_belong_to_guard_reads(self):
        # A write can depend on a nested field of its guard, and another
        # write may rely on a different state of the same resource.
        self.route["name"] = "item.get"
        self.route["request"] = {"method": "GET", "path": "/items/{id}"}
        self.route["response"] = {"fields": {"status": "/status", "child": "/job/status"},
                                  "project": {}, "success": [200]}
        self.req.update(code=self.path + ":item.get", path="/items/{id}", paginates=False, query=[],
                        reads=["status", "job.status"], enums={"status": ["done", "busy"], "job.status": ["ready"]})
        for name, rule in (("edit", {"reject": ["busy"], "also_check": "child", "also_allow": ["ready"]}),
                           ("stop", {"already": {"done": "already_stopped"}})):
            self.adapter["operations"].append({
                "name": name, "guard": "item.get", "state": dict(rule, field="status"),
                "request": {"method": "POST", "path": "/" + name},
                "response": {"project": {}, "success": [204]},
            })
            self.service["requests"].append({"code": self.path + ":" + name, "method": "POST",
                                             "path": "/" + name, "statuses": [204, 401, 403, 404, 429]})
        self.assertEqual(self.findings(), [])
        self.adapter["operations"][1]["state"]["reject"] = ["pending"]
        self.assertIn("adapter-enums", self.findings())
        self.adapter["operations"][1]["state"].update(reject=["busy"], also_allow=["busy"])
        self.assertIn("adapter-enums", self.findings())
        self.adapter["operations"][1]["state"]["also_check"] = "unknown"
        self.assertIn("adapter-state", self.findings())

    def test_published_server(self):
        self.assertTrue(check.server_matches({"servers": [{"url": "https://demo.test"}]}, self.service))
        self.service["base_url"] += "/v1"
        swagger = {"schemes": ["https"], "host": "demo.test", "basePath": "/v1/"}
        self.assertTrue(check.server_matches(swagger, self.service))
        self.assertFalse(check.server_matches(dict(swagger, schemes=["http"]), self.service))
        self.assertFalse(check.server_matches(dict(swagger, basePath="/v2"), self.service))


def load_tests(loader, tests, pattern):
    """Run the standalone checker tests in the same offline CI step."""
    spec = importlib.util.spec_from_file_location("contract_tests", os.path.join(HERE, "api-contract-check-tests.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    tests.addTests(loader.loadTestsFromModule(module))
    return tests


if __name__ == "__main__":
    unittest.main()
