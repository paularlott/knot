//go:build !server

package desktop

import (
	"runtime"
	"sync"

	"github.com/gogpu/systray"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util"
)

// tray wraps the system tray icon and menu. This is the only file importing
// gogpu/systray — the single swap point if the backend ever needs replacing.
type tray struct {
	sys      *systray.SystemTray
	err      error // why the tray couldn't be created; run returns it
	stopOnce sync.Once
}

func newTray(url string, openLabel string, setupURL string, onQuit func()) *tray {
	logger := log.WithGroup("desktop")

	t := &tray{}

	menu := systray.NewMenu()
	menu.Add(openLabel, func() {
		if err := util.OpenBrowser(url); err != nil {
			logger.Error("failed to open browser", "error", err, "url", url)
		}
	})
	if setupURL != "" {
		menu.Add("Setup", func() {
			if err := util.OpenBrowser(setupURL); err != nil {
				logger.Error("failed to open browser", "error", err, "url", setupURL)
			}
		})
	}
	menu.AddSeparator()
	menu.Add("Quit", func() {
		onQuit()
		t.stop()
	})

	sys, err := systray.New(&systray.Options{ID: "knot"})
	if err != nil {
		// No tray (e.g. no status notifier host): run reports it and the
		// callers carry on headless.
		t.err = err
		return t
	}
	t.sys = sys

	// Menu bar / notification area icons are monochrome with a transparent
	// background. macOS template icons adapt to the menu bar theme from the
	// alpha channel alone; Windows switches between the two via theme events;
	// Linux panels are predominantly dark, so use the white variant there.
	switch runtime.GOOS {
	case "darwin":
		t.sys.SetTemplateIcon(icon)
	case "windows":
		t.sys.SetIcon(icon).SetDarkModeIcon(iconWhite)
	default:
		t.sys.SetIcon(iconWhite)
	}

	t.sys.SetTooltip("knot")
	t.sys.SetMenu(menu)
	t.sys.Show()

	return t
}

// run blocks the calling goroutine, pumping the platform message loop until
// the tray is removed.
func (t *tray) run() error {
	if t.sys == nil {
		return t.err
	}
	return t.sys.Run()
}

// stop tears the tray down. Tearing down from inside the tray's own event
// handler can deadlock the platform message loop, so removal runs in its own
// goroutine; safe to call multiple times.
func (t *tray) stop() {
	if t.sys == nil {
		return
	}
	t.stopOnce.Do(func() {
		go t.sys.Remove()
	})
}

// notify shows an OS notification from the tray icon.
func (t *tray) notify(title, message string) {
	if t.sys == nil {
		return
	}
	go t.sys.ShowNotification(title, message)
}
