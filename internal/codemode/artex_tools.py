# SPDX-FileCopyrightText: 2026 Dinko Korunic
# SPDX-License-Identifier: MIT

"""ARTEX tool stubs (generated per round by artex-claude-code-bridge).

Calling a function here does NOT execute anything. Each call is validated
against the tool's JSON Schema and queued; ARTEX executes the queued calls in
its own sandbox (scope gate, approvals, recording proxy) after this round and
returns the real results in the next round.
"""

import json
import os

_DIR = os.path.dirname(os.path.abspath(__file__))
_CALLS = os.path.join(_DIR, "calls.jsonl")

with open(os.path.join(_DIR, "tools.json"), encoding="utf-8") as _f:
    _TOOLS = json.load(_f)


class ArtexArgError(TypeError):
    """Raised when a tool call does not match the tool's JSON Schema."""


_TYPES = {
    "string": str,
    "integer": int,
    "number": (int, float),
    "boolean": bool,
    "array": list,
    "object": dict,
    "null": type(None),
}


def _type_ok(v, t):
    py = _TYPES.get(t)
    if py is None:
        return True
    if isinstance(v, bool) and t in ("integer", "number"):
        return False
    return isinstance(v, py)


def _check(v, s, path):
    if not isinstance(s, dict):
        return
    for alt in s.get("allOf") or []:
        _check(v, alt, path)
    for key in ("anyOf", "oneOf"):
        if key in s:
            errs = []
            for alt in s[key]:
                try:
                    _check(v, alt, path)
                    break
                except ArtexArgError as e:
                    errs.append(str(e))
            else:
                raise ArtexArgError(f"{path}: matches none of {key}: {errs}")
    t = s.get("type")
    if t is not None:
        ts = t if isinstance(t, list) else [t]
        if not any(_type_ok(v, x) for x in ts):
            raise ArtexArgError(f"{path}: expected {t}, got {type(v).__name__} {v!r:.80}")
    if "enum" in s and v not in s["enum"]:
        raise ArtexArgError(f"{path}: {v!r:.80} not one of {s['enum']}")
    if "const" in s and v != s["const"]:
        raise ArtexArgError(f"{path}: must be {s['const']!r:.80}, got {v!r:.80}")
    if isinstance(v, dict):
        props = s.get("properties") or {}
        for r in s.get("required") or []:
            if r not in v:
                raise ArtexArgError(f"{path}: missing required field {r!r}; allowed fields: {sorted(props)}")
        # Deliberately stricter than JSON Schema, whose default allows extra
        # properties: an unknown field is almost always a guessed argument name
        # (e.g. "value" for "domain"), which the tool would silently ignore.
        # Failing loudly lets the model fix the call in the same round. An
        # explicit "additionalProperties": true is honoured, a schema there
        # validates the extra fields, and an explicit false is strict even
        # for a tool without properties.
        extra = s.get("additionalProperties")
        strict = extra is False or (bool(props) and extra is None)
        for k, x in v.items():
            if k in props:
                _check(x, props[k], f"{path}.{k}")
            elif strict:
                raise ArtexArgError(f"{path}: unknown field {k!r}; allowed fields: {sorted(props)}")
            elif isinstance(extra, dict):
                _check(x, extra, f"{path}.{k}")
    if isinstance(v, list) and isinstance(s.get("items"), dict):
        for i, x in enumerate(v):
            _check(x, s["items"], f"{path}[{i}]")


def _make(tool):
    params = tool.get("parameters")
    schema = dict(params) if isinstance(params, dict) else {}
    schema.setdefault("type", "object")
    name = tool["name"]

    def fn(*args, **kwargs):
        if args:
            if len(args) == 1 and isinstance(args[0], dict) and not kwargs:
                kwargs = args[0]
            else:
                raise ArtexArgError(f"{name}: pass arguments as keywords, e.g. {tool['pyname']}(field=value)")
        _check(kwargs, schema, name)
        try:
            # allow_nan=False: NaN/Infinity aren't JSON, and the bridge would
            # silently drop the line while the model thinks the call is queued.
            line = json.dumps({"name": name, "arguments": kwargs}, allow_nan=False)
        except (TypeError, ValueError) as e:
            raise ArtexArgError(f"{name}: arguments are not JSON-serialisable: {e}") from None
        with open(_CALLS, "a", encoding="utf-8") as f:
            f.write(line + "\n")
        return f"[queued: {name} runs in ARTEX after this round; its real result arrives next round]"

    fn.__name__ = tool["pyname"]
    fn.__doc__ = tool.get("description")
    return fn


# Tool functions live in their own table, not in this module's globals, so a
# tool named like a builtin or helper (open, isinstance, json) can't shadow
# what the stubs themselves use. Module attribute lookup falls back to
# __getattr__ (PEP 562), so artex_tools.<pyname> and from-imports still work.
_FUNCS = {_t["pyname"]: _make(_t) for _t in _TOOLS}
__all__ = sorted(_FUNCS)


def __getattr__(name):
    try:
        return _FUNCS[name]
    except KeyError:
        raise AttributeError(f"artex_tools has no tool {name!r}; available: {__all__}") from None


def __dir__():
    return sorted(set(globals()) | set(_FUNCS))
