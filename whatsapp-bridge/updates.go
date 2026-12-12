package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	updateCheckEnv = "WHATSAPP_UPDATE_CHECK" // "off" stops the daily check
	whatsmeowPath  = "go.mau.fi/whatsmeow"
	latestURL      = "https://proxy.golang.org/go.mau.fi/whatsmeow/@latest"
	// whatsmeow changes most weeks, and WhatsApp accepts older versions for
	// some months, so only mention it when the gap is getting large
	maxDaysBehind = 60
)

// Versions look like v0.0.0-20261209130540-c9d56b97bb4c
var versionDate = regexp.MustCompile(`-(?:0\.)?(\d{14})-[0-9a-f]{12}$`)

func parseVersionDate(version string) (time.Time, bool) {
	match := versionDate.FindStringSubmatch(version)
	if match == nil {
		return time.Time{}, false
	}
	date, err := time.Parse("20060102150405", match[1])
	return date, err == nil
}

// builtVersion is the version of whatsmeow this program was built with.
func builtVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, module := range info.Deps {
		if module.Path == whatsmeowPath {
			return module.Version
		}
	}
	return ""
}

// updateChecker compares whatsmeow with the newest published version.
type updateChecker struct {
	current    string
	url        string
	daysBehind atomic.Int64
}

func (u *updateChecker) check(ctx context.Context) error {
	current, ok := parseVersionDate(u.current)
	if !ok {
		return fmt.Errorf("unknown whatsmeow version %q", u.current)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("update check returned %s", resp.Status)
	}
	var latest struct{ Version string }
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<16)).Decode(&latest); err != nil {
		return err
	}
	newest, ok := parseVersionDate(latest.Version)
	if !ok {
		return fmt.Errorf("unknown latest version %q", latest.Version)
	}
	u.daysBehind.Store(max(0, int64(newest.Sub(current).Hours()/24)))
	return nil
}

func (u *updateChecker) recommended() bool {
	return u != nil && u.daysBehind.Load() > maxDaysBehind
}

// checkInBackground checks once a day.
func (u *updateChecker) checkInBackground(alerts *alerter, logger waLog.Logger) {
	for {
		if err := u.check(context.Background()); err != nil {
			logger.Infof("Couldn't check for updates: %v", err)
		} else if u.recommended() {
			alerts.raise(updateAlert, time.Now())
		}
		time.Sleep(24 * time.Hour)
	}
}

func updateCheckEnabled() bool {
	return !strings.EqualFold(os.Getenv(updateCheckEnv), "off")
}
