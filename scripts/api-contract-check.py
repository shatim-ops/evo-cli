#!/usr/bin/env python3
"""Check evo's HTTP requests against the official Cloud.ru API specifications.

Prototype of the contract check described in docs/internal/api-contract.md.
It needs the specs that scripts/cloudru-specs.py downloads and the contract
file scripts/api-contract.json, which lists every request evo makes: method,
path, query parameters, body fields, response fields the code reads, enum
values and HTTP statuses the code relies on. For each request it reports:

  path/method   the path and method exist in the spec
  query         every required query parameter is sent; every sent one is
                declared; numeric values respect `maximum`
  body          every required body field is sent; every sent field is
                declared (an error when the schema forbids extra fields)
  reads         every response field the code reads exists in the 2xx schema
  enum          every enum value the code compares against is in the spec
  status        every HTTP status the code handles specially is documented

It also reads the Go code (internal/**/*.go, tests excluded) for the API
paths it requests — string literals starting with /api/, /v1/, /v2/, /v3/,
/events/ or an https URL on *.cloud.ru, with the `+` chain that follows —
and reports:

  code-uncovered   a path (and method, when the call site names it) the
                   code requests that no contract entry has: `error`
  contract-unused  a contract entry no code requests: `warn`
  code-ref         the entry's "code" file:line is not the call site: `info`

Literals that are no request, and templates whose segment is picked at run
time, go to "code_coverage" in the contract (ignore / expand, with a
reason). --code-only runs just this part and needs no specs.

With the field baseline scripts/api-contract-fields.json (the names of the
fields of every GET answer and every request body of the contract at the
last update, no more of the spec) it also reports, per request:

  field-new     a field the spec has and the baseline does not, that evo
                neither reads nor sends: `error` until evo reads it, or the
                request accepts "field-new:<field>" with a reason (release
                plan 1.6, the ratchet of the specs; «полнота ресурса», #496).
                Ignored without a declaration: deprecated fields, *_at and
                display* names, the fields of a mini reference ({id, name}),
                readOnly fields of a body, and the console fields of a VM
                (consoleFields below), which the baseline does not keep. A new object is reported once,
                not with every field under it.
  field-gone    a field of the baseline the spec no longer has: `info`
  field-baseline-missing  a request without a baseline: `warn`
  impact-unknown  a field of "impact" (the fields of a create that bear on
                  its price, work or security) the body of the spec does
                  not have: `error`

and, per request that creates ("creates"):

  create-answer-no-id  the answer of the create does not name what it made
                       — it has no id, or the request is an action on
                       another resource (…/{id}/action): `error` until the
                       request accepts it with the test that holds «the
                       request was taken, the resource is not listed yet —
                       the repeat sends no second» (release plan 1.9), or
                       with why a second is not made

--update-fields rewrites the baseline from the specs, once the new fields
are read or accepted (a version's step, or a PR that reads a new field).

With the states of the resources scripts/api-contract-states.json (the enums
of the states of what evo creates, changes or deletes, as the specs write
them; the worlds of the tests carry a resource in each,
TestStates_EveryChangeHasAWorldForEveryStateOfTheSpec) it also reports, per
enum:

  state-new      a state the spec has and the file does not: `error` — no
                 world carries the resource in it (release plan 1.9, «мир
                 несёт каждое состояние из спецификации»)
  state-gone     a state of the file the spec no longer has: `info`
  state-enum-missing  the enum is not where the key says (a schema renamed
                      or moved): `error`
  state-spec-missing  the service of the key is not in the contract: `error`

--update-states rewrites the states from the specs, key by key; the test of
the worlds then asks for a row for each new state.

With the console fields of a VM as package provision declares them
(consoleFields in internal/provision/*.go outside the tests: the one list
whose values evo hides, D110; brief docs/internal/briefs/vm-console.md §5)
it also reports, for the answers of the VM paths of Compute (/api/v1/vms…,
/api/v1.1/vms):

  console-field-undeclared  a field of an answer whose name reads as a
                            console (console, vnc, spice) and that the list
                            does not have: `error` — evo would not hide its
                            value («Риск», conclusion 244)
  console-field-gone        a field of the list that no answer of the VM
                            paths has: `error` — the name drifted, and the
                            new one is not hidden
  console-fields-missing    the list is not declared once in provision:
                            `error`

Findings are `error` (the request contradicts the spec), `warn` (the spec
says nothing, or the code reads a field the spec does not have) or `info`.
Each request may carry "accepted": {"<finding id>": "<why>"} for known,
deliberate deviations (live API behaviour that the spec lacks); those are
reported as accepted and do not fail the run. Exit status is 1 when any
unaccepted error remains, so a changed spec that breaks a request shows up
in CI.

Usage: python3 scripts/api-contract-check.py [--specs .cache/cloudru-specs]
           [--contract scripts/api-contract.json] [--root .] [--code-only]
           [--fields scripts/api-contract-fields.json] [--update-fields]
           [--states scripts/api-contract-states.json] [--update-states]
           [--markdown]
"""
import argparse
import fnmatch
from fractions import Fraction
import glob
import json
import math
import os
import re
import sys

try:
    import yaml
except ImportError:  # pragma: no cover
    print("PyYAML is required: pip install pyyaml", file=sys.stderr)
    sys.exit(2)

METHODS = ("get", "post", "put", "patch", "delete")


class Spec:
    def __init__(self, path):
        self.path = path
        self.doc = yaml.safe_load(open(path, encoding="utf-8"))
        self.paths = self.doc.get("paths") or {}

    def resolve(self, node, stack=()):
        """Expand $ref recursively; recursive references stop at a stub."""
        if isinstance(node, dict):
            ref = node.get("$ref")
            if isinstance(ref, str) and ref.startswith("#/"):
                if ref in stack or len(stack) > 20:
                    return {"type": "object", "x-recursive": ref}
                cur = self.doc
                for part in ref[2:].split("/"):
                    cur = (cur or {}).get(part.replace("~1", "/").replace("~0", "~"), {})
                return self.resolve(cur, stack + (ref,))
            return {k: self.resolve(v, stack) for k, v in node.items()}
        if isinstance(node, list):
            return [self.resolve(v, stack) for v in node]
        return node

    def find_path(self, path):
        """Match a concrete or templated path; parameter names may differ."""
        if path in self.paths:
            return path
        want = re.sub(r"\{[^}]+\}", "{}", path)
        for p in self.paths:
            if re.sub(r"\{[^}]+\}", "{}", p) == want:
                return p
        return None

    def operation(self, method, path):
        p = self.find_path(path)
        if p is None:
            return None, None, None
        item = self.resolve(self.paths[p])
        op = item.get(method.lower())
        if op is None:
            return p, item, None
        params = list(item.get("parameters") or []) + list(op.get("parameters") or [])
        op = dict(op)
        op["_params"] = params
        return p, item, op


def merge_schema(s):
    """Flatten allOf; return (properties, required, additionalProperties)."""
    if not isinstance(s, dict):
        return {}, set(), None
    props, req, addl = {}, set(), s.get("additionalProperties")
    parts = [s] + list(s.get("allOf") or [])
    for part in parts:
        props.update(part.get("properties") or {})
        req.update(part.get("required") or [])
        if part.get("additionalProperties") is False:
            addl = False
    return props, req, addl


def body_schema(op):
    rb = op.get("requestBody")
    if rb:
        for ct, c in (rb.get("content") or {}).items():
            return c.get("schema") or {}
    for p in op["_params"]:
        if p.get("in") == "body":
            return p.get("schema") or {}
    return None


def success_schema(op):
    for code, r in (op.get("responses") or {}).items():
        if not str(code).startswith("2"):
            continue
        for ct, c in (r.get("content") or {}).items():
            return c.get("schema") or {}
        if "schema" in r:
            return r["schema"]
    return None


def success_schemas(op):
    """Every 2xx response schema of op (None when a 2xx response omits a schema)."""
    out = []
    for code, r in (op.get("responses") or {}).items():
        if not str(code).startswith("2"):
            continue
        if not isinstance(r, dict):
            out.append(None)
            continue
        content = r.get("content") or {}
        if content:
            for c in content.values():
                out.append(c.get("schema") if isinstance(c, dict) else None)
        elif "schema" in r:
            out.append(r["schema"])
        else:
            out.append(None)
    return out


def variants(s):
    """A schema or, for oneOf/anyOf, each alternative (allOf is merged later)."""
    if isinstance(s, dict) and (s.get("oneOf") or s.get("anyOf")):
        return list(s.get("oneOf") or s.get("anyOf"))
    return [s]


_VALID_SCHEMA_TYPES = frozenset({"null", "boolean", "object", "array", "number", "string", "integer"})
_COMBINATOR_KEYWORDS = ("allOf", "oneOf", "anyOf")
_PATTERNS_KEY = object()
_SUPPORTED_SCHEMA_KEYWORDS = frozenset({
    "type", "nullable", "x-nullable", "format",
    "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
    "minLength", "maxLength", "pattern",
    "minProperties", "maxProperties", "properties", "required", "additionalProperties",
    "items", "enum", "const",
    "allOf", "oneOf", "anyOf",
    # Non-restrictive OpenAPI / JSON Schema annotations
    "title", "description", "default", "example", "examples",
    "deprecated", "readOnly", "writeOnly", "xml", "externalDocs", "discriminator",
    "$schema", "$id", "$comment", "$defs", "definitions",
})
_MAX_EXPANDED_BRANCHES = 256
_MAX_MULT_PERIOD = 1024
_MAX_WITNESS_CANDIDATES = 50000
_INT_FORMAT_BOUNDS = {
    "int32": (-2147483648, 2147483647),
    "int64": (-9223372036854775808, 9223372036854775807),
}
_HANDLED_INTERSECT_KEYS = frozenset({
    "type", "nullable", "x-nullable", "format",
    "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
    "multipleOf", "minLength", "maxLength", "pattern", _PATTERNS_KEY,
    "minProperties", "maxProperties", "enum", "const",
    "properties", "required", "additionalProperties", "items",
    "allOf", "oneOf", "anyOf",
})


def _has_unsupported_keywords(s):
    """Fail-closed check: reject any schema keyword outside the supported set
    (e.g. not, if/then/else, dependentSchemas, patternProperties, propertyNames,
    unevaluatedProperties, x-recursive, or unknown keywords)."""
    if not isinstance(s, dict):
        return True
    for k in s:
        if k is _PATTERNS_KEY or k in _SUPPORTED_SCHEMA_KEYWORDS:
            continue
        if isinstance(k, str) and k.startswith("x-") and k != "x-recursive":
            continue
        return True
    return False


def _is_finite_number(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)


def _is_nonneg_int(v):
    return isinstance(v, int) and not isinstance(v, bool) and v >= 0


def _json_equal(a, b):
    if isinstance(a, bool) or isinstance(b, bool):
        return type(a) is type(b) and a == b
    if isinstance(a, (int, float)) and isinstance(b, (int, float)):
        return a == b
    if type(a) is not type(b):
        return False
    if isinstance(a, list):
        return len(a) == len(b) and all(_json_equal(x, y) for x, y in zip(a, b))
    if isinstance(a, dict):
        return a.keys() == b.keys() and all(_json_equal(a[k], b[k]) for k in a)
    return a == b


def _dedup_json(vals):
    out = []
    for v in vals:
        if not any(_json_equal(v, u) for u in out):
            out.append(v)
    return out


def _tighten_lower(cur, val, excl):
    if cur is None:
        return (val, excl)
    cval, cexcl = cur
    if val > cval:
        return (val, excl)
    if val < cval:
        return cur
    return (val, cexcl or excl)


def _tighten_upper(cur, val, excl):
    if cur is None:
        return (val, excl)
    cval, cexcl = cur
    if val < cval:
        return (val, excl)
    if val > cval:
        return cur
    return (val, cexcl or excl)


def _lcm_fraction(a, b):
    lcm_num = (a.numerator // math.gcd(a.numerator, b.numerator)) * b.numerator
    gcd_den = math.gcd(a.denominator, b.denominator)
    return Fraction(lcm_num, gcd_den)


def _extract_type_info(s):
    """Return (non_null_types_or_None, is_nullable), or None if malformed."""
    nullable = False
    for nk in ("nullable", "x-nullable"):
        if nk in s:
            if not isinstance(s[nk], bool):
                return None
            nullable = nullable or s[nk]
    if "type" not in s:
        return None, nullable
    t = s["type"]
    if isinstance(t, str):
        if t not in _VALID_SCHEMA_TYPES:
            return None
        tset = {t}
    elif isinstance(t, list):
        if not t or any(not isinstance(x, str) or x not in _VALID_SCHEMA_TYPES for x in t):
            return None
        tset = set(t)
    else:
        return None
    if "null" in tset:
        nullable = True
        tset.discard("null")
    return frozenset(tset), nullable


def _extract_numeric_bounds(s):
    """Return (low, high, mult_fraction), or None if malformed."""
    low, high, mult = None, None, None
    if "minimum" in s:
        v = s["minimum"]
        if not _is_finite_number(v):
            return None
        low = _tighten_lower(low, v, s.get("exclusiveMinimum") is True)
    if "exclusiveMinimum" in s:
        ex = s["exclusiveMinimum"]
        if isinstance(ex, bool):
            if ex and "minimum" not in s:
                return None
        elif _is_finite_number(ex):
            low = _tighten_lower(low, ex, True)
        else:
            return None
    if "maximum" in s:
        v = s["maximum"]
        if not _is_finite_number(v):
            return None
        high = _tighten_upper(high, v, s.get("exclusiveMaximum") is True)
    if "exclusiveMaximum" in s:
        ex = s["exclusiveMaximum"]
        if isinstance(ex, bool):
            if ex and "maximum" not in s:
                return None
        elif _is_finite_number(ex):
            high = _tighten_upper(high, ex, True)
        else:
            return None
    if "multipleOf" in s:
        m = s["multipleOf"]
        if isinstance(m, Fraction):
            if m <= 0:
                return None
            mult = m
        elif _is_finite_number(m) and m > 0:
            mult = Fraction(str(m))
        else:
            return None
    if "format" in s:
        fmt = s["format"]
        if not isinstance(fmt, str):
            return None
        t = s.get("type")
        int_applicable = (
            t is None
            or t in ("integer", "number")
            or (isinstance(t, list) and any(x in ("integer", "number") for x in t))
        )
        if int_applicable and fmt in _INT_FORMAT_BOUNDS:
            f_lo, f_hi = _INT_FORMAT_BOUNDS[fmt]
            low = _tighten_lower(low, f_lo, False)
            high = _tighten_upper(high, f_hi, False)
    return low, high, mult


def _integer_bounds(low, high, mult):
    """Return (int_min, int_max) for integer values satisfying (low, high, mult)."""
    int_min = (math.floor(low[0]) + 1 if low[1] else math.ceil(low[0])) if low is not None else None
    int_max = (math.ceil(high[0]) - 1 if high[1] else math.floor(high[0])) if high is not None else None
    if mult is not None:
        step = mult.numerator
        if int_min is not None:
            int_min = ((int_min + step - 1) // step) * step
        if int_max is not None:
            int_max = (int_max // step) * step
    return int_min, int_max


def _extract_string_bounds(s):
    """Return (min_len, max_len, patterns_tuple), or None if malformed."""
    min_len, max_len = None, None
    if "minLength" in s:
        v = s["minLength"]
        if not _is_nonneg_int(v):
            return None
        min_len = v
    if "maxLength" in s:
        v = s["maxLength"]
        if not _is_nonneg_int(v):
            return None
        max_len = v
    patterns = []
    if _PATTERNS_KEY in s:
        for p in s[_PATTERNS_KEY]:
            if not isinstance(p, str):
                return None
            if p not in patterns:
                patterns.append(p)
    if "pattern" in s:
        p = s["pattern"]
        if not isinstance(p, str):
            return None
        if p not in patterns:
            patterns.append(p)
    return min_len, max_len, tuple(patterns)


def _extract_obj_bounds(s):
    """Return (min_props, max_props), or None if malformed."""
    min_p, max_p = None, None
    if "minProperties" in s:
        v = s["minProperties"]
        if not _is_nonneg_int(v):
            return None
        min_p = v
    if "maxProperties" in s:
        v = s["maxProperties"]
        if not _is_nonneg_int(v):
            return None
        max_p = v
    return min_p, max_p


def _extract_enum(s):
    """Return (has_enum, values_list_or_None), or None if malformed or empty."""
    has = False
    vals = None
    if "enum" in s:
        ev = s["enum"]
        if not isinstance(ev, list) or not ev:
            return None
        has = True
        vals = _dedup_json(ev)
    if "const" in s:
        cv = s["const"]
        if has:
            vals = [x for x in vals if _json_equal(x, cv)]
            if not vals:
                return None
        else:
            has = True
            vals = [cv]
    return has, vals


def _value_satisfies(val, types, nullable, low, high, mult, min_len, max_len, compiled_patterns, min_props, max_props):
    if types is not None:
        if val is None:
            if not nullable:
                return False
        elif isinstance(val, bool):
            if "boolean" not in types:
                return False
        elif isinstance(val, int):
            if "integer" not in types and "number" not in types:
                return False
        elif isinstance(val, float):
            if not math.isfinite(val):
                return False
            if "number" not in types and not (val.is_integer() and "integer" in types):
                return False
        elif isinstance(val, str):
            if "string" not in types:
                return False
        elif isinstance(val, list):
            if "array" not in types:
                return False
        elif isinstance(val, dict):
            if "object" not in types:
                return False
        else:
            return False
    if _is_finite_number(val):
        if low is not None and ((val <= low[0]) if low[1] else (val < low[0])):
            return False
        if high is not None and ((val >= high[0]) if high[1] else (val > high[0])):
            return False
        if mult is not None and Fraction(str(val)) % mult != 0:
            return False
    if isinstance(val, str):
        if min_len is not None and len(val) < min_len:
            return False
        if max_len is not None and len(val) > max_len:
            return False
        for rx in compiled_patterns:
            if rx.search(val) is None:
                return False
    if isinstance(val, dict):
        if min_props is not None and len(val) < min_props:
            return False
        if max_props is not None and len(val) > max_props:
            return False
    return True


def _intersect_schemas(a, b):
    """Intersect constraints of two schema dicts; return None if contradictory,
    empty, malformed, or compatibility cannot be proven (fail-closed)."""
    if not isinstance(a, dict) or not isinstance(b, dict):
        return None
    if _has_unsupported_keywords(a) or _has_unsupported_keywords(b):
        return None

    ti_a = _extract_type_info(a)
    ti_b = _extract_type_info(b)
    if ti_a is None or ti_b is None:
        return None
    ta, na = ti_a
    tb, nb = ti_b
    nullable = na or nb
    if ta is None:
        types = tb
    elif tb is None:
        types = ta
    else:
        inter = set(ta & tb)
        if ("integer" in ta and "number" in tb) or ("number" in ta and "integer" in tb):
            inter.add("integer")
        if not inter:
            return None
        types = frozenset(inter)

    nb_a = _extract_numeric_bounds(a)
    nb_b = _extract_numeric_bounds(b)
    if nb_a is None or nb_b is None:
        return None
    low = _tighten_lower(nb_a[0], *nb_b[0]) if nb_b[0] is not None else nb_a[0]
    high = _tighten_upper(nb_a[1], *nb_b[1]) if nb_b[1] is not None else nb_a[1]
    if nb_a[2] is not None and nb_b[2] is not None:
        mult = _lcm_fraction(nb_a[2], nb_b[2])
    else:
        mult = nb_a[2] if nb_a[2] is not None else nb_b[2]

    if low is not None and high is not None:
        if low[0] > high[0] or (low[0] == high[0] and (low[1] or high[1])):
            return None
    if types == frozenset({"integer"}):
        int_min, int_max = _integer_bounds(low, high, mult)
        if int_min is not None and int_max is not None and int_min > int_max:
            return None
    elif types == frozenset({"number"}) and mult is not None and low is not None and high is not None:
        q_low = Fraction(str(low[0])) / mult
        q_high = Fraction(str(high[0])) / mult
        k_min = (math.floor(q_low) + 1) if low[1] else math.ceil(q_low)
        k_max = (math.ceil(q_high) - 1) if high[1] else math.floor(q_high)
        if k_min > k_max:
            return None

    sb_a = _extract_string_bounds(a)
    sb_b = _extract_string_bounds(b)
    if sb_a is None or sb_b is None:
        return None
    min_lens = [x for x in (sb_a[0], sb_b[0]) if x is not None]
    max_lens = [x for x in (sb_a[1], sb_b[1]) if x is not None]
    min_len = max(min_lens) if min_lens else None
    max_len = min(max_lens) if max_lens else None
    if min_len is not None and max_len is not None and min_len > max_len:
        return None
    patterns = tuple(dict.fromkeys(sb_a[2] + sb_b[2]))

    ob_a = _extract_obj_bounds(a)
    ob_b = _extract_obj_bounds(b)
    if ob_a is None or ob_b is None:
        return None
    min_ps = [x for x in (ob_a[0], ob_b[0]) if x is not None]
    max_ps = [x for x in (ob_a[1], ob_b[1]) if x is not None]
    min_props = max(min_ps) if min_ps else None
    max_props = min(max_ps) if max_ps else None
    if min_props is not None and max_props is not None and min_props > max_props:
        return None

    ea = _extract_enum(a)
    eb = _extract_enum(b)
    if ea is None or eb is None:
        return None
    has_a, vals_a = ea
    has_b, vals_b = eb
    if has_a and has_b:
        enum_vals = [x for x in vals_a if any(_json_equal(x, y) for y in vals_b)]
    elif has_a:
        enum_vals = list(vals_a)
    elif has_b:
        enum_vals = list(vals_b)
    else:
        enum_vals = None

    if enum_vals is not None:
        compiled_patterns = []
        if patterns and any(isinstance(v, str) for v in enum_vals):
            try:
                compiled_patterns = [re.compile(p) for p in patterns]
            except re.error:
                return None
        enum_vals = [
            v for v in enum_vals
            if _value_satisfies(v, types, nullable, low, high, mult, min_len, max_len, compiled_patterns, min_props, max_props)
        ]
        if not enum_vals:
            return None
    elif len(patterns) > 1 and (types is None or "string" in types):
        return None

    merged = {k: v for k, v in a.items() if k not in _HANDLED_INTERSECT_KEYS}
    for k, v in b.items():
        if k not in _HANDLED_INTERSECT_KEYS:
            merged[k] = v
    for src in (a, b):
        fmt = src.get("format")
        if isinstance(fmt, str) and fmt not in _INT_FORMAT_BOUNDS:
            merged["format"] = fmt

    if types is not None:
        if not types:
            merged["type"] = "null"
        elif len(types) == 1:
            merged["type"] = next(iter(types))
        else:
            merged["type"] = sorted(types)
    if nullable:
        merged["nullable"] = True
    if low is not None:
        merged["exclusiveMinimum" if low[1] else "minimum"] = low[0]
    if high is not None:
        merged["exclusiveMaximum" if high[1] else "maximum"] = high[0]
    if mult is not None:
        merged["multipleOf"] = mult
    if min_len is not None:
        merged["minLength"] = min_len
    if max_len is not None:
        merged["maxLength"] = max_len
    if patterns:
        merged["pattern"] = patterns[0]
        merged[_PATTERNS_KEY] = patterns
    if min_props is not None:
        merged["minProperties"] = min_props
    if max_props is not None:
        merged["maxProperties"] = max_props
    if enum_vals is not None:
        merged["enum"] = enum_vals

    a_props = a.get("properties")
    b_props = b.get("properties")
    if a_props is not None and not isinstance(a_props, dict):
        return None
    if b_props is not None and not isinstance(b_props, dict):
        return None
    a_addl = a.get("additionalProperties")
    b_addl = b.get("additionalProperties")
    if a_addl is not None and not isinstance(a_addl, (bool, dict)):
        return None
    if b_addl is not None and not isinstance(b_addl, (bool, dict)):
        return None
    a_req = a.get("required")
    b_req = b.get("required")
    if a_req is not None and not isinstance(a_req, list):
        return None
    if b_req is not None and not isinstance(b_req, list):
        return None
    req_set = set(a_req or []) | set(b_req or [])
    if req_set and any(not isinstance(r, str) for r in req_set):
        return None

    a_props_d = a_props or {}
    b_props_d = b_props or {}
    for r in req_set:
        if r not in a_props_d and a_addl is False:
            return None
        if r not in b_props_d and b_addl is False:
            return None

    all_keys = sorted(set(a_props_d) | set(b_props_d))
    if all_keys:
        merged_props = {}
        for k in all_keys:
            in_a = k in a_props_d
            in_b = k in b_props_d
            if in_a and in_b:
                if not isinstance(a_props_d[k], dict) or not isinstance(b_props_d[k], dict):
                    return None
                merged_props[k] = {"allOf": [a_props_d[k], b_props_d[k]]}
            elif in_a:
                if not isinstance(a_props_d[k], dict):
                    return None
                if b_addl is False:
                    continue
                if isinstance(b_addl, dict):
                    merged_props[k] = {"allOf": [a_props_d[k], b_addl]}
                else:
                    merged_props[k] = a_props_d[k]
            else:
                if not isinstance(b_props_d[k], dict):
                    return None
                if a_addl is False:
                    continue
                if isinstance(a_addl, dict):
                    merged_props[k] = {"allOf": [b_props_d[k], a_addl]}
                else:
                    merged_props[k] = b_props_d[k]
        if merged_props:
            merged["properties"] = merged_props

    if req_set:
        merged["required"] = sorted(req_set)
        if max_props is not None and len(merged["required"]) > max_props:
            return None

    if a_addl is False or b_addl is False:
        merged["additionalProperties"] = False
    elif isinstance(a_addl, dict) and isinstance(b_addl, dict):
        merged["additionalProperties"] = {"allOf": [a_addl, b_addl]}
    elif isinstance(a_addl, dict):
        merged["additionalProperties"] = a_addl
    elif isinstance(b_addl, dict):
        merged["additionalProperties"] = b_addl
    elif a_addl is True or b_addl is True:
        merged["additionalProperties"] = True

    if "items" in a and "items" in b:
        if not isinstance(a["items"], dict) or not isinstance(b["items"], dict):
            return None
        merged["items"] = {"allOf": [a["items"], b["items"]]}
    elif "items" in a:
        merged["items"] = a["items"]
    elif "items" in b:
        merged["items"] = b["items"]

    return merged


def _intersect_branch_lists(left, right):
    out = []
    for b in left:
        for r in right:
            merged = _intersect_schemas(b, r)
            if merged is None:
                return []
            out.append(merged)
            if len(out) > _MAX_EXPANDED_BRANCHES:
                return []
    return out


def _expand_variants(s, depth=0):
    """Expand oneOf/anyOf/allOf of schema s into concrete schema branches,
    preserving outer constraints and intersecting every combined branch."""
    if not isinstance(s, dict) or depth > 12:
        return []
    if _has_unsupported_keywords(s):
        return []

    base_raw = {k: v for k, v in s.items() if k not in _COMBINATOR_KEYWORDS}
    base = _intersect_schemas(base_raw, {})
    if base is None:
        return []
    branches = [base]

    if "allOf" in s:
        parts = s["allOf"]
        if not isinstance(parts, list) or not parts:
            return []
        for part in parts:
            part_variants = _expand_variants(part, depth + 1)
            if not part_variants:
                return []
            branches = _intersect_branch_lists(branches, part_variants)
            if not branches:
                return []

    for comb in ("oneOf", "anyOf"):
        if comb in s:
            alts = s[comb]
            if not isinstance(alts, list) or not alts:
                return []
            alt_variants = []
            for a in alts:
                sub = _expand_variants(a, depth + 1)
                if not sub:
                    return []
                alt_variants.extend(sub)
                if len(alt_variants) > _MAX_EXPANDED_BRANCHES:
                    return []
            branches = _intersect_branch_lists(branches, alt_variants)
            if not branches:
                return []

    return branches


def _has_nontrivial_oneof(s, depth=0):
    if not isinstance(s, dict) or depth > 12:
        return False
    if "oneOf" in s:
        alts = s["oneOf"]
        if isinstance(alts, list) and len(alts) >= 2:
            return True
    for comb in _COMBINATOR_KEYWORDS:
        if comb in s and isinstance(s[comb], list):
            if any(_has_nontrivial_oneof(sub, depth + 1) for sub in s[comb]):
                return True
    return False


def _effective_prop_schema(br, key):
    props = br.get("properties")
    if isinstance(props, dict) and key in props:
        return props[key]
    addl = br.get("additionalProperties")
    if isinstance(addl, dict):
        return addl
    return {}


def _prop_forbidden(br, key):
    props = br.get("properties")
    if isinstance(props, dict) and key in props:
        return False
    return br.get("additionalProperties") is False


def _schemas_disjoint_on_path(a, b, segs=(), depth=0):
    """Return True only when provably no JSON value carrying path `segs`
    can satisfy both schemas a and b (fail-closed on uncertainty)."""
    if depth > 12:
        return False
    ba_list = _expand_variants(a)
    bb_list = _expand_variants(b)
    if not ba_list or not bb_list:
        return False
    for ba in ba_list:
        for bb in bb_list:
            if not _provably_disjoint_branches(ba, bb, segs, depth + 1):
                return False
    return True


def _provably_disjoint_branches(ba, bb, segs=(), depth=0):
    """Return True only when it is mathematically proven that no JSON value
    carrying path `segs` can satisfy both concrete schema branches ba and bb."""
    if depth > 12 or _has_unsupported_keywords(ba) or _has_unsupported_keywords(bb):
        return False

    ti_a = _extract_type_info(ba)
    ti_b = _extract_type_info(bb)
    nb_a = _extract_numeric_bounds(ba)
    nb_b = _extract_numeric_bounds(bb)
    sb_a = _extract_string_bounds(ba)
    sb_b = _extract_string_bounds(bb)
    ob_a = _extract_obj_bounds(ba)
    ob_b = _extract_obj_bounds(bb)
    ea = _extract_enum(ba)
    eb = _extract_enum(bb)
    if None in (ti_a, ti_b, nb_a, nb_b, sb_a, sb_b, ob_a, ob_b, ea, eb):
        return False

    ta, na = ti_a
    tb, nb = ti_b
    both_nullable = na and nb
    if ta is None:
        inter_types = tb
    elif tb is None:
        inter_types = ta
    else:
        inter = set(ta & tb)
        if ("integer" in ta and "number" in tb) or ("number" in ta and "integer" in tb):
            inter.add("integer")
        inter_types = frozenset(inter)
        if not inter_types and not both_nullable:
            return True

    has_a, vals_a = ea
    has_b, vals_b = eb
    if has_a and has_b:
        if not any(_json_equal(x, y) for x in vals_a for y in vals_b):
            return True
    if has_a:
        try:
            pats_b = [re.compile(p) for p in sb_b[2]]
        except re.error:
            return False
        if not any(
            _value_satisfies(v, tb, nb, nb_b[0], nb_b[1], nb_b[2], sb_b[0], sb_b[1], pats_b, ob_b[0], ob_b[1])
            and (not has_b or any(_json_equal(v, y) for y in vals_b))
            for v in vals_a
        ):
            return True
    if has_b:
        try:
            pats_a = [re.compile(p) for p in sb_a[2]]
        except re.error:
            return False
        if not any(
            _value_satisfies(v, ta, na, nb_a[0], nb_a[1], nb_a[2], sb_a[0], sb_a[1], pats_a, ob_a[0], ob_a[1])
            and (not has_a or any(_json_equal(v, x) for x in vals_a))
            for v in vals_b
        ):
            return True

    if inter_types is not None and not both_nullable and inter_types <= frozenset({"integer", "number"}):
        low = _tighten_lower(nb_a[0], *nb_b[0]) if nb_b[0] is not None else nb_a[0]
        high = _tighten_upper(nb_a[1], *nb_b[1]) if nb_b[1] is not None else nb_a[1]
        if nb_a[2] is not None and nb_b[2] is not None:
            mult = _lcm_fraction(nb_a[2], nb_b[2])
        else:
            mult = nb_a[2] if nb_a[2] is not None else nb_b[2]
        if low is not None and high is not None:
            if low[0] > high[0] or (low[0] == high[0] and (low[1] or high[1])):
                return True
        if inter_types == frozenset({"integer"}):
            int_min, int_max = _integer_bounds(low, high, mult)
            if int_min is not None and int_max is not None and int_min > int_max:
                return True
        elif inter_types == frozenset({"number"}) and mult is not None and low is not None and high is not None:
            q_low = Fraction(str(low[0])) / mult
            q_high = Fraction(str(high[0])) / mult
            k_min = (math.floor(q_low) + 1) if low[1] else math.ceil(q_low)
            k_max = (math.ceil(q_high) - 1) if high[1] else math.floor(q_high)
            if k_min > k_max:
                return True

    if inter_types == frozenset({"string"}) and not both_nullable:
        min_lens = [x for x in (sb_a[0], sb_b[0]) if x is not None]
        max_lens = [x for x in (sb_a[1], sb_b[1]) if x is not None]
        if min_lens and max_lens and max(min_lens) > min(max_lens):
            return True

    obj_only = (inter_types == frozenset({"object"}) and not both_nullable) or bool(segs)
    if obj_only and not both_nullable:
        min_ps = [x for x in (ob_a[0], ob_b[0]) if x is not None]
        max_ps = [x for x in (ob_a[1], ob_b[1]) if x is not None]
        min_p = max(min_ps) if min_ps else None
        max_p = min(max_ps) if max_ps else None
        if min_p is not None and max_p is not None and min_p > max_p:
            return True
        req_a = ba.get("required") or []
        req_b = bb.get("required") or []
        if not isinstance(req_a, list) or not isinstance(req_b, list):
            return False
        req_union = set(req_a) | set(req_b)
        if max_p is not None and len(req_union) > max_p:
            return True

        next_key = None
        next_is_list = False
        if segs:
            seg0 = segs[0]
            next_is_list = seg0.endswith("[]")
            next_key = seg0[:-2] if next_is_list else seg0

        guaranteed_keys = set(req_union)
        if next_key:
            guaranteed_keys.add(next_key)
        for k in sorted(guaranteed_keys):
            if _prop_forbidden(ba, k) or _prop_forbidden(bb, k):
                return True
            eff_a = _effective_prop_schema(ba, k)
            eff_b = _effective_prop_schema(bb, k)
            rem_segs = segs[1:] if (k == next_key and not next_is_list) else ()
            if _schemas_disjoint_on_path(eff_a, eff_b, rem_segs, depth + 1):
                return True

    return False


def _expand_object_branches(s, segs, depth=0, outer_branches=None):
    """Expand combinators of an object schema along receipt path `segs`,
    enforcing pairwise disjointness on every oneOf with >= 2 branches."""
    if not isinstance(s, dict) or depth > 12 or _has_unsupported_keywords(s):
        return []

    base_raw = {k: v for k, v in s.items() if k not in _COMBINATOR_KEYWORDS}
    base = _intersect_schemas(base_raw, {})
    if base is None:
        return []
    if outer_branches is not None:
        branches = _intersect_branch_lists(outer_branches, [base])
        if not branches:
            return []
    else:
        branches = [base]

    if "allOf" in s:
        parts = s["allOf"]
        if not isinstance(parts, list) or not parts:
            return []
        no_oneof = [p for p in parts if not _has_nontrivial_oneof(p)]
        with_oneof = [p for p in parts if _has_nontrivial_oneof(p)]
        for part in no_oneof:
            part_variants = _expand_object_branches(part, segs, depth + 1)
            if not part_variants:
                return []
            branches = _intersect_branch_lists(branches, part_variants)
            if not branches:
                return []
        for part in with_oneof:
            branches = _expand_object_branches(part, segs, depth + 1, outer_branches=branches)
            if not branches:
                return []

    if "anyOf" in s:
        alts = s["anyOf"]
        if not isinstance(alts, list) or not alts:
            return []
        next_branches = []
        for a in alts:
            sub = _expand_object_branches(a, segs, depth + 1, outer_branches=branches)
            if not sub:
                return []
            next_branches.extend(sub)
            if len(next_branches) > _MAX_EXPANDED_BRANCHES:
                return []
        branches = next_branches

    if "oneOf" in s:
        alts = s["oneOf"]
        if not isinstance(alts, list) or not alts:
            return []
        next_branches = []
        for b in branches:
            groups = []
            for a in alts:
                sub = _expand_object_branches(a, segs, depth + 1, outer_branches=[b])
                if not sub:
                    return []
                groups.append(sub)
            if len(groups) >= 2:
                for i in range(len(groups)):
                    for j in range(i + 1, len(groups)):
                        for x in groups[i]:
                            for y in groups[j]:
                                if not _provably_disjoint_branches(x, y, segs, 0):
                                    return []
            for g in groups:
                next_branches.extend(g)
                if len(next_branches) > _MAX_EXPANDED_BRANCHES:
                    return []
        branches = next_branches

    return branches


def _eval_scalar_schema(val, s, depth=0):
    """Evaluate whether concrete scalar value `val` satisfies schema `s`
    including exact oneOf/anyOf/allOf semantics. Returns None on error."""
    if not isinstance(s, dict) or depth > 12 or _has_unsupported_keywords(s):
        return None
    ti = _extract_type_info(s)
    nb = _extract_numeric_bounds(s)
    sb = _extract_string_bounds(s)
    ob = _extract_obj_bounds(s)
    ev = _extract_enum(s)
    if None in (ti, nb, sb, ob, ev):
        return None
    compiled_patterns = []
    if sb[2] and isinstance(val, str):
        try:
            compiled_patterns = [re.compile(p) for p in sb[2]]
        except re.error:
            return None
    if not _value_satisfies(val, ti[0], ti[1], nb[0], nb[1], nb[2], sb[0], sb[1], compiled_patterns, ob[0], ob[1]):
        return False
    if ev[0] and not any(_json_equal(val, e) for e in ev[1]):
        return False
    if "allOf" in s:
        parts = s["allOf"]
        if not isinstance(parts, list) or not parts:
            return None
        for part in parts:
            r = _eval_scalar_schema(val, part, depth + 1)
            if r is None:
                return None
            if not r:
                return False
    if "anyOf" in s:
        alts = s["anyOf"]
        if not isinstance(alts, list) or not alts:
            return None
        matched = False
        for alt in alts:
            r = _eval_scalar_schema(val, alt, depth + 1)
            if r is None:
                return None
            if r:
                matched = True
        if not matched:
            return False
    if "oneOf" in s:
        alts = s["oneOf"]
        if not isinstance(alts, list) or not alts:
            return None
        count = 0
        for alt in alts:
            r = _eval_scalar_schema(val, alt, depth + 1)
            if r is None:
                return None
            if r:
                count += 1
        if count != 1:
            return False
    return True


def _fresh_nonblank_str(length, forbidden):
    """Return a non-blank string of exact `length` (>= 1) not in `forbidden`."""
    for ch in "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789":
        cand = ch * length
        if cand not in forbidden:
            return cand
    prefix = "a" * (length - 1)
    cp = 0x21
    while True:
        ch = chr(cp)
        if not ch.isspace():
            cand = prefix + ch
            if cand not in forbidden:
                return cand
        cp += 1


def _verify_scalar_oneof_exclusivity(schema, branches, want_type):
    """Verify exact oneOf exclusivity for a scalar receipt schema:
    - at least one usable value (positive int / non-blank str) satisfies schema;
    - no alive branch collapses exclusively to unusable values (e.g. only 0 or '');
    - fail-closed if exclusivity cannot be decided (e.g. unbounded pattern or huge period)."""
    if want_type == "integer":
        critical = {0, 1}
        period = 1
        period_too_large = False

        def collect_int(node, depth=0):
            nonlocal period, period_too_large
            if not isinstance(node, dict) or depth > 12 or _has_unsupported_keywords(node):
                return False
            nb = _extract_numeric_bounds(node)
            ev = _extract_enum(node)
            if nb is None or ev is None:
                return False
            low, high, mult = nb
            int_min, int_max = _integer_bounds(low, high, None)
            if int_min is not None:
                critical.add(int_min)
            if int_max is not None:
                critical.add(int_max)
            if mult is not None:
                step = mult.numerator
                if step > _MAX_MULT_PERIOD:
                    period_too_large = True
                else:
                    period = (period // math.gcd(period, step)) * step
                    if period > _MAX_MULT_PERIOD:
                        period_too_large = True
            if ev[0]:
                for v in ev[1]:
                    if isinstance(v, int) and not isinstance(v, bool):
                        critical.add(v)
                    elif isinstance(v, float) and math.isfinite(v) and v.is_integer():
                        critical.add(int(v))
            for comb in _COMBINATOR_KEYWORDS:
                if comb in node:
                    items = node[comb]
                    if not isinstance(items, list) or not items:
                        return False
                    for sub in items:
                        if not collect_int(sub, depth + 1):
                            return False
            return True

        if not collect_int(schema):
            return False

        if period_too_large:
            if not all("enum" in br for br in branches):
                return False
            candidates = sorted({
                int(v) for br in branches for v in br["enum"]
                if not isinstance(v, bool) and _is_finite_number(v) and (isinstance(v, int) or v.is_integer())
            })
        else:
            pts = sorted(critical)
            if len(pts) * period > _MAX_WITNESS_CANDIDATES:
                return False
            cand_set = set()
            for x in range(pts[0] - period, pts[0]):
                cand_set.add(x)
            for p in pts:
                cand_set.add(p)
            for a, b in zip(pts, pts[1:]):
                hi = min(b - 1, a + period)
                for x in range(a + 1, hi + 1):
                    cand_set.add(x)
            for x in range(pts[-1] + 1, pts[-1] + period + 1):
                cand_set.add(x)
            candidates = sorted(cand_set)

        valid = []
        for c in candidates:
            r = _eval_scalar_schema(c, schema)
            if r is None:
                return False
            if r:
                valid.append(c)
        if not any(c >= 1 for c in valid):
            return False
        for br in branches:
            br_valid = []
            for c in valid:
                r = _eval_scalar_schema(c, br)
                if r is None:
                    return False
                if r:
                    br_valid.append(c)
            if br_valid and not any(c >= 1 for c in br_valid):
                return False
        return True

    if want_type == "string":
        critical_lens = {0, 1}
        enum_strs = []
        has_pattern = False

        def collect_str(node, depth=0):
            nonlocal has_pattern
            if not isinstance(node, dict) or depth > 12 or _has_unsupported_keywords(node):
                return False
            sb = _extract_string_bounds(node)
            ev = _extract_enum(node)
            if sb is None or ev is None:
                return False
            min_len, max_len, pats = sb
            if pats:
                has_pattern = True
            if min_len is not None:
                critical_lens.add(min_len)
            if max_len is not None:
                critical_lens.add(max_len)
            if ev[0]:
                for v in ev[1]:
                    if isinstance(v, str):
                        enum_strs.append(v)
                        critical_lens.add(len(v))
            for comb in _COMBINATOR_KEYWORDS:
                if comb in node:
                    items = node[comb]
                    if not isinstance(items, list) or not items:
                        return False
                    for sub in items:
                        if not collect_str(sub, depth + 1):
                            return False
            return True

        if not collect_str(schema):
            return False

        if has_pattern:
            if not all("enum" in br for br in branches):
                return False
            candidates = _dedup_json([v for br in branches for v in br["enum"] if isinstance(v, str)])
        else:
            enum_set = set(enum_strs)
            cand_lens = set()
            for length in critical_lens:
                if length > 0:
                    cand_lens.add(length - 1)
                cand_lens.add(length)
                cand_lens.add(length + 1)
            if len(cand_lens) > _MAX_WITNESS_CANDIDATES:
                return False
            candidates = _dedup_json(enum_strs)
            if "" not in enum_set:
                candidates.append("")
            for length in sorted(cand_lens):
                if length >= 1:
                    candidates.append(_fresh_nonblank_str(length, enum_set))

        valid = []
        for c in candidates:
            r = _eval_scalar_schema(c, schema)
            if r is None:
                return False
            if r:
                valid.append(c)
        if not any(bool(c.strip()) for c in valid):
            return False
        for br in branches:
            br_valid = []
            for c in valid:
                r = _eval_scalar_schema(c, br)
                if r is None:
                    return False
                if r:
                    br_valid.append(c)
            if br_valid and not any(bool(c.strip()) for c in br_valid):
                return False
        return True

    return False


def _is_nullable(schema):
    if not isinstance(schema, dict):
        return True
    if schema.get("nullable") is True or schema.get("x-nullable") is True:
        return True
    t = schema.get("type")
    if isinstance(t, list) and "null" in t:
        return True
    return False


def _is_object_branch(br):
    if not isinstance(br, dict) or _is_nullable(br):
        return False
    t = br.get("type")
    if isinstance(t, list):
        if not t or any(x != "object" for x in t):
            return False
    elif t is not None and t != "object":
        return False
    if "items" in br:
        return False
    return True


def typed_id_schema(schema, want_type):
    """Whether every concrete branch of schema is a non-null scalar of want_type
    ('integer' for receipt.Number, 'string' for string ids such as secret.id)
    and any oneOf satisfies exact exclusivity with a usable receipt value."""
    branches = _expand_variants(schema)
    if not branches:
        return False
    for br in branches:
        if _is_nullable(br):
            return False
        t = br.get("type")
        if isinstance(t, list):
            if not t or any(x != want_type for x in t):
                return False
        elif t != want_type:
            return False
        if want_type == "integer":
            nb = _extract_numeric_bounds(br)
            if nb is None:
                return False
            int_min, int_max = _integer_bounds(*nb)
            if int_min is not None and int_max is not None and int_min > int_max:
                return False
            if int_max is not None and int_max < 1:
                return False
            if "const" in br:
                v = br["const"]
                if isinstance(v, bool) or not _is_finite_number(v) or v < 1 or (isinstance(v, float) and not v.is_integer()):
                    return False
            if "enum" in br:
                vals = br["enum"]
                if not isinstance(vals, list) or not vals or any(
                    isinstance(v, bool) or not _is_finite_number(v) or v < 1 or (isinstance(v, float) and not v.is_integer())
                    for v in vals
                ):
                    return False
        elif want_type == "string":
            sb = _extract_string_bounds(br)
            if sb is None:
                return False
            min_len, max_len, pats = sb
            for p in pats:
                try:
                    re.compile(p)
                except re.error:
                    return False
            if max_len is not None and max_len == 0:
                return False
            if min_len is not None and max_len is not None and min_len > max_len:
                return False
            if "const" in br:
                v = br["const"]
                if not isinstance(v, str) or not v.strip():
                    return False
            if "enum" in br:
                vals = br["enum"]
                if not isinstance(vals, list) or not vals or any(
                    not isinstance(v, str) or not v.strip() for v in vals
                ):
                    return False
        else:
            return False
    if _has_nontrivial_oneof(schema):
        if not _verify_scalar_oneof_exclusivity(schema, branches, want_type):
            return False
    return True


def integer_id_schema(schema):
    """Whether every concrete branch of schema is a non-null positive integer,
    matching receipt.Number(...) (e.g. Secret Manager v2AddVersionResponse.version.id)."""
    return typed_id_schema(schema, "integer")


def walk_all(schema, dotted):
    """Follow `a.b.c` through every oneOf/anyOf/allOf branch of an object schema.
    Returns all leaf schemas if every branch starts at a non-null JSON object
    (never a root array), satisfies object-level oneOf exclusivity, and reaches
    a non-null leaf; or None otherwise."""
    if not isinstance(schema, dict):
        return None
    segs = tuple(dotted.split("."))

    def step(cur, idx, depth=0):
        if depth > 12 or not isinstance(cur, dict):
            return None
        if idx == len(segs):
            leaf_branches = _expand_variants(cur)
            if not leaf_branches or any(_is_nullable(b) for b in leaf_branches):
                return None
            return [cur]
        branches = _expand_object_branches(cur, segs[idx:])
        if not branches:
            return None
        leaves = []
        seg = segs[idx]
        is_list = seg.endswith("[]")
        name = seg[:-2] if is_list else seg
        for br in branches:
            if _is_nullable(br):
                return None
            sub = br
            if name:
                if not _is_object_branch(br):
                    return None
                if isinstance(br.get("maxProperties"), int) and not isinstance(br.get("maxProperties"), bool) and br["maxProperties"] == 0:
                    return None
                props = br.get("properties") or {}
                if name not in props:
                    return None
                sub = props[name]
                if "enum" in br:
                    vals = br["enum"]
                    if not isinstance(vals, list) or not vals or any(
                        not isinstance(v, dict) or name not in v for v in vals
                    ):
                        return None
                    sub = {"allOf": [sub, {"enum": [v[name] for v in vals]}]}
            if is_list:
                sub_branches = _expand_variants(sub)
                if not sub_branches:
                    return None
                for sb in sub_branches:
                    if _is_nullable(sb) or (sb.get("type") != "array" and "items" not in sb):
                        return None
                    got = step(sb.get("items") or {}, idx + 1, depth + 1)
                    if got is None:
                        return None
                    leaves.extend(got)
            else:
                got = step(sub, idx + 1, depth + 1)
                if got is None:
                    return None
                leaves.extend(got)
        return leaves

    return step(schema, 0)


# Explicit create receipt contracts matching Go decoders (receipt.Decode /
# secretID): when a create matches an entry below, every 2xx response must be
# a JSON object whose declared field has the exact scalar type across all
# schema variants. Generic `named` heuristics cannot bypass these checks.
CREATE_RECEIPTS = {
    ("POST", "/v2/version"): ("version.id", "integer"),
    ("POST", "/v2/secret"): ("secret.id", "string"),
}
CREATE_TOOL_RECEIPTS = {
    "secret_add_version": ("version.id", "integer"),
    "secret_create": ("secret.id", "string"),
}


def receipt_contract(req):
    """Return (field_path, want_type) for creates with an explicit typed
    receipt contract, or None for the default id-naming check."""
    method = (req.get("method") or "").upper()
    path = (req.get("path") or "").rstrip("/")
    if (method, path) in CREATE_RECEIPTS:
        return CREATE_RECEIPTS[(method, path)]
    for tool in req.get("creates") or []:
        if tool in CREATE_TOOL_RECEIPTS:
            return CREATE_TOOL_RECEIPTS[tool]
    return None


def receipt_matches(op, req, receipt_field, receipt_type):
    """Whether every 2xx response of op is a JSON object whose receipt_field
    (declared in req['reads']) has type receipt_type on every schema branch."""
    if receipt_field not in (req.get("reads") or []):
        return False
    schemas = success_schemas(op)
    if not schemas:
        return False
    for ss in schemas:
        if ss is None:
            return False
        leaves = walk_all(ss, receipt_field)
        if not leaves or not all(typed_id_schema(s, receipt_type) for s in leaves):
            return False
    return True


def walk(schema, dotted):
    """Follow `a.b[].c` through a schema; return the leaf schema or None.

    A top-level array (the v1.1 VM create answers with a list) is entered
    without an explicit `[]`; oneOf/anyOf alternatives are all tried."""
    cur = schema
    segs = dotted.split(".")
    if isinstance(cur, dict) and cur.get("type") == "array" and not segs[0].startswith("[]"):
        cur = cur.get("items") or {}
    for seg in segs:
        is_list = seg.endswith("[]")
        name = seg[:-2] if is_list else seg
        if name:
            found = None
            for v in variants(cur):
                props, _, _ = merge_schema(v)
                if name in props:
                    found = props[name]
                    break
            if found is None:
                return None
            cur = found
        if is_list:
            if cur.get("type") != "array" and "items" not in cur:
                return None
            cur = cur.get("items") or {}
    return cur


def schema_fields(schema, prefix="", depth=0):
    """Every field path of schema, as `a.b[].c`, with its flags: readOnly,
    deprecated, and mini (a field of an object with no more than id and
    name). A top-level array is entered without `[]`, as walk() does."""
    out = {}
    if not isinstance(schema, dict) or depth > 12 or schema.get("x-recursive"):
        return out
    if depth == 0 and schema.get("type") == "array":
        schema = schema.get("items") or {}
    for v in variants(schema):
        props, _, _ = merge_schema(v)
        mini = depth > 0 and set(props) <= {"id", "name"}
        for name, sub in props.items():
            if not isinstance(sub, dict):
                continue
            path = prefix + name
            inner = sub
            while isinstance(inner, dict) and (inner.get("type") == "array" or "items" in inner) and not inner.get("properties"):
                path += "[]"
                inner = inner.get("items") or {}
            out.setdefault(path, {"readOnly": bool(sub.get("readOnly")), "deprecated": bool(sub.get("deprecated")), "mini": mini})
            for k, meta in schema_fields(inner, path + ".", depth + 1).items():
                out.setdefault(k, meta)
    return out


def request_fields(spec, req):
    """The fields of a request the baseline keeps: the answer of a GET, the
    body of any other method. None when the spec has no such operation."""
    _, _, op = spec.operation(req["method"], req["path"])
    if op is None:
        return None
    schema = success_schema(op) if req["method"] == "GET" else body_schema(op)
    return schema_fields(schema) if schema else {}


def request_key(svc, req):
    return f"{svc['name']} {req['method']} {req['path']}"


# The console fields of a VM (console-field-*): the paths of the VM in
# Compute, the names that read as a console, and the declaration in Go.
VM_PATH_RE = re.compile(r"^/api/v1(\.1)?/vms(/|$)")
CONSOLE_NAME_RE = re.compile(r"console|vnc|spice", re.I)
CONSOLE_DECL_RE = re.compile(r"\bvar\s+consoleFields\s*=\s*\[\]string\{([^}]*)\}")


def console_fields(root):
    """consoleFields of internal/provision outside its tests; None unless it
    is declared exactly once."""
    found = []
    for path in sorted(glob.glob(os.path.join(root, "internal", "provision", "*.go"))):
        if path.endswith("_test.go"):
            continue
        with open(path, encoding="utf-8") as f:
            found += [re.findall(r'"([^"]+)"', m.group(1)) for m in CONSOLE_DECL_RE.finditer(f.read())]
    return found[0] if len(found) == 1 and found[0] else None


def field_name(path):
    """The name of the field a path of schema_fields ends with."""
    return path.replace("[]", "").split(".")[-1]


def console_path(path, declared):
    """Whether path ends with a console field of the list: the baseline of
    the fields does not keep it (variant (a) of D110, finding #1860) and
    field-new does not ask for it — the list declares it, and
    console-field-* hold its name against the spec."""
    return field_name(path) in (declared or [])


def check_console(spec, svc, req, declared):
    """console-field-undeclared of the answer of one request of a VM path of
    Compute, and the names of the fields of that answer."""
    if svc["name"] != "compute" or not VM_PATH_RE.match(req["path"]):
        return [], None
    _, _, op = spec.operation(req["method"], req["path"])
    schema = success_schema(op) if op is not None else None
    fields = schema_fields(schema) if schema else {}
    names, out = set(), []
    for path in sorted(fields):
        name = field_name(path)
        names.add(name)
        if CONSOLE_NAME_RE.search(name) and name not in (declared or []):
            out.append(["error", f"console-field-undeclared:{path}",
                        f"поле ответа `{path}` по имени — консоль ВМ, но его нет в provision.consoleFields: evo не скроет его значение — добавить в перечень"])
    return out, names


TIME_RE = re.compile(r"(_at|At)$")
DISPLAY_RE = re.compile(r"^display[_A-Z]")


def ignored_field(path, meta, body):
    last = path.rstrip("[]").split(".")[-1].rstrip("[]")
    return (meta["deprecated"] or meta["mini"] or (body and meta["readOnly"])
            or bool(TIME_RE.search(last)) or bool(DISPLAY_RE.match(last)))


def check_fields(svc, req, current, baseline, declared=None):
    """field-new / field-gone / field-baseline-missing of one request."""
    out = []
    key = request_key(svc, req)
    if current is None:
        return out
    if key not in baseline:
        out.append(["warn", "field-baseline-missing", "у запроса нет эталона полей — обновите его (--update-fields)"])
        return out
    known = set(baseline[key])
    used = set(req.get("reads", [])) | set(req.get("body", []))
    body = req["method"] != "GET"
    reported = []
    for path in sorted(current):
        if path in known:
            continue
        if any(path.startswith(r + ".") or path.startswith(r + "[]") for r in reported):
            continue
        if path in used or any(u.startswith(path + ".") or u.startswith(path + "[]") for u in used):
            continue
        if ignored_field(path, current[path], body) or console_path(path, declared):
            continue
        reported.append(path)
        where = "тела запроса" if body else "ответа"
        out.append(["error", f"field-new:{path}",
                    f"новое поле {where} `{path}` после прошлого эталона: evo его не {'шлёт' if body else 'читает'} — прочитать или объявить accepted с причиной"])
    for path in sorted(known - set(current)):
        out.append(["info", f"field-gone:{path}", f"поля `{path}` в спецификации больше нет"])
    return out


def spec_enum(spec, name):
    """The enum of a key of the states: a schema, or a field of a schema.

    Names of schemas have dots of their own (cloudru.dbaas.kafka.v1.Cluster),
    so the whole name is tried as a schema first, then all but the last part
    as the schema and the last as its field. None when it is not there.
    """
    schemas = (spec.doc.get("components") or {}).get("schemas") or spec.doc.get("definitions") or {}

    def enum_of(node):
        node = spec.resolve(node)
        for _ in range(4):
            if not isinstance(node, dict):
                return None
            if isinstance(node.get("enum"), list):
                return list(node["enum"])
            # A field that wraps its enum: an array of it, or allOf of one.
            inner = [node.get("items")] if node.get("type") == "array" else list(node.get("allOf") or [])
            node = next((n for n in inner if isinstance(n, dict)), None)
        return None

    if name in schemas:
        return enum_of(schemas[name])
    schema, _, field = name.rpartition(".")
    if schema in schemas:
        props = merge_schema(spec.resolve(schemas[schema]))[0]
        if field in props:
            return enum_of(props[field])
    return None


def check_states(states, spec_of):
    """state-new / state-gone / state-enum-missing of every enum of the file.

    spec_of gives the Spec of a service of the contract, or None. Returns the
    rows (key, level, id, text) and the enums as the specs have them now.
    """
    rows, fresh = [], {}
    for key in sorted(states):
        svc, _, name = key.partition(":")
        spec = spec_of(svc)
        if spec is None:
            fresh[key] = states[key]
            rows.append((key, "error", "state-spec-missing", f"сервиса `{svc}` нет в описи или нет его спецификации"))
            continue
        current = spec_enum(spec, name)
        if current is None:
            fresh[key] = states[key]
            rows.append((key, "error", "state-enum-missing",
                         f"перечня `{name}` в спецификации нет: схему переименовали или перенесли — поправьте ключ"))
            continue
        fresh[key] = current
        clean = True
        for st in current:
            if st not in states[key]:
                clean = False
                rows.append((key, "error", f"state-new:{st}",
                             f"новое состояние `{st}`: мир его не несёт — обновите перечень (--update-states) и допишите строку мира"))
        for st in states[key]:
            if st not in current:
                clean = False
                rows.append((key, "info", f"state-gone:{st}", f"состояния `{st}` в спецификации больше нет"))
        if clean:
            rows.append((key, "ok", "", ""))
    return rows, fresh


def param_schema(p):
    return p.get("schema") or {k: p[k] for k in ("type", "enum", "maximum", "default") if k in p}


def check_request(spec, req):
    out = []  # (level, id, text)

    def add(level, fid, text):
        out.append([level, fid, text])

    method, path = req["method"], req["path"]
    p, item, op = spec.operation(method, path)
    if p is None:
        add("error", "path-missing", f"путь {path} отсутствует в спецификации")
        return out
    if op is None:
        have = [m.upper() for m in item if m in METHODS]
        add("error", "method-missing", f"метод {method} не описан для {p} (есть: {', '.join(have)})")
        return out
    if p != path:
        add("info", "path-param-name", f"в спецификации путь записан как {p}")
    if op.get("deprecated"):
        add("warn", "deprecated", "операция помечена deprecated")

    # --- query ---
    declared = {q["name"]: q for q in op["_params"] if q.get("in") == "query"}
    sent = {}
    for q in req.get("query", []):
        name, _, val = q.partition("=")
        sent[name] = val
    for name, q in declared.items():
        if q.get("required") and name not in sent:
            add("error", f"query-required:{name}", f"обязательный query-параметр `{name}` не передаётся")
    for name, val in sent.items():
        if name not in declared:
            add("warn", f"query-unknown:{name}", f"query-параметр `{name}` не описан в спецификации")
            continue
        sch = param_schema(declared[name])
        if val.lstrip("-").isdigit() and "maximum" in sch and int(val) > sch["maximum"]:
            add("error", f"query-max:{name}", f"`{name}={val}` больше максимума {sch['maximum']}")
        if sch.get("enum") and val and val not in [str(e) for e in sch["enum"]]:
            add("error", f"query-enum:{name}", f"`{name}={val}` вне enum {sch['enum']}")
    if "limit" in declared or "pageSize" in declared or "page_size" in declared or "pageToken" in declared or "page_token" in declared:
        if not req.get("paginates"):
            add("info", "pagination", "ответ постраничный; код читает только первую страницу")

    # --- body ---
    body_sent = req.get("body")
    bs = body_schema(op)
    if body_sent is not None:
        if bs is None:
            add("warn", "body-undeclared", "тело запроса не описано в спецификации")
        else:
            if bs.get("type") == "array":
                bs = bs.get("items") or {}
            props, required, addl = merge_schema(bs)
            sent_top = {f.split(".")[0].rstrip("[]") for f in body_sent}
            for f in required:
                if f not in sent_top:
                    add("error", f"body-required:{f}", f"обязательное поле тела `{f}` не передаётся")
            # One level down: required sub-fields of every object the code sends.
            for top in sorted(sent_top):
                sub = walk(bs, top)
                if not isinstance(sub, dict):
                    continue
                if sub.get("type") == "array":
                    sub = sub.get("items") or {}
                    sent_sub = {f.split(".")[1].rstrip("[]") for f in body_sent if f.startswith(top + "[].") }
                else:
                    sent_sub = {f.split(".")[1].rstrip("[]") for f in body_sent if f.startswith(top + ".")}
                if not sent_sub:
                    continue
                for v in variants(sub):
                    _, sub_req, _ = merge_schema(v)
                    for f in sorted(sub_req):
                        if f not in sent_sub:
                            add("error", f"body-required:{top}.{f}", f"обязательное поле тела `{top}.{f}` не передаётся")
                    break
            for f in body_sent:
                base = f.split(".")[0].rstrip("[]")
                if base not in props:
                    level = "error" if addl is False else "warn"
                    add(level, f"body-unknown:{base}",
                        f"поле тела `{base}` не описано" + (" (additionalProperties: false)" if addl is False else ""))
                elif "." in f or "[]" in f:
                    if walk(bs, f) is None:
                        add("warn", f"body-unknown:{f}", f"поле тела `{f}` не описано")
    elif bs is not None and (op.get("requestBody") or {}).get("required"):
        props, required, _ = merge_schema(bs)
        if required:
            add("error", "body-missing", f"спецификация требует тело с полями {sorted(required)}")

    # --- a create whose answer does not name what it made ---
    # The repeat of a create is safe by the id its answer gives (createdIDs).
    # An answer with no id, and an action on another resource — whose answer
    # is that resource — leave the call to find what it made by a list, and
    # a request the platform took whose resource is not listed yet invites a
    # second one (backup_restore, #1580). Such a request says what holds its
    # repeat: "accepted" with the test, or why a second is not made.
    if req.get("creates") and method != "GET":
        contract = receipt_contract(req)
        if re.search(r"/\{[^}]+\}/action$", path):
            add("error", "create-answer-no-id",
                "создание — действие над другим ресурсом: ответ называет его, а не созданное; повтор принятого запроса, "
                "ресурс которого ещё не в списке, шлёт второй — объявите в accepted тест, который это держит")
        elif contract is not None:
            receipt_field, receipt_type = contract
            if not receipt_matches(op, req, receipt_field, receipt_type):
                add("error", "create-answer-no-id",
                    f"ответ создания не несёт квитанцию `{receipt_field}` типа {receipt_type} в каждом успешном объекте: "
                    "повтор принятого запроса, ресурс которого ещё не в списке, шлёт второй — объявите в accepted тест, "
                    "который это держит, либо почему второй не создаётся")
        else:
            ss = success_schema(op)
            fields = set(schema_fields(ss)) if ss else set()
            top = {f for f in fields if "." not in f and "[" not in f}
            named = "id" in top or (len(top) == 1 and next(iter(top)) + ".id" in fields)
            if not named:
                add("error", "create-answer-no-id",
                    "ответ создания не несёт id созданного: повтор принятого запроса, ресурс которого ещё не в списке, "
                    "шлёт второй — объявите в accepted тест, который это держит, либо почему второй не создаётся")

    # --- fields of impact (CLAUDE.md §6, axis 4): each is a field of the body ---
    impact = req.get("impact") or {}
    if impact and bs is not None:
        for f in sorted(impact):
            if walk(bs, f) is None:
                add("error", f"impact-unknown:{f}", f"поле влияния `{f}` не описано в теле запроса — опечатка или поле убрали")

    # --- response fields read ---
    rs = success_schema(op)
    for f in req.get("reads", []):
        if rs is None:
            add("warn", "response-undeclared", "успешный ответ не описан в спецификации")
            break
        if walk(rs, f) is None:
            add("warn", f"read-unknown:{f}", f"код читает поле ответа `{f}`, которого нет в спецификации")

    # --- enums the code relies on ---
    for field, values in (req.get("enums") or {}).items():
        leaf = walk(rs or {}, field) if rs else None
        enum = (leaf or {}).get("enum")
        if not enum:
            add("info", f"enum-undeclared:{field}", f"для `{field}` спецификация не задаёт enum")
            continue
        missing = [v for v in values if v not in enum]
        if missing:
            add("warn", f"enum-unknown:{field}", f"код ждёт значения {missing} в `{field}`, в спецификации их нет (enum: {enum})")

    # --- statuses handled ---
    documented = {str(c) for c in (op.get("responses") or {})}
    for st in req.get("statuses", []):
        if str(st) not in documented:
            add("info", f"status-undocumented:{st}", f"код обрабатывает HTTP {st}, спецификация его не описывает")
    return out


# --- code coverage: every request the Go code makes is in the contract ---
#
# The contract is written by hand, so a request added to the code without an
# entry was never checked against a spec. code_sites() reads the string
# literals of internal/**/*.go (tests excluded) that look like API paths —
# "/api/…", "/v1/…", "/v2/…", "/v3/…", "/events/…" or an https URL on
# *.cloud.ru — with the `"lit" + expr + "lit"` chain that follows them, and
# check_coverage() reports each one that no request of the contract has
# (`error`, fails the run). A literal that is no request, or a template whose
# segment is chosen at run time, is listed in the contract's "code_coverage":
# "ignore" (with a reason) or "expand" (the concrete paths it stands for,
# each of which must then be in the contract).

CODE_PREFIXES = ("/api/", "/v1/", "/v2/", "/v3/", "/events/")
CLOUD_URL_RE = re.compile(r"^https://([a-z0-9-]+\.)*cloud\.ru(/|$|\?)")
HTTP_METHOD_RE = re.compile(r"\bhttp\.Method(Get|Post|Put|Patch|Delete)\b")
# Helpers of the clients that always GET (dns/dbaas getList/getObject, mk8s
# pages, compute listAll/listRaw/listProjectScoped, tools adminGET).
GET_HELPER_RE = re.compile(r"\b(getList|getObject|pages|listRaw|listProjectScoped|listAll|adminGET)\s*(\[[^\]]*\])?\s*\(")
PATH_HELPER_RE = re.compile(r'^func (\w+)\([^)]*\) string \{ return ("(?:/api/|/v[0-9]/|/events/)[^\n]*?) \}$', re.M)
FMT_VERB_RE = re.compile(r"%[-+# 0-9.]*[sdvq]")
HOLE = "\x00"  # a non-literal operand of a concatenation


def go_tokens(src):
    """A minimal Go lexer: yields (kind, value, offset) with kind str, nl,
    id or op; comments are skipped (a multi-line one counts as a newline)."""
    i, n = 0, len(src)
    while i < n:
        c = src[i]
        if c == "\n":
            yield ("nl", c, i)
            i += 1
        elif c in " \t\r":
            i += 1
        elif src.startswith("//", i):
            j = src.find("\n", i)
            i = n if j < 0 else j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            j = n if j < 0 else j + 2
            if "\n" in src[i:j]:
                yield ("nl", "\n", i)
            i = j
        elif c == '"':
            j = i + 1
            while j < n and src[j] not in '"\n':
                j += 2 if src[j] == "\\" else 1
            yield ("str", src[i + 1:j], i)
            i = j + 1
        elif c == "`":
            j = src.find("`", i + 1)
            j = n if j < 0 else j
            yield ("str", src[i + 1:j], i)
            i = j + 1
        elif c == "'":
            j = i + 1
            while j < n and src[j] not in "'\n":
                j += 2 if src[j] == "\\" else 1
            yield ("op", "rune", i)
            i = j + 1
        elif c.isalnum() or c == "_":
            j = i
            while j < n and (src[j].isalnum() or src[j] == "_"):
                j += 1
            yield ("id", src[i:j], i)
            i = j
        else:
            yield ("op", c, i)
            i += 1


def skip_call(toks, k):
    """Index after the balanced (...) that starts at toks[k]."""
    depth = 0
    while k < len(toks):
        if toks[k][:2] == ("op", "("):
            depth += 1
        elif toks[k][:2] == ("op", ")"):
            depth -= 1
            if depth == 0:
                return k + 1
        k += 1
    return k


def concat_chain(toks, k, head=None):
    """The text of `"lit" + expr + "lit"…` starting at toks[k], a non-literal
    operand replaced by HOLE; returns (text, index of the token after it).
    With head, the chain starts with that text and toks[k] is the token
    after it (a call of a path helper)."""
    if head is None:
        parts = [toks[k][1]]
        k += 1
    else:
        parts = [head]
    while k < len(toks) and toks[k][:2] == ("op", "+"):
        k += 1
        while k < len(toks) and toks[k][0] == "nl":
            k += 1
        if k < len(toks) and toks[k][0] == "str":
            parts.append(toks[k][1])
            k += 1
            continue
        depth = 0
        while k < len(toks):
            kind, v, _ = toks[k]
            if kind == "op" and v in "([{":
                depth += 1
            elif kind == "op" and v in ")]}":
                if depth == 0:
                    break
                depth -= 1
            elif depth == 0 and (kind == "nl" or (kind == "op" and v in "+,;")):
                break
            k += 1
        parts.append(HOLE)
    return "".join(parts), k


def path_key(p):
    """Compare form of a path: no query, every parameter ({name}, %s, a
    concatenated value) as {}."""
    p = p.split("?", 1)[0]
    p = FMT_VERB_RE.sub("{}", p)
    p = re.sub(r"\{[^}]*\}", "{}", p)
    return p.replace(HOLE, "{}")


# Packages that serve the API instead of calling it: fake servers of the
# test worlds, imported only by tests. Their path literals are routes, not
# requests of evo. One list with the deadcode step of ci.yml:
# scripts/fake-servers.json (TestFakeServers_OnlyTestsImport).
FAKE_SERVERS = {
    k: v
    for k, v in json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "fake-servers.json"), encoding="utf-8")).items()
    if not k.startswith("_")
}


def code_sites(root):
    """Every API path literal of the Go code: file, line, path, host and the
    method when it is cheap to tell — http.MethodX in the statement, a GET
    helper in it, or the only http.MethodX of the rest of the function."""
    out = []
    base = os.path.join(root, "internal")
    for dirpath, dirs, files in os.walk(base):
        dirs.sort()
        for fn in sorted(files):
            if not fn.endswith(".go") or fn.endswith("_test.go"):
                continue
            full = os.path.join(dirpath, fn)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            if rel.rsplit("/", 1)[0] in FAKE_SERVERS:
                continue
            src = open(full, encoding="utf-8").read()
            lines = src.split("\n")
            toks = list(go_tokens(src))
            # One-line path helpers, `func certPath(id string) string {
            # return "/v1/certificate/" + url.PathEscape(id) }`: their calls
            # start a path too (certPath(id)+":renew"), the literal in the
            # helper itself is no request.
            helpers = {}
            for m in PATH_HELPER_RE.finditer(src):
                htoks = list(go_tokens(m.group(2)))
                helpers[m.group(1)] = concat_chain(htoks, 0)[0]
            k = 0
            while k < len(toks):
                kind, val, off = toks[k]
                if kind == "id" and val in helpers and k + 1 < len(toks) and toks[k + 1][:2] == ("op", "(") \
                        and not (k > 0 and toks[k - 1][:2] == ("id", "func")):
                    text, end = concat_chain(toks, skip_call(toks, k + 1), head=helpers[val])
                    is_url = False
                elif kind == "str" and (val.startswith(CODE_PREFIXES) or CLOUD_URL_RE.match(val)):
                    if any(PATH_HELPER_RE.match(ln) for ln in lines[src.count("\n", 0, off):][:1]):
                        k += 1
                        continue
                    text, end = concat_chain(toks, k)
                    is_url = CLOUD_URL_RE.match(val) is not None
                else:
                    k += 1
                    continue
                host = ""
                if is_url:
                    host = re.split(r"[/?]", val[len("https://"):], maxsplit=1)[0]
                    text = text[len("https://") + len(host):]
                    if not text.split("?", 1)[0].strip("/"):
                        k = end  # a base URL, not a request
                        continue
                first = src.count("\n", 0, off) + 1
                last = src.count("\n", 0, toks[end - 1][2]) + 1
                stmt = "\n".join(lines[first - 1:last])
                method = None
                found = set(HTTP_METHOD_RE.findall(stmt))
                if len(found) == 1:
                    method = found.pop().upper()
                elif not found and GET_HELPER_RE.search(stmt):
                    method = "GET"
                elif not found and lines[first - 1].startswith("\t"):
                    rest = []
                    for ln in lines[last:]:
                        if ln.startswith("}"):
                            break
                        rest.append(ln)
                    found = set(HTTP_METHOD_RE.findall("\n".join(rest)))
                    if len(found) == 1:
                        method = found.pop().upper()
                out.append({"file": rel, "line": first, "host": host,
                            "raw": text.replace(HOLE, "{…}"), "path": path_key(text), "method": method})
                k = end
    return out


def check_coverage(contract, root):
    """Rows (service, where, code, level, id, text) of the coverage check, and
    the code sites of each contract request: {(method, path_key): [file:line]}."""
    cov = contract.get("code_coverage") or {}
    known = {}
    for svc in contract["services"]:
        for req in svc["requests"]:
            known.setdefault((req["method"], path_key(req["path"])), []).append(svc["name"])
    known_paths = {p for _, p in known}
    used = {}
    rows = []

    def rule_for(site, rules):
        for r in rules:
            if fnmatch.fnmatch(site["file"], r["file"]) and path_key(r["path"]) == site["path"] \
                    and (not r.get("method") or r["method"] == site["method"]):
                return r
        return None

    for site in code_sites(root):
        where = f"{site['file']}:{site['line']}"
        shown = (site["method"] or "?") + " " + (("https://" + site["host"]) if site["host"] else "") + site["raw"]
        if rule_for(site, cov.get("ignore") or []):
            continue
        exp = rule_for(site, cov.get("expand") or [])
        paths = [path_key(p) for p in exp["to"]] if exp else [site["path"]]
        for p in paths:
            if site["method"]:
                hit = (site["method"], p) in known
                if hit:
                    used.setdefault((site["method"], p), []).append(where)
            else:
                hit = p in known_paths
                for key in known:
                    if key[1] == p:
                        used.setdefault(key, []).append(where)
            if not hit:
                what = f"{site['method']} {p}" if site["method"] else p
                rows.append(("code", shown, where, "error", "code-uncovered",
                             f"код обращается к {what}, а в описи такого запроса нет — добавьте его в scripts/api-contract.json "
                             "(или в code_coverage.ignore/expand с причиной)"))
    return rows, used


def check_code_ref(req, used):
    """Findings on how the request is tied to the code: no call site found
    (a stale entry?), or a "code" reference that points elsewhere."""
    sites = used.get((req["method"], path_key(req["path"])), [])
    if not sites:
        return [["warn", "contract-unused", "в коде не найден запрос с таким путём и методом — запись устарела?"]]
    ref = req.get("code", "")
    if ref and ref not in sites and not any(ref.split(":")[0] == s.split(":")[0] for s in sites):
        return [["info", "code-ref", f"ссылка code={ref} не указывает на вызов; вызовы: {', '.join(sorted(set(sites)))}"]]
    if ref and ref not in sites:
        return [["info", "code-ref", f"строка в code={ref} устарела; вызовы: {', '.join(sorted(set(sites)))}"]]
    return []


FIELDS_COMMENT = ("Эталон полей спецификаций Cloud.ru для храповика field-new (scripts/api-contract-check.py): "
                  "по каждому запросу описи — пути полей ответа GET или тела запроса, только имена. "
                  "Обновляется флагом --update-fields, когда новые поля прочитаны или объявлены accepted.")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--specs", default=".cache/cloudru-specs")
    ap.add_argument("--contract", default=os.path.join(os.path.dirname(__file__), "api-contract.json"))
    ap.add_argument("--root", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir),
                    help="repository root whose internal/**/*.go is checked for requests missing from the contract")
    ap.add_argument("--code-only", action="store_true",
                    help="only check that every request of the code is in the contract (no specs needed)")
    ap.add_argument("--markdown", action="store_true", help="print a markdown table instead of plain lines")
    ap.add_argument("--fields", default=os.path.join(os.path.dirname(__file__), "api-contract-fields.json"),
                    help="the baseline of the fields of the specs (field-new)")
    ap.add_argument("--update-fields", action="store_true", help="rewrite the baseline of the fields from the specs")
    ap.add_argument("--states", default=os.path.join(os.path.dirname(__file__), "api-contract-states.json"),
                    help="the states of the resources as the specs write them (state-new)")
    ap.add_argument("--update-states", action="store_true", help="rewrite the states from the specs")
    args = ap.parse_args()
    try:
        baseline_doc = json.load(open(args.fields, encoding="utf-8"))
    except FileNotFoundError:
        baseline_doc = {}
    baseline = baseline_doc.get("requests") or {}
    fresh = {}

    contract = json.load(open(args.contract, encoding="utf-8"))
    rows, used = check_coverage(contract, args.root)
    failed = sum(1 for r in rows if r[3] == "error")

    def emit(svc, req, findings):
        nonlocal failed
        accepted = req.get("accepted") or {}
        where = f"{req['method']} {req['path']}"
        if not findings:
            rows.append((svc["name"], where, req.get("code", ""), "ok", "", ""))
        for level, fid, text in findings:
            if fid in accepted or any(fnmatch.fnmatch(fid, a) for a in accepted):
                why = accepted.get(fid) or next(v for a, v in accepted.items() if fnmatch.fnmatch(fid, a))
                rows.append((svc["name"], where, req.get("code", ""), "accepted", fid, f"{text} — принято: {why}"))
                continue
            if level == "error":
                failed += 1
            rows.append((svc["name"], where, req.get("code", ""), level, fid, text))

    specs = {}
    declared = console_fields(args.root)
    console_names = None  # the fields of the answers of the VM paths
    for svc in contract["services"]:
        if args.code_only:
            for req in svc["requests"]:
                emit(svc, req, check_code_ref(req, used))
            continue
        files = sorted(glob.glob(os.path.join(args.specs, svc["spec"])))
        if not files:
            rows.append((svc["name"], "—", "—", "error", "spec-missing", f"нет файла спецификации {svc['spec']}"))
            failed += 1
            continue
        spec = specs[svc["name"]] = Spec(files[0])
        for req in svc["requests"]:
            current = request_fields(spec, req)
            # No operation in the spec (path-missing): an empty baseline, so
            # the operation's fields are new once the spec has it.
            fresh[request_key(svc, req)] = sorted(p for p in (current or {}) if not console_path(p, declared))
            fields = [] if args.update_fields else check_fields(svc, req, current, baseline, declared)
            console, names = check_console(spec, svc, req, declared)
            if names is not None:
                console_names = (console_names or set()) | names
            emit(svc, req, check_code_ref(req, used) + check_request(spec, req) + fields + console)

    if console_names is not None:
        if declared is None:
            rows.append(("compute", "—", "internal/provision", "error", "console-fields-missing",
                         "перечень полей консоли ВМ `consoleFields` не объявлен ровно один раз в internal/provision вне тестов"))
            failed += 1
        for name in sorted(set(declared or []) - console_names):
            rows.append(("compute", "—", "internal/provision", "error", f"console-field-gone:{name}",
                         f"поля `{name}` перечня consoleFields нет ни в одном ответе путей ВМ спецификации: имя разошлось — новое evo не скроет"))
            failed += 1

    if args.update_fields and not args.code_only:
        doc = {"_comment": baseline_doc.get("_comment") or FIELDS_COMMENT, "requests": dict(sorted(fresh.items()))}
        with open(args.fields, "w", encoding="utf-8") as f:
            json.dump(doc, f, ensure_ascii=False, indent=1)
            f.write("\n")
        print(f"эталон полей: {len(fresh)} запросов → {args.fields}", file=sys.stderr)

    if not args.code_only:
        try:
            states_doc = json.load(open(args.states, encoding="utf-8"))
        except FileNotFoundError:
            states_doc = {}
        found, current = check_states(states_doc.get("states") or {}, specs.get)
        for key, level, fid, text in found:
            if args.update_states and fid.startswith(("state-new:", "state-gone:")):
                continue
            if level == "error":
                failed += 1
            rows.append((key.partition(":")[0], key.partition(":")[2], os.path.basename(args.states), level, fid, text))
        if args.update_states:
            states_doc["states"] = current
            with open(args.states, "w", encoding="utf-8") as f:
                json.dump(states_doc, f, ensure_ascii=False, indent=1)
                f.write("\n")
            print(f"состояния: {len(current)} перечней → {args.states}", file=sys.stderr)

    if args.markdown:
        print("| сервис | запрос | код | уровень | проверка | детали |")
        print("|---|---|---|---|---|---|")
        for r in rows:
            print("| " + " | ".join(str(c).replace("|", "\\|") for c in r) + " |")
    else:
        for r in rows:
            print(f"[{r[3]:8}] {r[0]:12} {r[1]:60} {r[4]:28} {r[5]}  ({r[2]})")
    counts = {}
    for r in rows:
        counts[r[3]] = counts.get(r[3], 0) + 1
    print(f"\n{len(rows)} строк: " + ", ".join(f"{k}={v}" for k, v in sorted(counts.items())), file=sys.stderr)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
