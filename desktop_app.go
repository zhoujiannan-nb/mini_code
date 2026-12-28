package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/user/mini_code/channels"
	"github.com/user/mini_code/desktop"
	"github.com/user/mini_code/session"
	"github.com/user/mini_code/util"

	"github.com/user/mini_code/web"
)

type desktopRT struct {
	rt *runtime
}

func (d desktopRT) CloseAll() {
	d.rt.closeClients()
	d.rt.mgr.Close()
}

func (d desktopRT) Handler() http.Handler { return web.NewServer(d.rt) }

func (d desktopRT) StartHub(ctx context.Context) { go d.rt.hub.Run(ctx) }

// desktopTaskEndNotice decides whether a hub status message should raise a
// desktop notification. Sub-agent (child) sessions still publish task_done /
// interrupted for the UI, but only main sessions notify the user.
func desktopTaskEndNotice(mgr *session.SessionManager, m channels.Message) (sessionID, title string, interrupted, ok bool) {
	if m.Kind != channels.KindStatus || (m.Status != channels.StatusTaskDone && m.Status != channels.StatusInterrupted) {
		return "", "", false, false
	}
	if m.SessionID == "" || m.Compact {
		return "", "", false, false
	}
	sess := mgr.Peek(m.SessionID)
	if sess == nil || sess.ParentID() != "" {
		return "", "", false, false
	}
	return m.SessionID, sess.Title(), m.Status == channels.StatusInterrupted, true
}

func (d desktopRT) WatchTaskEnds(fn func(sessionID, title string, interrupted bool)) {
	go func() {
		name := "tray-notify-" + util.RandomHex(4)
		out := d.rt.hub.Subscribe(name)
		defer d.rt.hub.Unsubscribe(name)
		for m := range out {
			if sessionID, title, interrupted, ok := desktopTaskEndNotice(d.rt.mgr, m); ok {
				fn(sessionID, title, interrupted)
			}
		}
	}()
}

func runDesktop(args []string) {
	platform := newDesktopPlatform()
	if platform == nil {
		fatal(errors.New("desktop 模式仅支持 Windows / macOS（macOS 请用 build_darwin.sh 构建带壳版本）"))
	}
	desktop.Run(args, desktop.Deps{
		Platform: platform,
		TrayIcon: desktopTrayIcon,
		NewRuntime: func(rest []string) (desktop.Runtime, error) {
			rt, err := setup(rest, 0)
			if err != nil {
				return nil, err
			}
			return desktopRT{rt: rt}, nil
		},
	})
}
