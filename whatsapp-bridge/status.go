package main

import (
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

// Connection states reported to the MCP server
const (
	stateStarting     = "starting"
	stateConnected    = "connected"
	stateDisconnected = "disconnected"
	stateUnlinked     = "unlinked"
	stateReplaced     = "replaced"
	stateOutdated     = "outdated"
	stateBanned       = "banned"
)

// connectionStatus remembers the last thing WhatsApp said about the connection.
type connectionStatus struct {
	mu      sync.Mutex
	state   string
	since   time.Time
	alerts  *alerter
	updates *updateChecker // nil if update checks are turned off
}

func newConnectionStatus(alerts *alerter) *connectionStatus {
	return &connectionStatus{state: stateStarting, since: time.Now(), alerts: alerts}
}

func (s *connectionStatus) set(state string) {
	s.mu.Lock()
	changed := s.state != state
	if changed {
		s.state, s.since = state, time.Now()
	}
	s.mu.Unlock()

	if !changed {
		return
	}
	if state == stateConnected {
		s.alerts.clear()
	} else {
		s.alerts.raise(state, time.Now())
	}
}

func (s *connectionStatus) get() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.since
}

func (s *connectionStatus) handleEvent(evt interface{}) {
	switch evt.(type) {
	case *events.Connected:
		s.set(stateConnected)
	case *events.LoggedOut:
		s.set(stateUnlinked)
	case *events.StreamReplaced:
		s.set(stateReplaced)
	case *events.ClientOutdated:
		s.set(stateOutdated)
	case *events.TemporaryBan:
		s.set(stateBanned)
	case *events.Disconnected, *events.KeepAliveTimeout:
		// Unlinking also disconnects: keep the more useful reason
		if state, _ := s.get(); state == stateConnected {
			s.set(stateDisconnected)
		}
	case *events.KeepAliveRestored:
		s.set(stateConnected)
	}
}

// StatusResponse is the reply to a status request.
type StatusResponse struct {
	State             string    `json:"state"`
	Since             time.Time `json:"since"`
	UpdateRecommended bool      `json:"update_recommended"`
}

func (s *connectionStatus) report(client *whatsmeow.Client) StatusResponse {
	state, since := s.get()
	if state == stateConnected && !client.IsConnected() {
		state = stateDisconnected
	}
	return StatusResponse{State: state, Since: since, UpdateRecommended: s.updates.recommended()}
}
