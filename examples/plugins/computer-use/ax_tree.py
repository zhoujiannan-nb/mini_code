# -*- coding: utf-8 -*-
"""Windows UI Automation (UIA) accessibility tree helpers for Omni.

The screenshot tools (omni_look / omni_act) answer "where do I click?" but
cost an image in the model context and require pixel geometry.  Many desktop
tasks are better served by the accessibility tree: a compact text listing of
controls and a direct ``invoke`` / ``set_value`` on one element, without any
mouse movement or foreground switch.

Design constraints:

* UIA COM objects are thread-affine and must not be stored between HTTP
  requests.  A snapshot keeps only plain data (child-index path, runtime id,
  control type, text).  Every action re-resolves the control from the hwnd in
  its own UIA thread context and validates the runtime id; if the UI changed
  in between the call fails with ``ELEMENT_STALE`` instead of acting on a
  different control.
* The tree is bounded (max_depth / max_elements) so a wide Chromium window
  cannot blow up the model context or the capture latency.
* Everything here is read/act only through UIA patterns.  No SendInput, no
  SetCursorPos, no foreground activation.
"""
from __future__ import annotations

import json
import time
import uuid
from contextlib import contextmanager
from typing import Any

# UIA pattern ids (stable across Windows versions).  Hard-coded so the pure
# tree/action logic can be unit tested with fake controls without importing
# the COM wrapper.
PATTERN_IDS = {
    "InvokePattern": 10000,
    "SelectionPattern": 10001,
    "ValuePattern": 10002,
    "RangeValuePattern": 10003,
    "ScrollPattern": 10004,
    "ExpandCollapsePattern": 10005,
    "SelectionItemPattern": 10010,
    "TogglePattern": 10015,
    "LegacyIAccessiblePattern": 10018,
}

DEFAULT_MAX_DEPTH = 6
DEFAULT_MAX_ELEMENTS = 150
MAX_DEPTH_LIMIT = 12
MAX_ELEMENTS_LIMIT = 400
MAX_NAME_CHARS = 120


class ElementStale(Exception):
    """The element at the snapshot path no longer matches the snapshot."""


class ActionUnsupported(Exception):
    """The control exposes no pattern that can perform the requested action."""


class ActionFailed(Exception):
    """A matching pattern existed but the UIA call itself failed."""


def _hwnd_alive(hwnd: int) -> bool:
    """Best-effort check so a closed window is reported as WINDOW_GONE.

    ControlFromHandle on a destroyed hwnd can raise a COMError instead of
    returning None; checking IsWindow first gives the model an actionable
    error code instead of a raw COM exception.
    """
    try:
        import win32gui
        return bool(win32gui.IsWindow(int(hwnd)))
    except Exception:
        try:
            import ctypes
            from ctypes import wintypes
            u = ctypes.windll.user32
            u.IsWindow.argtypes = [wintypes.HWND]
            u.IsWindow.restype = wintypes.BOOL
            return bool(u.IsWindow(wintypes.HWND(int(hwnd))))
        except Exception:
            return True


def _import_uia():
    try:
        import uiautomation as auto  # type: ignore
    except Exception:
        return None
    return auto


@contextmanager
def _uia_thread(auto):
    init = getattr(auto, "UIAutomationInitializerInThread", None)
    if init is None:
        yield
        return
    with init():
        yield


# ---------------------------------------------------------------------------
# Reading controls: every attribute read is defensive because a control can
# disappear or throw mid-walk on a live desktop.
# ---------------------------------------------------------------------------
def _safe_attr(control: Any, name: str, default: Any = "") -> Any:
    try:
        v = getattr(control, name, default)
    except Exception:
        return default
    return default if v is None else v


def _control_type(control: Any) -> str:
    try:
        return str(getattr(control, "ControlTypeName", "") or "")
    except Exception:
        return ""


def _short_type(control_type: str) -> str:
    if control_type.endswith("Control") and len(control_type) > len("Control"):
        return control_type[: -len("Control")]
    return control_type or "Control"


def _name(control: Any) -> str:
    try:
        s = str(getattr(control, "Name", "") or "")
    except Exception:
        return ""
    s = " ".join(s.split())
    if len(s) > MAX_NAME_CHARS:
        s = s[: MAX_NAME_CHARS - 1] + "…"
    return s


def _runtime_id(control: Any) -> list[int]:
    try:
        rid = control.GetRuntimeId()
    except Exception:
        return []
    if rid is None:
        return []
    try:
        return [int(x) for x in rid]
    except Exception:
        try:
            return [int(rid)]
        except Exception:
            return []


def _children(control: Any) -> list[Any]:
    try:
        kids = control.GetChildren()
    except Exception:
        return []
    if not kids:
        return []
    try:
        return list(kids)
    except Exception:
        return []


def _pattern(control: Any, name: str) -> Any:
    pid = PATTERN_IDS.get(name)
    if pid is None:
        return None
    try:
        p = control.GetPattern(pid)
    except Exception:
        return None
    return p


def _safe_actions(control: Any):
    """Lazy per-node pattern cache used only while computing details hints."""
    if control is None:
        return None
    cache: dict[str, Any] = {}

    def get(name: str):
        if name not in cache:
            cache[name] = _pattern(control, name)
        return cache[name]

    return get


def _supported_actions(control: Any) -> list[str]:
    """Which of our high-level operations (invoke / toggle / set_value) exist."""
    get = _safe_actions(control)
    if get is None:
        return []
    actions: list[str] = []
    legacy = get("LegacyIAccessiblePattern")
    legacy_action = ""
    if legacy is not None:
        try:
            legacy_action = str(getattr(legacy, "DefaultAction", "") or "").strip()
        except Exception:
            legacy_action = ""
    invoke_ok = bool(get("InvokePattern") is not None
                     or get("TogglePattern") is not None
                     or get("SelectionItemPattern") is not None
                     or get("ExpandCollapsePattern") is not None
                     or legacy_action)
    if invoke_ok:
        actions.append("invoke")
    if get("TogglePattern") is not None:
        actions.append("toggle")
    # LegacyIAccessiblePattern is exposed by almost every Win32 control, but
    # its SetValue is only meaningful for editable/value controls.  Do not
    # advertise set_value for buttons/windows just because Legacy exists.
    try:
        ctype = _control_type(control)
    except Exception:
        ctype = ""
    legacy_value = legacy is not None and ctype in (
        "EditControl", "RichEditControl", "ComboBoxControl", "DocumentControl",
        "SpinnerControl", "SliderControl",
    )
    value_ok = bool(get("ValuePattern") is not None
                    or get("RangeValuePattern") is not None
                    or legacy_value)
    if value_ok:
        actions.append("set_value")
    return actions


# ---------------------------------------------------------------------------
# Snapshot construction / rendering (pure functions over duck-typed controls)
# ---------------------------------------------------------------------------
def build_snapshot(root: Any, max_depth: Any = DEFAULT_MAX_DEPTH,
                   max_elements: Any = DEFAULT_MAX_ELEMENTS,
                   details: bool = False) -> dict[str, Any]:
    """Walk ``root`` in DFS preorder and return a JSON-safe snapshot."""
    try:
        depth_limit = int(max_depth)
    except Exception:
        depth_limit = DEFAULT_MAX_DEPTH
    depth_limit = max(1, min(MAX_DEPTH_LIMIT, depth_limit))
    try:
        elem_limit = int(max_elements)
    except Exception:
        elem_limit = DEFAULT_MAX_ELEMENTS
    elem_limit = max(1, min(MAX_ELEMENTS_LIMIT, elem_limit))

    counter = 0
    truncated = False
    index: dict[str, dict[str, Any]] = {}

    def visit(control: Any, depth: int, path: list[int]) -> dict[str, Any] | None:
        nonlocal counter, truncated
        if counter >= elem_limit:
            truncated = True
            return None
        counter += 1
        node_id = "e%d" % counter
        ctype = _control_type(control)
        enabled = True
        try:
            enabled = bool(getattr(control, "IsEnabled", True))
        except Exception:
            enabled = True
        offscreen = False
        try:
            offscreen = bool(getattr(control, "IsOffscreen", False))
        except Exception:
            offscreen = False
        node: dict[str, Any] = {
            "id": node_id,
            "path": list(path),
            "depth": depth,
            "type": _short_type(ctype),
            "control_type": ctype,
            "name": _name(control),
            "automation_id": str(_safe_attr(control, "AutomationId", "") or ""),
            "class_name": str(_safe_attr(control, "ClassName", "") or ""),
            "enabled": enabled,
            "offscreen": offscreen,
            "children": [],
        }
        entry: dict[str, Any] = {
            "id": node_id,
            "path": list(path),
            "control_type": ctype,
            "runtime_id": _runtime_id(control),
            "name": node["name"],
        }
        if details:
            actions = _supported_actions(control)
            node["actions"] = actions
            entry["actions"] = list(actions)
        index[node_id] = entry

        kids = _children(control)
        if kids:
            if depth >= depth_limit:
                node["truncated"] = True
                truncated = True
            else:
                for i, kid in enumerate(kids):
                    if counter >= elem_limit:
                        node["truncated"] = True
                        truncated = True
                        break
                    child = visit(kid, depth + 1, path + [i])
                    if child is None:
                        node["truncated"] = True
                        break
                    node["children"].append(child)
        return node

    tree = visit(root, 0, [])
    if tree is None:
        tree = {"id": "e1", "path": [], "depth": 0, "type": "", "control_type": "",
                "name": "", "automation_id": "", "class_name": "", "enabled": True,
                "offscreen": False, "children": []}
    return {
        "tree": tree,
        "index": index,
        "element_count": len(index),
        "truncated": bool(truncated),
        "max_depth": depth_limit,
        "max_elements": elem_limit,
        "details": bool(details),
    }


def _quote(s: str) -> str:
    return json.dumps(s, ensure_ascii=False)


def render_tree(snapshot: dict[str, Any]) -> str:
    """Compact text tree shown to the model (one element per line)."""
    lines: list[str] = []
    details = bool(snapshot.get("details"))

    def walk(node: dict[str, Any]) -> None:
        indent = "  " * int(node.get("depth") or 0)
        parts = [node.get("id") or "?", node.get("type") or "Control"]
        name = node.get("name") or ""
        if name:
            parts.append(_quote(name))
        attrs: list[str] = []
        if not node.get("enabled", True):
            attrs.append("[disabled]")
        if node.get("offscreen"):
            attrs.append("[offscreen]")
        auto_id = node.get("automation_id") or ""
        if auto_id:
            attrs.append("auto=" + auto_id)
        if details:
            cls = node.get("class_name") or ""
            if cls:
                attrs.append("class=" + cls)
            actions = node.get("actions") or []
            if actions:
                attrs.append("actions=" + ",".join(actions))
        line = indent + " ".join(parts)
        if attrs:
            line += " " + " ".join(attrs)
        if node.get("truncated"):
            line += " …"
        lines.append(line)
        for child in node.get("children") or []:
            walk(child)

    tree = snapshot.get("tree")
    if isinstance(tree, dict):
        walk(tree)
    return "\n".join(lines)


# ---------------------------------------------------------------------------
# Element lookup and actions
# ---------------------------------------------------------------------------
def find_control(root: Any, entry: dict[str, Any]) -> Any:
    """Re-find an element by its snapshot path and validate its identity."""
    if root is None or not isinstance(entry, dict):
        raise ElementStale("element is no longer available; call omni_tree again")
    path = entry.get("path") or []
    cur = root
    for step in path:
        try:
            idx = int(step)
        except Exception:
            raise ElementStale("invalid element path; call omni_tree again")
        kids = _children(cur)
        if idx < 0 or idx >= len(kids):
            raise ElementStale("the UI changed since the tree snapshot (child list changed); call omni_tree again")
        cur = kids[idx]
    want_type = entry.get("control_type") or ""
    got_type = _control_type(cur)
    if want_type and got_type and want_type != got_type:
        raise ElementStale("the UI changed since the tree snapshot (control type changed); call omni_tree again")
    want_rid = entry.get("runtime_id") or []
    got_rid = _runtime_id(cur)
    if want_rid and got_rid and list(want_rid) != list(got_rid):
        raise ElementStale("the UI changed since the tree snapshot (element identity changed); call omni_tree again")
    return cur


def _state_is_expanded(state: Any) -> bool:
    # UIA ExpandCollapseState: 0=Collapsed, 1=Expanded, 2=PartiallyExpanded,
    # 3=LeafNode.  The Python wrapper may return an int or an enum.
    try:
        if int(state) in (1, 2):
            return True
    except Exception:
        pass
    try:
        s = str(state)
        return ("Expanded" in s or "PartiallyExpanded" in s) and "Collapsed" not in s
    except Exception:
        return False


def _invoke_control(control: Any) -> str:
    """Invoke a control via the safest available UIA pattern, in priority order."""
    tried: list[str] = []
    errors: list[str] = []

    def attempt(name: str, fn) -> str | None:
        tried.append(name)
        try:
            fn()
            return name
        except Exception as e:  # a broken pattern may still have a fallback
            errors.append("%s: %s: %s" % (name, type(e).__name__, e))
            return None

    p = _pattern(control, "InvokePattern")
    if p is not None:
        got = attempt("invoke", lambda: p.Invoke())
        if got:
            return got
    p = _pattern(control, "TogglePattern")
    if p is not None:
        got = attempt("toggle", lambda: p.Toggle())
        if got:
            return got
    p = _pattern(control, "SelectionItemPattern")
    if p is not None:
        got = attempt("select", lambda: p.Select())
        if got:
            return got
    p = _pattern(control, "ExpandCollapsePattern")
    if p is not None:
        try:
            state = getattr(p, "ExpandCollapseState", None)
        except Exception:
            state = None
        if _state_is_expanded(state):
            got = attempt("collapse", lambda: p.Collapse())
        else:
            got = attempt("expand", lambda: p.Expand())
        if got:
            return got
    p = _pattern(control, "LegacyIAccessiblePattern")
    if p is not None:
        got = attempt("legacy_default_action", lambda: p.DoDefaultAction())
        if got:
            return got
    if errors:
        raise ActionFailed("invoke failed (%s); try omni_look + omni_act" % "; ".join(errors))
    raise ActionUnsupported(
        "element has no invoke/toggle/select/expand/legacy action pattern; "
        "use omni_look + omni_act with a screenshot instead")


def _is_read_only(pattern: Any) -> bool:
    try:
        return bool(getattr(pattern, "IsReadOnly", False))
    except Exception:
        return False


def _set_control_value(control: Any, text: str) -> str:
    """Set a control's value via Value / RangeValue / Legacy patterns."""
    text = "" if text is None else str(text)
    tried: list[str] = []
    errors: list[str] = []

    def attempt(name: str, fn) -> str | None:
        tried.append(name)
        try:
            fn()
            return name
        except Exception as e:
            errors.append("%s: %s: %s" % (name, type(e).__name__, e))
            return None

    p = _pattern(control, "ValuePattern")
    if p is not None:
        if _is_read_only(p):
            errors.append("value: control is read-only")
        else:
            got = attempt("value", lambda: p.SetValue(text))
            if got:
                return got

    p = _pattern(control, "RangeValuePattern")
    if p is not None:
        if _is_read_only(p):
            errors.append("range_value: control is read-only")
        else:
            try:
                num = float(text)
            except Exception:
                errors.append("range_value: text %r is not a number" % text)
            else:
                got = attempt("range_value", lambda: p.SetValue(num))
                if got:
                    return got

    p = _pattern(control, "LegacyIAccessiblePattern")
    if p is not None:
        got = attempt("legacy_set_value", lambda: p.SetValue(text))
        if got:
            return got

    if errors:
        raise ActionFailed("set_value failed (%s); try omni_look + omni_act" % "; ".join(errors))
    raise ActionUnsupported(
        "element has no Value/RangeValue/Legacy value pattern; "
        "use omni_look + omni_act with a screenshot instead")


def _perform_on_root(root: Any, entry: dict[str, Any], op: str, text: str = "") -> dict[str, Any]:
    try:
        control = find_control(root, entry)
        if op == "invoke":
            used = _invoke_control(control)
        elif op == "set_value":
            used = _set_control_value(control, text)
        else:
            return {"ok": False, "error_code": "UNSUPPORTED_ACTION",
                    "error": "unknown op %r; use invoke or set_value" % op}
    except ElementStale as e:
        return {"ok": False, "error_code": "ELEMENT_STALE", "error": str(e)}
    except ActionUnsupported as e:
        return {"ok": False, "error_code": "UNSUPPORTED_ACTION", "error": str(e)}
    except ActionFailed as e:
        return {"ok": False, "error_code": "ACTION_FAILED", "error": str(e)}
    return {
        "ok": True,
        "executed": True,
        "action": used,
        "element": {
            "id": entry.get("id") or "",
            "type": _short_type(_control_type(control)),
            "name": _name(control),
        },
    }


# ---------------------------------------------------------------------------
# Public entry points (each opens its own UIA thread context)
# ---------------------------------------------------------------------------
def capture_tree(hwnd: Any, max_depth: Any = DEFAULT_MAX_DEPTH,
                 max_elements: Any = DEFAULT_MAX_ELEMENTS,
                 details: bool = False) -> dict[str, Any]:
    """Read the accessibility tree for one top-level window handle."""
    try:
        h = int(hwnd or 0)
    except Exception:
        h = 0
    if h <= 0:
        return {"ok": False, "error_code": "WINDOW_GONE",
                "error": "no window handle for the accessibility tree"}
    auto = _import_uia()
    if auto is None:
        return {"ok": False, "error_code": "UIA_UNAVAILABLE",
                "error": "Python package uiautomation is not installed; pip install uiautomation comtypes"}
    if not _hwnd_alive(h):
        return {"ok": False, "error_code": "WINDOW_GONE",
                "error": "target window is no longer available for UI Automation"}
    t0 = time.time()
    try:
        with _uia_thread(auto):
            try:
                root = auto.ControlFromHandle(h)
            except Exception:
                if not _hwnd_alive(h):
                    return {"ok": False, "error_code": "WINDOW_GONE",
                            "error": "target window is no longer available for UI Automation"}
                raise
            if root is None:
                return {"ok": False, "error_code": "WINDOW_GONE",
                        "error": "target window is no longer available for UI Automation"}
            snap = build_snapshot(root, max_depth=max_depth, max_elements=max_elements,
                                  details=details)
    except Exception as e:
        return {"ok": False, "error_code": "UIA_ERROR",
                "error": "reading accessibility tree failed: %s: %s" % (type(e).__name__, e)}
    captured_at = time.time()
    snap.update({
        "ok": True,
        "tree_id": "ax-" + uuid.uuid4().hex[:12],
        "hwnd": h,
        "captured_at": captured_at,
        "capture_ms": int(round((captured_at - t0) * 1000)),
    })
    snap["text"] = render_tree(snap)
    return snap


def perform_action(hwnd: Any, entry: dict[str, Any], op: str, text: str = "",
                   root: Any = None) -> dict[str, Any]:
    """Perform ``invoke`` or ``set_value`` on a snapshot element.

    ``root`` is only for unit tests; production always re-resolves the window
    control from ``hwnd`` inside a fresh UIA thread context.
    """
    op = str(op or "invoke").strip().lower()
    if op not in ("invoke", "set_value"):
        return {"ok": False, "error_code": "UNSUPPORTED_ACTION",
                "error": "unknown op %r; use invoke or set_value" % op}
    if not isinstance(entry, dict):
        return {"ok": False, "error_code": "ELEMENT_STALE",
                "error": "element is no longer available; call omni_tree again"}
    t0 = time.time()
    if root is not None:
        out = _perform_on_root(root, entry, op, text)
        out["exec_ms"] = int(round((time.time() - t0) * 1000))
        return out
    try:
        h = int(hwnd or 0)
    except Exception:
        h = 0
    if h <= 0:
        return {"ok": False, "error_code": "WINDOW_GONE",
                "error": "no window handle for the accessibility action"}
    auto = _import_uia()
    if auto is None:
        return {"ok": False, "error_code": "UIA_UNAVAILABLE",
                "error": "Python package uiautomation is not installed; pip install uiautomation comtypes"}
    if not _hwnd_alive(h):
        return {"ok": False, "error_code": "WINDOW_GONE",
                "error": "target window is no longer available for UI Automation"}
    try:
        with _uia_thread(auto):
            try:
                root_ctl = auto.ControlFromHandle(h)
            except Exception:
                if not _hwnd_alive(h):
                    return {"ok": False, "error_code": "WINDOW_GONE",
                            "error": "target window is no longer available for UI Automation"}
                raise
            if root_ctl is None:
                return {"ok": False, "error_code": "WINDOW_GONE",
                        "error": "target window is no longer available for UI Automation"}
            out = _perform_on_root(root_ctl, entry, op, text)
    except Exception as e:
        return {"ok": False, "error_code": "UIA_ERROR",
                "error": "accessibility action failed: %s: %s" % (type(e).__name__, e)}
    out["exec_ms"] = int(round((time.time() - t0) * 1000))
    return out
