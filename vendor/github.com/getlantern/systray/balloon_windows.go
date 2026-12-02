package systray

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func (t *winTray) showBalloon(title, text string, warn bool) error {
	const (
		NIF_INFO  = 0x00000010
		NIIF_NONE = 0x00000000
		NIIF_WARN = 0x00000002
	)
	tb, err := windows.UTF16FromString(title)
	if err != nil {
		return err
	}
	xb, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}

	t.muNID.Lock()
	defer t.muNID.Unlock()
	if t.nid == nil {
		return windows.ERROR_NOT_READY
	}
	nid := *t.nid
	nid.Flags |= NIF_INFO
	nid.InfoTitle = [64]uint16{}
	nid.Info = [256]uint16{}
	copy(nid.InfoTitle[:63], tb)
	copy(nid.Info[:255], xb)
	nid.InfoFlags = NIIF_NONE
	if warn {
		nid.InfoFlags = NIIF_WARN
	}
	nid.Size = uint32(unsafe.Sizeof(nid))
	return nid.modify()
}

func ShowBalloon(title, text string, warn bool) {
	if err := wt.showBalloon(title, text, warn); err != nil {
		log.Errorf("Unable to show balloon: %v", err)
	}
}