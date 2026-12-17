#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Plugin-tool adapter for the computer-use engine.

MiniCode tool plugins get one JSON object on stdin and must answer on stdout.
Each tool appends a subcommand after `adapter.py` in plugin.json:

  windows  -> list visible top-level windows (hwnd/title/proc/rect)
  screen   -> capture the target window and return its JPEG path for read_image
  act      -> one tiny JSON control action (click/type/key/scroll/drag/wait/done)
  run      -> autonomous loop: capture -> model -> execute, up to max_steps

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

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)

import engine as E

SHOTS = os.path.join(HERE, "shots")
LAST = os.path.join(SHOTS, "last.json")


def load_cfg():
    cfg = E.default_cfg()
    p = os.path.join(HERE, "cu.json")
    if os.path.exists(p):
        try:
            with open(p, "r", encoding="utf-8") as f:
                extra = json.load(f)
            for k in ("base_url", "api_key", "model", "max_tokens", "timeout_sec"):
                if extra.get(k):
                    cfg[k] = extra[k]
        except Exception:
            pass
    return cfg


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


def resolve(params):
    """Find the target window, falling back to the last captured one."""
    sel = selector_from(params)
    last = read_last()
    if not sel:
        if last.get("hwnd"):
            win = E.find_window(hwnd=last["hwnd"])
            if win:
                E.bring_to_front(win["hwnd"], maximize=bool(params.get("maximize")))
                win = E.find_window(hwnd=win["hwnd"]) or win
                return win, ""
        if last.get("title"):
            win = E.find_window(selector={"title": last["title"]})
            if win:
                E.bring_to_front(win["hwnd"], maximize=bool(params.get("maximize")))
                win = E.find_window(hwnd=win["hwnd"]) or win
                return win, ""
        # no last window yet: pick the foreground window
        win = E.find_window()
        if win:
            return win, ""
        return None, "没有可用窗口。先用 cu_windows 查看当前可见窗口的标题/进程名。"
    win = E.find_window(selector=sel, hwnd=params.get("hwnd"))
    if not win:
        return None, ("找不到目标窗口 %s。先用 cu_windows 查看当前可见窗口的标题/进程名。"
                      % json.dumps(sel, ensure_ascii=False))
    E.bring_to_front(win["hwnd"], maximize=bool(params.get("maximize")))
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
    cap = E.capture_window(win, max_side=max_side,
                           maximize=bool(params.get("maximize")))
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
        "max_side": max_side,
        "target": E._public_win(win),
    }
    write_last({"hwnd": win["hwnd"], "title": win["title"], "proc": win["proc"],
                "frame": info["frame"], "win": info["window"], "rect": info["rect"],
                "max_side": max_side, "file": out})
    return ("截图已保存: %s\n%s\n坐标 (x,y) 使用这张 %dx%d 截图的像素；用 read_image 打开该文件查看画面，再用 cu_act 在该坐标系里执行动作。"
            % (out, json.dumps(info, ensure_ascii=False), cap["frame_w"], cap["frame_h"]))


def cmd_act(params):
    win, err = resolve(params)
    if not win:
        return err
    last = read_last()
    # reuse the frame size the model looked at unless the caller says otherwise
    max_side = int(params.get("max_side") or last.get("max_side") or 1280)
    cap = E.capture_window(win, max_side=max_side)
    act = {k: params.get(k) for k in (
        "action", "x", "y", "x2", "y2", "text", "key", "dy", "summary") if params.get(k) is not None}
    if not act.get("action"):
        return "缺少 action 字段"
    res = E.execute_action(act, win, cap["frame_w"], cap["frame_h"], rect=cap["rect"])
    res["window"] = E._public_win(win)
    res["frame"] = [cap["frame_w"], cap["frame_h"]]
    write_last({"hwnd": win["hwnd"], "title": win["title"], "proc": win["proc"],
                "frame": res["frame"], "rect": cap["rect"], "max_side": max_side,
                "file": last.get("file", "")})
    return json.dumps(res, ensure_ascii=False)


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
    settle_ms = int(params.get("settle_ms") or 350)
    cfg = load_cfg()
    eng = E.Engine(cfg)
    eng.target = win
    log = []
    done = False
    final = ""
    last_acts = []
    t0 = time.time()
    os.makedirs(SHOTS, exist_ok=True)
    for i in range(max_steps):
        hist = [E.describe_action(s["action"]) for s in log[-6:] if s.get("action")]
        st = eng.step(instruction=goal, execute=execute, hwnd=win["hwnd"],
                      maximize=(bool(params.get("maximize")) and i == 0),
                      max_side=max_side, history=hist)
        act = st.get("action") or {}
        a = act.get("action")
        rec = {
            "i": i + 1, "answer": st.get("answer"), "action": act,
            "executed": st.get("executed"), "exec": st.get("exec"),
            "model_ms": st.get("model_ms"), "latency_ms": st.get("latency_ms"),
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
                    "max_side": max_side, "file": shot_path})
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
        time.sleep(max(0, settle_ms) / 1000.0)
    if not final:
        final = "达到最大步数 %d" % max_steps
    out = {
        "ok": True, "done": done, "final": final,
        "steps": log, "elapsed_ms": int((time.time() - t0) * 1000),
        "target": E._public_win(win),
    }
    return json.dumps(out, ensure_ascii=False, indent=1)


CMDS = {"windows": cmd_windows, "screen": cmd_screen, "act": cmd_act, "run": cmd_run}


def main(argv):
    if len(argv) < 2 or argv[1] not in CMDS:
        print("usage: adapter.py <windows|screen|act|run>", file=sys.stderr)
        return 2
    params = read_params()
    try:
        out = CMDS[argv[1]](params)
    except Exception as e:
        out = "Error: %s: %s" % (type(e).__name__, e)
    sys.stdout.buffer.write(out.encode("utf-8"))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
