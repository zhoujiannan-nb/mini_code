#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Plugin-tool adapter for the computer-use engine.

MiniCode tool plugins get one JSON object on stdin and must answer on stdout.
Each tool appends a subcommand after `adapter.py` in plugin.json:

  windows  -> list visible top-level windows (hwnd/title/proc/rect)
  screen   -> capture the target window and return its JPEG path for read_image
  act      -> one tiny JSON control action (click/type/key/scroll/drag/wait/done)
  run      -> autonomous loop: capture -> model -> execute, up to max_steps
  live     -> open the user's visible Chrome + start the always-on video stream
  task     -> one-sentence real-time task on that stream (wait until it ends)

The vision model config comes from the environment (OMNI_BASE_URL/OMNI_API_KEY/
OMNI_MODEL/OMNI_MAX_TOKENS/OMNI_TIMEOUT_SEC) or from cu.json next to this file.

A tiny state file shots/last.json remembers the last captured window and the
frame size, so a following `act` / `run` without an explicit window reuses it
(and maps coordinates against the same frame the model just looked at).
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)

import engine as E
import window_watch as WW

SHOTS = os.environ.get("CU_SHOTS_DIR") or os.path.join(HERE, "shots")
LAST = os.path.join(SHOTS, "last.json")
# Minimum budget for waiting on a session task (overridable for tests).
MIN_TASK_WAIT_S = 5.0


def input_mode_of(params, default="background"):
    """Input path used for an action.

    "background" (the default) posts window messages to the target window:
    no SendInput, no pointer movement, no foreground change.  "system_gated"
    is the explicit opt-in for real system input (only after the user agreed),
    still gated on a quiet keyboard/mouse gap.
    """
    mode = str((params or {}).get("input_mode") or default).strip().lower()
    if mode in ("system", "foreground", "sendinput", "gated"):
        return "system_gated"
    if mode not in ("background", "system_gated"):
        return "background"
    return mode


def load_cfg():
    cfg = E.default_cfg()
    p = os.path.join(HERE, "cu.json")
    if os.path.exists(p):
        try:
            with open(p, "r", encoding="utf-8") as f:
                extra = json.load(f)
            for k in ("base_url", "api_key", "model", "max_tokens", "timeout_sec", "engine_url"):
                if extra.get(k):
                    cfg[k] = extra[k]
        except Exception:
            pass
    if not cfg.get("engine_url"):
        cfg["engine_url"] = os.environ.get("OMNI_ENGINE_URL") or "http://127.0.0.1:9022"
    return cfg


def live_call(method, path, body=None, timeout=120):
    """Call the local live video-stream engine (engine.py serve on :9022)."""
    cfg = load_cfg()
    url = str(cfg.get("engine_url") or "http://127.0.0.1:9022").rstrip("/") + path
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", "replace")
    except Exception as e:
        raise RuntimeError("实时视频流引擎不可达（%s）：%s" % (url, e))
    try:
        return json.loads(raw)
    except Exception:
        raise RuntimeError("实时视频流引擎返回非法 JSON：%s" % raw[:200])


def read_last():
    try:
        with open(LAST, "r", encoding="utf-8") as f:
            v = json.load(f)
        return v if isinstance(v, dict) else {}
    except Exception:
        return {}


def write_last(info):
    try:
        os.makedirs(SHOTS, exist_ok=True)
        with open(LAST, "w", encoding="utf-8") as f:
            json.dump(info, f, ensure_ascii=False)
    except Exception:
        pass


def read_params():
    try:
        raw = sys.stdin.buffer.read().decode("utf-8", "replace").strip()
        if not raw:
            return {}
        v = json.loads(raw)
        return v if isinstance(v, dict) else {}
    except Exception:
        return {}


def selector_from(params):
    sel = {}
    if params.get("hwnd"):
        sel["hwnd"] = params["hwnd"]
    if params.get("window"):
        sel["title"] = params["window"]
    if params.get("proc"):
        sel["proc"] = params["proc"]
    return sel or None


def resolve(params, activate=False):
    """Find the target window, falling back to the last captured one.

    Background mode only reads the window handle/rect/title: it never brings
    the window to the foreground, never restores it and never moves the
    pointer.  Only an explicit ``maximize: true`` / ``activate: true`` from
    the caller touches the foreground window.
    """
    sel = selector_from(params)
    last = read_last()
    win = None
    if not sel:
        if last.get("hwnd"):
            win = E.find_window(hwnd=last["hwnd"])
        if win is None and last.get("title"):
            win = E.find_window(selector={"title": last["title"]})
        if win is None:
            # no last window yet: pick the foreground window (read-only)
            win = E.find_window()
        if win is None:
            return None, "没有可用窗口。先用 cu_windows 查看当前可见窗口的标题/进程名。"
    else:
        win = E.find_window(selector=sel, hwnd=params.get("hwnd"))
        if not win:
            return None, ("找不到目标窗口 %s。先用 cu_windows 查看当前可见窗口的标题/进程名。"
                          % json.dumps(sel, ensure_ascii=False))
    if activate or params.get("activate") is True or params.get("maximize") is True:
        E.bring_to_front(win["hwnd"], maximize=params.get("maximize") is True)
        win = E.find_window(hwnd=win["hwnd"]) or win
    return win, ""


def cmd_windows(params):
    wins = E.list_windows()
    rows = []
    for w in sorted(wins, key=lambda x: (x["minimized"], -x["w"] * x["h"])):
        rows.append({
            "hwnd": w["hwnd"], "proc": w["proc"], "title": w["title"],
            "rect": w["rect"], "size": [w["w"], w["h"]],
            "minimized": w["minimized"],
        })
    return json.dumps({"count": len(rows), "windows": rows}, ensure_ascii=False, indent=1)


def cmd_screen(params):
    win, err = resolve(params)
    if not win:
        return err
    max_side = int(params.get("max_side") or 1280)
    mode = input_mode_of(params)
    cap = E.capture_window(win, max_side=max_side,
                           maximize=bool(params.get("maximize")),
                           input_mode=mode)
    os.makedirs(SHOTS, exist_ok=True)
    out = params.get("out") or os.path.join(SHOTS, "screen_%s.jpg" % win["hwnd"])
    if not os.path.isabs(out):
        out = os.path.join(HERE, out)
    E.save_frame_jpeg(cap, out)
    info = {
        "ok": True, "file": out,
        "frame": [cap["frame_w"], cap["frame_h"]],
        "window": [cap["win_w"], cap["win_h"]],
        "rect": cap["rect"], "backend": cap["backend"],
        "input_mode": mode,
        "max_side": max_side,
        "target": E._public_win(win),
    }
    write_last({"hwnd": win["hwnd"], "title": win["title"], "proc": win["proc"],
                "frame": info["frame"], "win": info["window"], "rect": info["rect"],
                "max_side": max_side, "file": out, "input_mode": mode})
    return ("截图已保存: %s\n%s\n坐标 (x,y) 使用这张 %dx%d 截图的像素；用 read_image 打开该文件查看画面，再用 cu_act 在该坐标系里执行动作。"
            "（后台抓图：窗口可被遮挡，不需要也不改变前台窗口，不影响真实鼠标键盘。）"
            % (out, json.dumps(info, ensure_ascii=False), cap["frame_w"], cap["frame_h"]))


def _close_quietly(obj):
    try:
        obj.close()
    except Exception:
        pass


def cmd_act(params):
    win, err = resolve(params)
    if not win:
        return err
    last = read_last()
    # reuse the frame size the model looked at unless the caller says otherwise
    max_side = int(params.get("max_side") or last.get("max_side") or 1280)
    mode = input_mode_of(params)
    cap = E.capture_window(win, max_side=max_side, input_mode=mode)
    act = {k: params.get(k) for k in (
        "action", "x", "y", "x2", "y2", "text", "key", "dy", "summary") if params.get(k) is not None}
    if not act.get("action"):
        return "缺少 action 字段"
    a = str(act.get("action") or "")
    # Watch the window state *around* the action: baseline before executing,
    # then wait only until the change is visible and settled (or observe_ms
    # for actions that produce no visible change).
    observe_ms = int(params.get("observe_ms") or 400)
    watch_settle_ms = int(params.get("watch_settle_ms") or 80)
    watcher = baseline = None
    if params.get("observe") is not False and a in E.Engine.VISUAL_ACTIONS:
        try:
            watcher = WW.WindowStateWatcher(win["hwnd"], settle_ms=watch_settle_ms,
                                            thumb_fn=E.grab_thumbnail)
            watcher.start()
            baseline = watcher.snapshot()
        except Exception:
            watcher = baseline = None
    try:
        res = E.execute_action(act, win, cap["frame_w"], cap["frame_h"],
                               rect=cap["rect"], input_mode=mode)
        res["input_mode"] = mode
        res["window"] = E._public_win(win)
        res["frame"] = [cap["frame_w"], cap["frame_h"]]
        changed = False
        if watcher is not None and baseline is not None and res.get("executed"):
            info = watcher.wait_change(timeout_ms=max(0, observe_ms),
                                       settle_ms=watch_settle_ms,
                                       baseline=baseline)
            res["watch"] = info
            changed = bool(info.get("changed") and not info.get("closed"))
            res["window_changed"] = changed
            if changed:
                res["watch"]["next_frame"] = "after"
        new_file = last.get("file", "")
        if changed and not (res.get("watch") or {}).get("closed"):
            # The window changed: save the fresh frame so the next look is a
            # new screenshot, without asking the caller for another cu_screen.
            try:
                after = E.capture_window(win, max_side=max_side, input_mode=mode)
                os.makedirs(SHOTS, exist_ok=True)
                out = os.path.join(SHOTS, "after_%s.jpg" % win["hwnd"])
                E.save_frame_jpeg(after, out)
                res["after"] = {
                    "file": out,
                    "frame": [after["frame_w"], after["frame_h"]],
                    "backend": after["backend"],
                    "captured_ms": after.get("capture_ms"),
                }
                new_file = out
            except Exception as e:
                res["after_error"] = "%s: %s" % (type(e).__name__, e)
        write_last({"hwnd": win["hwnd"], "title": win["title"], "proc": win["proc"],
                    "frame": res["frame"], "rect": cap["rect"], "max_side": max_side,
                    "file": new_file, "input_mode": mode})
        return json.dumps(res, ensure_ascii=False)
    finally:
        if watcher is not None:
            _close_quietly(watcher)


def cmd_run(params):
    goal = (params.get("goal") or params.get("instruction") or params.get("prompt") or "").strip()
    if not goal:
        return "需要 goal（要完成什么操作）"
    last = read_last()
    win, err = resolve(params)
    if not win:
        return err
    max_steps = int(params.get("max_steps") or 6)
    max_steps = max(1, min(30, max_steps))
    max_side = int(params.get("max_side") or last.get("max_side") or 1280)
    execute = params.get("execute", True) is not False
    # settle_ms is now the *upper bound* for waiting on the window to settle
    # after an action; when the state watcher sees the change first, the loop
    # continues immediately instead of sleeping a fixed 350 ms.
    settle_ms = int(params.get("settle_ms") or 350)
    observe_ms = int(params.get("observe_ms") or settle_ms)
    watch_settle_ms = int(params.get("watch_settle_ms") or 80)
    mode = input_mode_of(params)
    cfg = load_cfg()
    eng = E.Engine(cfg, input_mode=mode, watch=params.get("watch") is not False)
    eng.target = win
    log = []
    done = False
    final = ""
    last_acts = []
    t0 = time.time()
    os.makedirs(SHOTS, exist_ok=True)
    try:
        for i in range(max_steps):
            hist = [E.describe_action(s["action"]) for s in log[-6:] if s.get("action")]
            st = eng.step(instruction=goal, execute=execute, hwnd=win["hwnd"],
                          maximize=(bool(params.get("maximize")) and i == 0),
                          max_side=max_side, history=hist, input_mode=mode,
                          watch_timeout_ms=observe_ms,
                          watch_settle_ms=watch_settle_ms)
            act = st.get("action") or {}
            a = act.get("action")
            rec = {
                "i": i + 1, "answer": st.get("answer"), "action": act,
                "executed": st.get("executed"), "exec": st.get("exec"),
                "model_ms": st.get("model_ms"), "latency_ms": st.get("latency_ms"),
                "exec_ms": st.get("exec_ms"),
                "input_mode": st.get("input_mode", mode),
                "watch": st.get("watch"),
                "frame": [st.get("frame_w"), st.get("frame_h")],
            }
            if st.get("error"):
                rec["error"] = st["error"]
            shot_path = os.path.join(SHOTS, "run_%s_%02d.jpg" % (win["hwnd"], i + 1))
            E.save_frame_jpeg({"data_url": st["image"]}, shot_path)
            rec["shot"] = shot_path
            log.append(rec)
            write_last({"hwnd": win["hwnd"], "title": win["title"], "proc": win["proc"],
                        "frame": rec["frame"], "rect": st.get("window", {}).get("rect") if isinstance(st.get("window"), dict) else None,
                        "max_side": max_side, "file": shot_path, "input_mode": mode})
            if a == "done":
                done = True
                final = act.get("summary") or "已完成"
                break
            if a and a != "wait":
                sig = json.dumps({k: act.get(k) for k in ("action", "x", "y", "text", "key", "dy") if act.get(k) is not None},
                                 ensure_ascii=False, sort_keys=True)
                last_acts.append(sig)
                if len(last_acts) >= 3 and last_acts[-1] == last_acts[-2] == last_acts[-3]:
                    final = "连续 3 次相同动作，已停止"
                    break
            if st.get("watch") is None and a not in ("done", "wait"):
                time.sleep(max(0, settle_ms) / 1000.0)
    finally:
        eng.close_watchers()
    if not final:
        final = "达到最大步数 %d" % max_steps
    out = {
        "ok": True, "done": done, "final": final,
        "input_mode": mode,
        "steps": log, "elapsed_ms": int((time.time() - t0) * 1000),
        "target": E._public_win(win),
    }
    return json.dumps(out, ensure_ascii=False, indent=1)


def cmd_live(params):
    """Start the isolated session stream (no host mouse/keyboard, no foreground).

    Uses the Omni session endpoint: by default a dedicated Chrome with its own
    profile and loopback CDP (input goes through the DevTools protocol, not
    SendInput), or with an explicit hwnd/window/proc a background-captured
    window driven by window messages.  The isolated browser is a separate
    window: it can be logged in once on its own and never touches the user's
    normal Chrome, pointer or foreground window.
    """
    body = {}
    if params.get("hwnd") or params.get("window") or params.get("proc"):
        win, err = resolve(params)
        if not win:
            return {"ok": False, "error": err}
        body["hwnd"] = win["hwnd"]
    else:
        body["browser"] = True
        url = (params.get("url") or "").strip()
        if url:
            body["browser_url"] = url
    for k in ("fps", "max_side", "grid", "browser_headless"):
        if params.get(k) is not None:
            body[k] = params[k]
    started = live_call("POST", "/live/session/start", body, timeout=60)
    out = {"ok": bool(started.get("ok")), "isolated": True,
           "mode": "isolated_browser" if body.get("browser") else "background_window",
           "stream": started}
    if not started.get("ok"):
        out["error"] = started.get("error") or "启动会话失败"
    return out


def _session_task_status(st, started_ts, instruction, seen_active=False, steps_before=0):
    """Interpret the sidecar's remote state for the task we just sent."""
    remote = st.get("remote") if isinstance(st.get("remote"), dict) else {}
    task = remote.get("task") if isinstance(remote.get("task"), dict) else {}
    steps = remote.get("steps") if isinstance(remote.get("steps"), list) else []
    events = st.get("local_events") if isinstance(st.get("local_events"), list) else []
    done_text = ""
    for ev in events:
        if not isinstance(ev, dict) or ev.get("kind") != "done":
            continue
        try:
            ts = float(ev.get("ts") or 0)
        except Exception:
            ts = 0.0
        if ts >= float(started_ts) - 1.0:
            done_text = str(ev.get("text") or "")
    active = bool(task.get("active") or task.get("busy") or task.get("running")
                  or remote.get("busy"))
    if active or len(steps) > int(steps_before or 0):
        seen_active = True
    has_out = bool(task.get("result") or task.get("summary") or task.get("done")
                   or remote.get("result") or remote.get("summary") or remote.get("done")
                   or steps or done_text)
    same_instruction = (str(task.get("instruction") or "").strip() == instruction.strip()
                        and instruction.strip() != "")
    done = bool(done_text) or (has_out and not active and (seen_active or same_instruction))
    return {"done": done, "done_text": done_text, "task": task, "steps": steps,
            "active": active, "seen_active": seen_active, "has_output": has_out}


def _session_result(status):
    task = status.get("task") or {}
    for src in (task,):
        for k in ("summary", "result", "final", "message"):
            v = src.get(k)
            if isinstance(v, str) and v.strip():
                return v.strip()
    text = str(status.get("done_text") or "")
    if text:
        return text.split(":", 1)[1].strip() if text.startswith("任务完成") and ":" in text else text
    steps = status.get("steps") or []
    if steps:
        last = steps[-1]
        if isinstance(last, dict):
            for k in ("summary", "result", "text", "note"):
                v = last.get(k)
                if isinstance(v, str) and v.strip():
                    return v.strip()
    return ""


def cmd_task(params):
    """One-sentence real-time task on the active isolated session stream."""
    instr = (params.get("instruction") or params.get("goal") or params.get("prompt") or "").strip()
    if not instr:
        return "需要 instruction（一句话要做什么，例如：打开页面并点开第一个链接）"
    wait_s = float(params.get("wait_s") or 90.0)
    t0 = time.time()
    steps_before = 0
    seen_active = False
    st_before = {}
    try:
        st_before = live_call("GET", "/live/session/state", timeout=10) or {}
    except Exception:
        st_before = {}
    if isinstance(st_before, dict) and st_before.get("ok") is not False and st_before.get("active") is False:
        return {"ok": False,
                "error": "当前没有活动的独立会话，请先调用 cu_live 启动（独立浏览器或后台窗口会话）。"}
    if isinstance(st_before, dict):
        rem0 = st_before.get("remote") if isinstance(st_before.get("remote"), dict) else {}
        if isinstance(rem0.get("steps"), list):
            steps_before = len(rem0["steps"])
    started = live_call("POST", "/live/session/task", {"instruction": instr}, timeout=30)
    if not started.get("ok"):
        return {"ok": False, "error": started.get("error") or "启动任务失败"}
    started_ts = time.time()
    deadline = started_ts + max(MIN_TASK_WAIT_S, wait_s)
    poll_s = 0.4
    st = {}
    status = None
    error = ""
    finished = False
    while time.time() < deadline:
        try:
            st = live_call("GET", "/live/session/state", timeout=15) or {}
        except Exception as e:
            error = str(e)
            time.sleep(0.5)
            continue
        if not isinstance(st, dict) or st.get("ok") is False:
            error = str((st or {}).get("error") or "") if isinstance(st, dict) else ""
            time.sleep(poll_s)
            continue
        if not st.get("active"):
            error = st.get("last_error") or "会话已结束"
            finished = True
            break
        link = st.get("link") if isinstance(st.get("link"), dict) else {}
        if link and link.get("connected") is False and (st.get("last_error") or link.get("error")):
            error = st.get("last_error") or link.get("error") or "会话连接已断开"
            finished = True
            break
        status = _session_task_status(st, started_ts, instr, seen_active, steps_before)
        seen_active = bool(status.get("seen_active"))
        if status.get("done"):
            finished = True
            break
        time.sleep(poll_s)
    if status is None:
        status = _session_task_status(st if isinstance(st, dict) else {}, started_ts,
                                      instr, seen_active, steps_before)
    with_image = params.get("include_image") is True
    last_err = (st.get("last_error") if isinstance(st, dict) else "") or ""
    done_ok = bool(finished) and bool(status.get("done"))
    out = {
        "ok": bool(finished) and not error and (done_ok or not last_err),
        "instruction": instr,
        "session_id": st.get("session_id") if isinstance(st, dict) else "",
        "result": _session_result(status),
        "steps": status.get("steps") or [],
        "error": error or ("" if done_ok else last_err),
        "elapsed_ms": int((time.time() - t0) * 1000),
        "waiting": not finished,
        "timed_out": not finished,
        "remote_task": status.get("task") or {},
        "isolated": True,
    }
    if with_image:
        out["frame_url"] = "/live/session/frame"
    return out


CMDS = {"windows": cmd_windows, "screen": cmd_screen, "act": cmd_act, "run": cmd_run,
        "live": cmd_live, "task": cmd_task}


def main(argv):
    if len(argv) < 2 or argv[1] not in CMDS:
        print("usage: adapter.py <windows|screen|act|run>", file=sys.stderr)
        return 2
    params = read_params()
    try:
        out = CMDS[argv[1]](params)
    except Exception as e:
        out = "Error: %s: %s" % (type(e).__name__, e)
    if not isinstance(out, str):
        out = json.dumps(out, ensure_ascii=False, indent=1)
    sys.stdout.buffer.write(out.encode("utf-8"))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
