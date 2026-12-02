package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/user/mini_code/channels"
	"github.com/user/mini_code/desktop"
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

func (d desktopRT) WatchTaskEnds(fn func(sessionID, title string, interrupted bool)) {
	go func() {
		name := "tray-notify-" + util.RandomHex(4)
		out := d.rt.hub.Subscribe(name)
		defer d.rt.hub.Unsubscribe(name)
		for m := range out {
			if m.Kind != channels.KindStatus || (m.Status != channels.StatusTaskDone && m.Status != channels.StatusInterrupted) {
				continue
			}
			if m.SessionID == "" || m.Compact {
				continue
			}
			title := ""
			if sess := d.rt.mgr.Peek(m.SessionID); sess != nil {
				title = sess.Title()
			}
			fn(m.SessionID, title, m.Status == channels.StatusInterrupted)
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
