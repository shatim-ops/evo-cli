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
            ("{oneOf: [{type: integer, format: int32}, {type: integer, format: int64}]}", 0),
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
            ("root_anyOf_all_int", f"{{anyOf: [{br_int}, {br_int}]}}", 0),
            ("root_oneOf_duplicate_unsatisfiable", f"{{oneOf: [{br_int}, {br_int}]}}", 1),
            ("root_oneOf_disjoint_ranges_all_int", f"{{oneOf: [{br_int_low}, {br_int_high}]}}", 0),
            ("root_oneOf_disjoint_discriminator_all_int", f"{{oneOf: [{br_int_v1}, {br_int_v2}]}}", 0),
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

    def test_composite_schema_constraint_intersection_and_outer_preservation(self):
        # allOf must intersect constraints independently of branch order and
        # reject empty/conflicting/unprovable intersections; oneOf/anyOf must
        # preserve every outer constraint of the parent schema.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        int_cases = [
            # Outer enum/const + anyOf/oneOf
            ("outer_enum_zero_anyOf", "{enum: [0], anyOf: [{type: integer}, {type: integer, format: int64}]}", 1),
            ("outer_enum_zero_oneOf", "{enum: [0], oneOf: [{type: integer, format: int32}, {type: integer, format: int64}]}", 1),
            ("outer_const_zero_anyOf", "{const: 0, anyOf: [{type: integer}, {type: integer, format: int64}]}", 1),
            # allOf maximums in both orders
            ("allOf_max_0_then_5", "{allOf: [{type: integer, maximum: 0}, {type: integer, maximum: 5}]}", 1),
            ("allOf_max_5_then_0", "{allOf: [{type: integer, maximum: 5}, {type: integer, maximum: 0}]}", 1),
            # allOf ranges 0..0 and 0..5 in both orders
            ("allOf_range_0_0_then_0_5", "{allOf: [{type: integer, minimum: 0, maximum: 0}, {type: integer, minimum: 0, maximum: 5}]}", 1),
            ("allOf_range_0_5_then_0_0", "{allOf: [{type: integer, minimum: 0, maximum: 5}, {type: integer, minimum: 0, maximum: 0}]}", 1),
            # Compatible positive ranges in both orders
            ("allOf_pos_range_1_10_then_1_5", "{allOf: [{type: integer, minimum: 1, maximum: 10}, {type: integer, minimum: 1, maximum: 5}]}", 0),
            ("allOf_pos_range_1_5_then_1_10", "{allOf: [{type: integer, minimum: 1, maximum: 5}, {type: integer, minimum: 1, maximum: 10}]}", 0),
            # Disjoint positive ranges (empty intersection) in both orders
            ("allOf_disjoint_1_5_then_6_10", "{allOf: [{type: integer, minimum: 1, maximum: 5}, {type: integer, minimum: 6, maximum: 10}]}", 1),
            ("allOf_disjoint_6_10_then_1_5", "{allOf: [{type: integer, minimum: 6, maximum: 10}, {type: integer, minimum: 1, maximum: 5}]}", 1),
            # exclusiveMinimum / exclusiveMaximum (OpenAPI 3.0 boolean and 3.1 numeric)
            ("allOf_excl_max_bool_then_5", "{allOf: [{type: integer, maximum: 1, exclusiveMaximum: true}, {type: integer, maximum: 5}]}", 1),
            ("allOf_5_then_excl_max_bool", "{allOf: [{type: integer, maximum: 5}, {type: integer, maximum: 1, exclusiveMaximum: true}]}", 1),
            ("allOf_excl_max_num_then_5", "{allOf: [{type: integer, exclusiveMaximum: 1}, {type: integer, maximum: 5}]}", 1),
            ("allOf_5_then_excl_max_num", "{allOf: [{type: integer, maximum: 5}, {type: integer, exclusiveMaximum: 1}]}", 1),
            ("allOf_empty_excl_int_interval", "{allOf: [{type: integer, exclusiveMinimum: 1}, {type: integer, exclusiveMaximum: 2}]}", 1),
            ("allOf_valid_excl_int_interval", "{allOf: [{type: integer, exclusiveMinimum: 0}, {type: integer, exclusiveMaximum: 3}]}", 0),
            # enum / const intersection in allOf
            ("allOf_enum_inter_zero", "{allOf: [{type: integer, enum: [0, 1]}, {type: integer, enum: [0, 2]}]}", 1),
            ("allOf_enum_inter_empty", "{allOf: [{type: integer, enum: [1, 2]}, {type: integer, enum: [3, 4]}]}", 1),
            ("allOf_enum_inter_pos", "{allOf: [{type: integer, enum: [1, 2]}, {type: integer, enum: [2, 3]}]}", 0),
            ("allOf_const_zero_then_max5", "{allOf: [{type: integer, const: 0}, {type: integer, maximum: 5}]}", 1),
            ("allOf_const_conflict", "{allOf: [{type: integer, const: 1}, {type: integer, const: 2}]}", 1),
            # Incompatible types & nullable in allOf
            ("allOf_type_int_then_str", "{allOf: [{type: integer}, {type: string}]}", 1),
            ("allOf_type_str_then_int", "{allOf: [{type: string}, {type: integer}]}", 1),
            ("allOf_nullable_first", "{allOf: [{type: integer, nullable: true}, {type: integer}]}", 1),
            ("allOf_nullable_outer", "{nullable: true, allOf: [{type: integer}]}", 1),
            # Outer constraints + oneOf / anyOf (negative and positive controls)
            ("outer_max_zero_oneOf", "{maximum: 0, oneOf: [{type: integer, maximum: 5}, {type: integer, maximum: 10}]}", 1),
            ("outer_excl_max_one_anyOf", "{exclusiveMaximum: 1, anyOf: [{type: integer}, {type: integer, format: int64}]}", 1),
            ("outer_pos_min_oneOf", "{type: integer, minimum: 1, oneOf: [{maximum: 5}, {maximum: 10}]}", 0),
            ("outer_pos_min_anyOf", "{type: integer, minimum: 1, anyOf: [{format: int32, maximum: 10}, {format: int64, maximum: 100}]}", 0),
            ("outer_pos_enum_anyOf", "{type: integer, enum: [1, 2], anyOf: [{minimum: 1}, {maximum: 10}]}", 0),
            # Unprovable negation fails closed
            ("negation_not_positive", "{type: integer, not: {minimum: 1}}", 1),
        ]
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        for label, id_schema, want_rc in int_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + id_schema)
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

        # Overlapping object properties across allOf branches must also intersect.
        base_ver = "version: {type: object, properties: {id: {type: integer}}}"
        obj_cases = [
            (
                "obj_allOf_prop_0_0_then_0_5",
                "version: {allOf: [{type: object, properties: {id: {type: integer, minimum: 0, maximum: 0}}}, {type: object, properties: {id: {type: integer, minimum: 0, maximum: 5}}}]}",
                1,
            ),
            (
                "obj_allOf_prop_0_5_then_0_0",
                "version: {allOf: [{type: object, properties: {id: {type: integer, minimum: 0, maximum: 5}}}, {type: object, properties: {id: {type: integer, minimum: 0, maximum: 0}}}]}",
                1,
            ),
            (
                "obj_allOf_prop_pos_1_10_and_1_5",
                "version: {allOf: [{type: object, properties: {id: {type: integer, minimum: 1, maximum: 10}}}, {type: object, properties: {id: {type: integer, minimum: 1, maximum: 5}}}]}",
                0,
            ),
        ]
        for label, ver_schema, want_rc in obj_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_ver, ver_schema)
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

        # String receipt (/v2/secret -> secret.id): length intersection and outer constraints.
        str_cases = [
            ("str_allOf_maxLen_0_then_10", "{allOf: [{type: string, maxLength: 0}, {type: string, maxLength: 10}]}", 1),
            ("str_allOf_maxLen_10_then_0", "{allOf: [{type: string, maxLength: 10}, {type: string, maxLength: 0}]}", 1),
            ("str_allOf_disjoint_len_5_3", "{allOf: [{type: string, minLength: 5}, {type: string, maxLength: 3}]}", 1),
            ("str_allOf_disjoint_len_3_5", "{allOf: [{type: string, maxLength: 3}, {type: string, minLength: 5}]}", 1),
            ("str_allOf_valid_len", "{allOf: [{type: string, minLength: 1, maxLength: 10}, {type: string, minLength: 2, maxLength: 5}]}", 0),
            ("str_outer_empty_enum_anyOf", '{enum: [""], anyOf: [{type: string}, {type: string, maxLength: 10}]}', 1),
            ("str_outer_maxLen_0_oneOf", "{maxLength: 0, oneOf: [{type: string, maxLength: 10}, {type: string}]}", 1),
            ("str_outer_minLen_1_oneOf", "{type: string, minLength: 1, oneOf: [{maxLength: 32}, {maxLength: 64}]}", 0),
        ]
        self.requests = [{"method": "POST", "path": "/v2/secret", "creates": ["secret_create"], "body": ["name"], "reads": ["secret.id"]}]
        for label, id_schema, want_rc in str_cases:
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
                self.assertEqual(rc, want_rc, (label, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], label)
                else:
                    self.assertEqual(len(lines), 1, (label, lines))
                    self.assertIn("create-answer-no-id", lines[0])

    def test_oneof_exclusivity_enforced(self):
        # oneOf requires matching exactly one branch: overlapping ranges whose
        # exclusive set contains no usable receipt value must fail in both branch
        # orders, while disjoint positive/non-empty ranges must pass.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        int_cases = [
            # Overlap leaves only 0 (1..5 match both branches) — both orders
            ("int_oneOf_0_5_overlap_fwd", "{type: integer, minimum: 0, maximum: 5, oneOf: [{minimum: 0}, {minimum: 1}]}", 1),
            ("int_oneOf_0_5_overlap_rev", "{type: integer, minimum: 0, maximum: 5, oneOf: [{minimum: 1}, {minimum: 0}]}", 1),
            # Same counterexample via allOf + oneOf
            ("int_allOf_oneOf_overlap", "{allOf: [{type: integer, minimum: 0, maximum: 5}, {oneOf: [{minimum: 0}, {minimum: 1}]}]}", 1),
            ("int_allOf_max5_oneOf_max5_10", "{allOf: [{type: integer, maximum: 5}, {oneOf: [{maximum: 5}, {maximum: 10}]}]}", 1),
            # Partial overlap collapses first branch exclusively to {0}
            ("int_oneOf_branch_collapses_to_zero", "{type: integer, oneOf: [{minimum: 0, maximum: 5}, {minimum: 1, maximum: 10}]}", 1),
            # Duplicate identical branches are unsatisfiable
            ("int_oneOf_duplicate_int32", "{oneOf: [{type: integer, format: int32}, {type: integer, format: int32}]}", 1),
            # Disjoint positive ranges (positive controls) — both orders
            ("int_oneOf_disjoint_pos_fwd", "{type: integer, oneOf: [{minimum: 1, maximum: 5}, {minimum: 10, maximum: 20}]}", 0),
            ("int_oneOf_disjoint_pos_rev", "{type: integer, oneOf: [{minimum: 10, maximum: 20}, {minimum: 1, maximum: 5}]}", 0),
            # multipleOf + oneOf: even values 2, 4 match both branches, leaving only 0
            ("int_oneOf_mult2_only_zero", "{type: integer, minimum: 0, maximum: 5, multipleOf: 2, oneOf: [{minimum: 0}, {minimum: 2}]}", 1),
            # Huge multipleOf period inside oneOf fails closed
            ("int_oneOf_huge_mult_fail_closed", "{type: integer, oneOf: [{multipleOf: 1000000007}, {multipleOf: 1000000009}]}", 1),
        ]
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        for label, id_schema, want_rc in int_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + id_schema)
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

        # Object-level oneOf with overlapping version.id ranges must fail closed;
        # disjoint positive ranges on version.id must pass.
        base_ver = "version: {type: object, properties: {id: {type: integer}}}"
        obj_oneof_cases = [
            (
                "ver_oneOf_overlap_0_5_fwd",
                "version: {type: object, properties: {id: {type: integer, minimum: 0, maximum: 5}}, oneOf: [{properties: {id: {minimum: 0}}}, {properties: {id: {minimum: 1}}}]}",
                1,
            ),
            (
                "ver_oneOf_overlap_0_5_rev",
                "version: {type: object, properties: {id: {type: integer, minimum: 0, maximum: 5}}, oneOf: [{properties: {id: {minimum: 1}}}, {properties: {id: {minimum: 0}}}]}",
                1,
            ),
            (
                "ver_oneOf_disjoint_pos",
                "version: {type: object, properties: {id: {type: integer, minimum: 1}}, oneOf: [{properties: {id: {maximum: 5}}}, {properties: {id: {minimum: 10, maximum: 20}}}]}",
                0,
            ),
        ]
        for label, ver_schema, want_rc in obj_oneof_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_ver, ver_schema)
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

        # String receipt (/v2/secret -> secret.id) oneOf exclusivity.
        str_oneof_cases = [
            ("str_oneOf_len_overlap_fwd", "{type: string, minLength: 0, maxLength: 5, oneOf: [{minLength: 0}, {minLength: 1}]}", 1),
            ("str_oneOf_len_overlap_rev", "{type: string, minLength: 0, maxLength: 5, oneOf: [{minLength: 1}, {minLength: 0}]}", 1),
            ("str_oneOf_disjoint_len", "{type: string, oneOf: [{minLength: 1, maxLength: 5}, {minLength: 10, maxLength: 20}]}", 0),
            ("str_oneOf_unbounded_pattern_fail_closed", '{type: string, oneOf: [{pattern: "^[a-z]+$"}, {pattern: "^[0-9]+$"}]}', 1),
        ]
        self.requests = [{"method": "POST", "path": "/v2/secret", "creates": ["secret_create"], "body": ["name"], "reads": ["secret.id"]}]
        for label, id_schema, want_rc in str_oneof_cases:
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
                self.assertEqual(rc, want_rc, (label, lines))
                if want_rc == 0:
                    self.assertEqual(lines, [], label)
                else:
                    self.assertEqual(len(lines), 1, (label, lines))
                    self.assertIn("create-answer-no-id", lines[0])

    def test_allof_additional_properties_and_unsupported_keywords_fail_closed(self):
        # allOf must apply each branch's additionalProperties (schema or false)
        # to properties declared only in sibling branches; unsupported constraining
        # keywords must fail closed.
        spec_path = os.path.join(self.dir, "specs", "svc", "api.yaml")
        base_ver = "version: {type: object, properties: {id: {type: integer}}}"
        ver_cases = [
            # additionalProperties restricting id to 0..0 — both permutations, with & without required
            (
                "allOf_addl_zero_req_fwd",
                "version: {allOf: [{type: object, required: [id], properties: {id: {type: integer}}}, {type: object, additionalProperties: {type: integer, minimum: 0, maximum: 0}}]}",
                1,
            ),
            (
                "allOf_addl_zero_req_rev",
                "version: {allOf: [{type: object, additionalProperties: {type: integer, minimum: 0, maximum: 0}}, {type: object, required: [id], properties: {id: {type: integer}}}]}",
                1,
            ),
            (
                "allOf_addl_zero_opt_fwd",
                "version: {allOf: [{type: object, properties: {id: {type: integer}}}, {type: object, additionalProperties: {type: integer, minimum: 0, maximum: 0}}]}",
                1,
            ),
            (
                "allOf_addl_zero_opt_rev",
                "version: {allOf: [{type: object, additionalProperties: {type: integer, minimum: 0, maximum: 0}}, {type: object, properties: {id: {type: integer}}}]}",
                1,
            ),
            # additionalProperties: false in sibling allOf branch — both permutations, with & without required
            (
                "allOf_addl_false_req_fwd",
                "version: {allOf: [{type: object, required: [id], properties: {id: {type: integer}}}, {type: object, additionalProperties: false}]}",
                1,
            ),
            (
                "allOf_addl_false_req_rev",
                "version: {allOf: [{type: object, additionalProperties: false}, {type: object, required: [id], properties: {id: {type: integer}}}]}",
                1,
            ),
            (
                "allOf_addl_false_opt_fwd",
                "version: {allOf: [{type: object, properties: {id: {type: integer}}}, {type: object, additionalProperties: false}]}",
                1,
            ),
            (
                "allOf_addl_false_opt_rev",
                "version: {allOf: [{type: object, additionalProperties: false}, {type: object, properties: {id: {type: integer}}}]}",
                1,
            ),
            # Positive controls: additionalProperties allows 1..1 in both orders; single object with additionalProperties: false
            (
                "allOf_addl_pos_1_1_fwd",
                "version: {allOf: [{type: object, required: [id], properties: {id: {type: integer}}}, {type: object, additionalProperties: {type: integer, minimum: 1, maximum: 1}}]}",
                0,
            ),
            (
                "allOf_addl_pos_1_1_rev",
                "version: {allOf: [{type: object, additionalProperties: {type: integer, minimum: 1, maximum: 1}}, {type: object, required: [id], properties: {id: {type: integer}}}]}",
                0,
            ),
            (
                "single_obj_addl_false_declares_id",
                "version: {type: object, properties: {id: {type: integer}}, additionalProperties: false}",
                0,
            ),
            # Combined additionalProperties + oneOf overlap in sibling branch
            (
                "allOf_addl_with_oneOf_overlap",
                "version: {allOf: [{type: object, properties: {id: {type: integer}}}, {type: object, additionalProperties: {type: integer, minimum: 0, maximum: 5, oneOf: [{minimum: 0}, {minimum: 1}]}}]}",
                1,
            ),
            # Unsupported constraining keywords on object fail closed
            (
                "obj_patternProperties_fail_closed",
                'version: {type: object, properties: {id: {type: integer}}, patternProperties: {"^id$": {type: integer, maximum: 0}}}',
                1,
            ),
            (
                "obj_propertyNames_fail_closed",
                "version: {type: object, properties: {id: {type: integer}}, propertyNames: {maxLength: 1}}",
                1,
            ),
            (
                "obj_unevaluatedProperties_fail_closed",
                "version: {type: object, properties: {id: {type: integer}}, unevaluatedProperties: false}",
                1,
            ),
            (
                "obj_dependentSchemas_fail_closed",
                "version: {type: object, properties: {id: {type: integer}}, dependentSchemas: {id: {properties: {id: {maximum: 0}}}}}",
                1,
            ),
            (
                "obj_not_fail_closed",
                "version: {type: object, properties: {id: {type: integer}}, not: {required: [id]}}",
                1,
            ),
            (
                "obj_if_then_fail_closed",
                "version: {type: object, properties: {id: {type: integer}}, if: {required: [id]}, then: {properties: {id: {maximum: 0}}}}",
                1,
            ),
            (
                "obj_unknown_keyword_fail_closed",
                "version: {type: object, properties: {id: {type: integer}}, customRestriction: true}",
                1,
            ),
        ]
        self.requests = [{"method": "POST", "path": "/v2/version", "creates": ["secret_add_version"], "body": ["name"], "reads": ["version.id"]}]
        for label, ver_schema, want_rc in ver_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_ver, ver_schema)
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

        # Root-level allOf + additionalProperties restricting or forbidding version.
        base_root = "{type: object, properties: {secret: {type: object, properties: {id: {type: string}}}, version: {type: object, properties: {id: {type: integer}}}}}"
        root_cases = [
            (
                "root_allOf_addl_false_forbids_version",
                f"{{allOf: [{base_root}, {{type: object, properties: {{secret: {{type: object, properties: {{id: {{type: string}}}}}}}}, additionalProperties: false}}]}}",
                1,
            ),
            (
                "root_allOf_addl_schema_zeros_version_id",
                f"{{allOf: [{base_root}, {{type: object, properties: {{secret: {{type: object, properties: {{id: {{type: string}}}}}}}}, additionalProperties: {{type: object, properties: {{id: {{type: integer, maximum: 0}}}}}}}}]}}",
                1,
            ),
        ]
        for label, root_schema, want_rc in root_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace(base_root, root_schema)
                self.assertNotEqual(spec, CREATE_SPEC, label)
                with open(spec_path, "w") as f:
                    f.write(spec)
                rc, lines = self.run_check()
                self.assertEqual(rc, want_rc, (label, lines))
                self.assertEqual(len(lines), 1, (label, lines))
                self.assertIn("create-answer-no-id", lines[0])

        # Leaf-level fail-closed keywords and multipleOf edge cases.
        leaf_cases = [
            ("leaf_not_fail_closed", "{type: integer, not: {minimum: 1}}", 1),
            ("leaf_x_nullable_true", "{type: integer, x-nullable: true}", 1),
            ("leaf_unknown_keyword_fail_closed", "{type: integer, unknownConstraint: 1}", 1),
            ("leaf_mult10_max5_no_pos", "{type: integer, multipleOf: 10, maximum: 5}", 1),
            ("leaf_mult1_5_1_2_no_pos", "{type: integer, multipleOf: 1.5, minimum: 1, maximum: 2}", 1),
            ("leaf_mult2_1_4_pos", "{type: integer, multipleOf: 2, minimum: 1, maximum: 4}", 0),
        ]
        for label, id_schema, want_rc in leaf_cases:
            with self.subTest(label=label):
                spec = CREATE_SPEC.replace("id: {type: integer}", "id: " + id_schema)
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


if __name__ == "__main__":
    unittest.main()
