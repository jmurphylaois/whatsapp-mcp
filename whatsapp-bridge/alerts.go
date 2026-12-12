package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const updateAlert = "update"

// How long before the same problem is worth mentioning again. The background
// service restarts every few minutes while it's unlinked.
var alertIntervals = map[string]time.Duration{
	stateUnlinked: 24 * time.Hour,
	stateReplaced: 24 * time.Hour,
	stateOutdated: 24 * time.Hour,
	stateBanned:   24 * time.Hour,
	updateAlert:   7 * 24 * time.Hour,
}

var alertTexts = map[string]string{
	stateUnlinked: "WhatsApp is no longer linked, so new messages aren't arriving. Ask Claude to check the WhatsApp connection.",
	stateReplaced: "Another copy of the bridge has taken over, so new messages aren't arriving here.",
	stateOutdated: "WhatsApp no longer accepts this version of the bridge. It needs updating.",
	stateBanned:   "WhatsApp has temporarily blocked linked devices. Check WhatsApp on your phone.",
	updateAlert:   "The bridge is getting out of date. Update it before WhatsApp stops accepting it.",
}

// alerter shows desktop notifications, and remembers across restarts which
// ones it has shown.
type alerter struct {
	path   string
	notify func(text string) error
	logger waLog.Logger
	mu     sync.Mutex
}

func newAlerter(dir string, logger waLog.Logger) *alerter {
	return &alerter{path: filepath.Join(dir, "alerts.json"), notify: notifyDesktop, logger: logger}
}

// notifyDesktop shows a macOS notification. It stays quiet when run in a
// terminal, where the same thing is already on screen.
func notifyDesktop(text string) error {
	if runtime.GOOS != "darwin" || isatty.IsTerminal(os.Stdout.Fd()) {
		return nil
	}
	script := fmt.Sprintf("display notification %q with title %q", text, "WhatsApp bridge")
	return exec.Command("/usr/bin/osascript", "-e", script).Run()
}

func (a *alerter) load() map[string]time.Time {
	shown := map[string]time.Time{}
	if data, err := os.ReadFile(a.path); err == nil {
		if json.Unmarshal(data, &shown) != nil || shown == nil {
			return map[string]time.Time{}
		}
	}
	return shown
}

func (a *alerter) save(shown map[string]time.Time) {
	data, err := json.Marshal(shown)
	if err == nil {
		err = os.WriteFile(a.path, data, 0600)
	}
	if err != nil {
		a.logger.Warnf("Failed to save which alerts were shown: %v", err)
	}
}

// raise shows the alert for a problem, unless it was shown recently.
func (a *alerter) raise(kind string, now time.Time) {
	text, known := alertTexts[kind]
	if !known {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	shown := a.load()
	if last, found := shown[kind]; found && now.Sub(last) < alertIntervals[kind] {
		return
	}
	if err := a.notify(text); err != nil {
		a.logger.Warnf("Failed to show a notification: %v", err)
		return
	}
	shown[kind] = now
	a.save(shown)
}

// clear forgets connection problems once they're over, so that the next one
// is shown straight away.
func (a *alerter) clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	shown := a.load()
	changed := false
	for kind := range shown {
		if kind != updateAlert {
			delete(shown, kind)
			changed = true
		}
	}
	if changed {
		a.save(shown)
	}
}
