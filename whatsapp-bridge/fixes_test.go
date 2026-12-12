package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func testAlerter(t *testing.T, shown *[]string) *alerter {
	return &alerter{path: filepath.Join(t.TempDir(), "alerts.json"), logger: waLog.Noop, notify: func(text string) error {
		*shown = append(*shown, text)
		return nil
	}}
}

func TestSpecialMessages(t *testing.T) {
	poll := &waE2E.PollCreationMessage{Name: proto.String("Pizza?"), Options: []*waE2E.PollCreationMessage_Option{
		{OptionName: proto.String("Yes")}, {OptionName: proto.String("No")}}}
	pat := &waE2E.ContactMessage{DisplayName: proto.String("Pat"), Vcard: proto.String(
		"BEGIN:VCARD\r\nFN:Pat\r\nitem1.TEL;waid=15550000002:+1 555 000 0002\r\nTEL;type=CELL:+353 1\r\nEND:VCARD")}
	f := newFixture(t)
	for i, c := range []struct {
		msg           *waProto.Message
		kind, content string
	}{
		{&waProto.Message{LocationMessage: &waE2E.LocationMessage{Name: proto.String("The Yard"), Address: proto.String("Main St"),
			DegreesLatitude: proto.Float64(53.5), DegreesLongitude: proto.Float64(-7.25)}}, "location", "The Yard, Main St, 53.500000,-7.250000"},
		{&waProto.Message{LiveLocationMessage: &waE2E.LiveLocationMessage{
			DegreesLatitude: proto.Float64(1), DegreesLongitude: proto.Float64(2)}}, "live location", "1.000000,2.000000"},
		{&waProto.Message{ContactMessage: pat}, "contact", "Pat: +1 555 000 0002, +353 1"},
		{&waProto.Message{ContactsArrayMessage: &waE2E.ContactsArrayMessage{Contacts: []*waE2E.ContactMessage{
			pat, {DisplayName: proto.String("Sam")}}}}, "contacts", "Pat: +1 555 000 0002, +353 1; Sam"},
		{&waProto.Message{PollCreationMessage: poll}, "poll", "Pizza? Options: Yes; No"},
		{&waProto.Message{PollCreationMessageV3: poll}, "poll", "Pizza? Options: Yes; No"},
		{&waProto.Message{EventMessage: &waE2E.EventMessage{Name: proto.String("Match"), IsCanceled: proto.Bool(true)}}, "event", "Match, cancelled"},
		{&waProto.Message{StickerMessage: &waE2E.StickerMessage{URL: proto.String("https://x.net/a?b")}}, "sticker", ""},
		{&waProto.Message{PtvMessage: &waE2E.VideoMessage{}}, "video", ""},
	} {
		id := string(rune('A' + i))
		f.receive(samPhone, samPhone, false, id, i, c.msg)
		f.expect("kind", f.text("SELECT media_type FROM messages WHERE id = ?", id), c.kind)
		f.expect("content", f.content(id), c.content)
	}
	f.receive(samPhone, samPhone, false, "Z", 50, &waProto.Message{})
	f.expect("empty messages are still skipped", f.text("SELECT COUNT(*) FROM messages"), "9")
}

func TestTimesAreUTC(t *testing.T) {
	f := newFixture(t)
	summer := time.FixedZone("IST", 3600)
	at := time.Date(2026, 7, 1, 10, 0, 0, 0, summer)
	if err := f.store.StoreChat("1@lid", "Pat", at); err != nil {
		t.Fatal(err)
	}
	if err := f.store.StoreMessage("NEW", "1@lid", "1", "x", at, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	stored := "SELECT CAST(timestamp AS TEXT) FROM messages WHERE id = ?"
	f.expect("new", f.text(stored, "NEW"), "2026-07-01 09:00:00+00:00")

	// As an older version would have saved them
	for _, statement := range []string{
		"INSERT INTO messages (id, chat_jid, timestamp) VALUES ('OLD', '1@lid', '2026-07-01 00:30:00+01:00')",
		"UPDATE chats SET last_message_time = '2026-07-01 00:30:00+01:00' WHERE jid = '1@lid'",
	} {
		if _, err := f.store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := f.store.migrate(); err != nil {
			t.Fatal(err)
		}
		f.expect("old", f.text(stored, "OLD"), "2026-06-30 23:30:00+00:00")
		f.expect("chat", f.text("SELECT CAST(last_message_time AS TEXT) FROM chats WHERE jid = '1@lid'"), "2026-06-30 23:30:00+00:00")
	}
}

func TestAlerts(t *testing.T) {
	var shown []string
	alerts := testAlerter(t, &shown)
	expect := func(what string, want int) {
		t.Helper()
		if len(shown) != want {
			t.Errorf("%s: %d alerts, want %d", what, len(shown), want)
		}
	}
	alerts.raise(stateDisconnected, start)
	expect("a brief disconnection", 0)
	alerts.raise(stateUnlinked, start)
	expect("unlinked", 1)
	// A restart makes a new alerter from the same file
	alerts = &alerter{path: alerts.path, notify: alerts.notify, logger: waLog.Noop}
	alerts.raise(stateUnlinked, start.Add(time.Hour))
	expect("same problem after a restart", 1)
	alerts.raise(stateUnlinked, start.Add(25*time.Hour))
	expect("a day later", 2)
	alerts.raise(updateAlert, start)
	expect("update", 3)
	alerts.clear()
	alerts.raise(stateUnlinked, start.Add(26*time.Hour))
	expect("unlinked again after reconnecting", 4)
	alerts.raise(updateAlert, start.Add(26*time.Hour))
	expect("update again too soon", 4)

	alerts.clear()
	notify := alerts.notify
	alerts.notify = func(string) error { return errors.New("failed") }
	alerts.raise(stateUnlinked, start)
	alerts.notify = notify
	alerts.raise(stateUnlinked, start)
	expect("retried if it couldn't be shown", 5)
}

func TestUpdateCheck(t *testing.T) {
	latest, code := "v0.0.0-20261209130540-c9d56b97bb4c", http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		w.Write([]byte(`{"Version":"` + latest + `"}`))
	}))
	defer server.Close()
	for current, want := range map[string]bool{
		"v0.0.0-20250318233852-06705625cf82": true,
		"v0.0.0-20261120000000-06705625cf82": false,
		"v0.0.0-20261210000000-06705625cf82": false, // Newer than the published one
	} {
		u := &updateChecker{current: current, url: server.URL}
		if err := u.check(context.Background()); err != nil || u.recommended() != want {
			t.Errorf("%s: %v, %v", current, u.recommended(), err)
		}
	}
	old := &updateChecker{current: "v0.0.0-20250318233852-06705625cf82", url: server.URL}
	code = http.StatusInternalServerError
	if err := old.check(context.Background()); err == nil || old.recommended() {
		t.Error("failed check treated as a result")
	}
	if (*updateChecker)(nil).recommended() {
		t.Error("update recommended with checks off")
	}
	if err := (&updateChecker{current: "(devel)", url: server.URL}).check(context.Background()); err == nil {
		t.Error("unknown version accepted")
	}
}
