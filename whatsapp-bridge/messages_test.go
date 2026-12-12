package main

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var (
	patPhone = types.NewJID("15550000002", types.DefaultUserServer)
	patLID   = types.NewJID("99900000002", types.HiddenUserServer)
	samPhone = types.NewJID("15550000003", types.DefaultUserServer)
	group    = types.NewJID("1600000000", types.GroupServer)
	start    = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
)

type fixture struct {
	*testing.T
	client *whatsmeow.Client
	store  *MessageStore
}

func newFixture(t *testing.T) fixture {
	client, store := testBridge(t)
	if err := client.Store.LIDs.PutLIDMapping(context.Background(), patLID, patPhone); err != nil {
		t.Fatal(err)
	}
	// Stops group names being looked up over the network
	if err := store.StoreChat(group.String(), "Club", start.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	return fixture{t, client, store}
}

func (f fixture) receive(chat, sender types.JID, fromMe bool, id string, minute int, msg *waProto.Message) {
	evt := &events.Message{RawMessage: msg, Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            id, Timestamp: start.Add(time.Duration(minute) * time.Minute),
	}}
	handleMessage(f.client, f.store, evt.UnwrapRaw(), waLog.Noop)
}

func (f fixture) text(sql string, args ...any) string {
	f.Helper()
	var value *string
	if err := f.store.db.QueryRow(sql, args...).Scan(&value); err != nil {
		return "error: " + err.Error()
	}
	if value == nil {
		return "NULL"
	}
	return *value
}

func (f fixture) expect(what, got, want string) {
	f.Helper()
	if got != want {
		f.Errorf("%s: got %q, want %q", what, got, want)
	}
}

func (f fixture) content(id string) string {
	f.Helper()
	return f.text("SELECT content FROM messages WHERE id = ?", id)
}

func text(s string) *waProto.Message { return &waProto.Message{Conversation: proto.String(s)} }

func edit(id, s string) *waProto.Message {
	return &waProto.Message{EditedMessage: &waE2E.FutureProofMessage{Message: &waProto.Message{
		ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String(id)}, EditedMessage: text(s),
		}}}}
}

func revoke(id string) *waProto.Message {
	return &waProto.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String(id)}}}
}

func react(id, emoji string) *waProto.Message {
	return &waProto.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String(id)}, Text: proto.String(emoji)}}
}

func TestCaptionsAndReplies(t *testing.T) {
	f := newFixture(t)
	photo := &waE2E.ImageMessage{Caption: proto.String("the trailer"), URL: proto.String("https://x.net/a?b"), MediaKey: []byte{1}}
	f.receive(patLID, patLID, false, "PHOTO", 0, &waProto.Message{ImageMessage: photo})
	f.receive(patLID, patLID, false, "DOC", 1, &waProto.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{
		Message: &waProto.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("the invoice"), FileName: proto.String("i.pdf")}}}})
	f.receive(patLID, *f.client.Store.ID, true, "REPLY", 2, &waProto.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("yes, that one"), ContextInfo: &waE2E.ContextInfo{
			StanzaID: proto.String("PHOTO"), Participant: proto.String(patLID.String()), QuotedMessage: &waProto.Message{ImageMessage: photo}}}})

	f.expect("caption", f.content("PHOTO"), "the trailer")
	f.expect("document caption", f.content("DOC"), "the invoice")
	f.expect("quote", f.text("SELECT quoted_id || '|' || quoted_sender || '|' || quoted_text FROM messages WHERE id = 'REPLY'"),
		"PHOTO|"+patLID.User+"|the trailer")
	f.expect("no quote", f.text("SELECT quoted_id FROM messages WHERE id = 'PHOTO'"), "NULL")
}

func TestEdits(t *testing.T) {
	f := newFixture(t)
	me := *f.client.Store.ID
	f.receive(group, patLID, false, "A", 0, text("old"))
	f.receive(group, me, true, "MINE", 0, text("mine"))

	f.receive(group, samPhone, false, "E1", 1, edit("A", "forged"))
	f.receive(group, samPhone, false, "E2", 1, edit("MINE", "forged"))
	f.receive(group, me, true, "E3", 1, edit("A", "forged"))
	f.expect("someone else's edit", f.content("A"), "old")
	f.expect("edit of my message", f.content("MINE"), "mine")

	// The same person, this time under their phone number
	f.receive(group, patPhone, false, "E4", 3, edit("A", "new"))
	f.receive(group, patPhone, false, "E5", 2, edit("A", "late arrival"))
	f.expect("edit", f.content("A"), "new")
	f.receive(group, me, true, "E6", 3, edit("MINE", "mine 2"))
	f.expect("own edit", f.content("MINE"), "mine 2")

	f.receive(group, patLID, false, "A", 0, text("old"))
	f.expect("original delivered again", f.content("A"), "new")
	f.receive(group, samPhone, false, "E7", 4, edit("UNKNOWN", "x"))
	f.expect("edits aren't messages", f.text("SELECT COUNT(*) FROM messages"), "2")
}

func TestDeletesAreKept(t *testing.T) {
	f := newFixture(t)
	f.receive(group, patLID, false, "A", 0, text("original"))
	f.receive(group, samPhone, false, "R", 1, react("A", "👍"))
	f.receive(group, patPhone, false, "D", 2, revoke("A"))
	f.expect("kept", f.content("A"), "original")
	f.expect("marked", f.text("SELECT deleted_at IS NOT NULL FROM messages WHERE id = 'A'"), "1")
	f.expect("reactions", f.text("SELECT COUNT(*) FROM reactions"), "1")

	// Still marked if the original is delivered again
	f.receive(group, patLID, false, "A", 0, text("original"))
	f.expect("still marked", f.text("SELECT deleted_at IS NOT NULL FROM messages WHERE id = 'A'"), "1")
}

func TestDeletesAreErased(t *testing.T) {
	f := newFixture(t)
	f.store.eraseDeleted = true
	f.receive(group, patLID, false, "A", 0, text("secret"))
	f.receive(group, samPhone, false, "R", 1, react("A", "👍"))

	f.receive(group, samPhone, false, "D1", 2, revoke("A"))
	f.expect("someone else's deletion", f.content("A"), "secret")

	f.receive(group, patPhone, false, "D2", 3, revoke("A"))
	f.expect("deleted", f.content("A"), "")
	f.expect("marked", f.text("SELECT deleted_at IS NOT NULL FROM messages WHERE id = 'A'"), "1")
	f.expect("reactions", f.text("SELECT COUNT(*) FROM reactions"), "0")

	f.receive(group, patLID, false, "A", 0, text("secret"))
	f.receive(group, patLID, false, "E", 4, edit("A", "secret"))
	f.expect("stays deleted", f.content("A"), "")
}

func TestReactions(t *testing.T) {
	f := newFixture(t)
	f.receive(group, samPhone, false, "A", 0, text("hi"))
	all := "SELECT group_concat(sender || emoji || is_from_me) FROM reactions"

	f.receive(group, patLID, false, "R1", 1, react("A", "👍"))
	f.receive(group, patPhone, false, "R2", 2, react("A", "❤️"))
	f.expect("changed", f.text(all), patPhone.User+"❤️0")
	f.receive(group, patLID, false, "R3", 3, react("A", ""))
	f.expect("removed", f.text(all), "NULL")
	f.receive(group, *f.client.Store.ID, true, "R4", 4, react("A", "😀"))
	f.expect("mine", f.text(all), f.client.Store.ID.User+"😀1")
	f.expect("chat time unchanged", f.text("SELECT COUNT(*) FROM messages"), "1")
}

func TestHistory(t *testing.T) {
	f := newFixture(t)
	if err := f.store.StoreChat(patLID.String(), "Pat", start); err != nil {
		t.Fatal(err)
	}
	web := &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{ID: proto.String("A"), RemoteJID: proto.String(patLID.String()), FromMe: proto.Bool(false)},
		MessageTimestamp: proto.Uint64(uint64(start.Unix())),
		// Disappearing messages are wrapped in another message
		Message: &waProto.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waProto.Message{
			ImageMessage: &waE2E.ImageMessage{Caption: proto.String("a caption")}}}},
		Reactions: []*waWeb.Reaction{{Key: &waCommon.MessageKey{FromMe: proto.Bool(true)}, Text: proto.String("👍")}},
	}
	if stored, err := storeHistoryMessage(f.client, f.store, patLID, web); err != nil || !stored {
		t.Fatalf("stored %v, %v", stored, err)
	}
	f.expect("caption", f.content("A"), "a caption")
	f.expect("reaction", f.text("SELECT emoji FROM reactions WHERE is_from_me"), "👍")

	web.Message = nil
	web.MessageStubType = waWeb.WebMessageInfo_REVOKE.Enum()
	if _, err := storeHistoryMessage(f.client, f.store, patLID, web); err != nil {
		t.Fatal(err)
	}
	f.expect("kept", f.content("A"), "a caption")
	f.expect("marked", f.text("SELECT deleted_at IS NOT NULL FROM messages WHERE id = 'A'"), "1")

	// Older history must not move the chat back in time
	if err := f.store.StoreChat(patLID.String(), "Pat", start.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	var last time.Time
	f.store.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", patLID.String()).Scan(&last)
	if !last.Equal(start) {
		t.Errorf("last message time is %v", last)
	}
}

func TestCustomNames(t *testing.T) {
	f := newFixture(t)
	f.receive(patLID, patLID, false, "A", 0, text("hi"))
	if err := f.store.setCustomName([]string{patPhone.String(), patLID.String()}, " Pat\nSmith "); err != nil {
		t.Fatal(err)
	}
	name := "SELECT name FROM chats WHERE jid = ?"
	f.expect("named", f.text(name, patLID.String()), "Pat Smith")
	f.receive(patLID, patLID, false, "B", 1, text("hi again"))
	f.expect("kept", f.text(name, patLID.String()), "Pat Smith")

	// Named before they have a chat
	if err := f.store.setCustomName([]string{samPhone.String()}, "Sam"); err != nil {
		t.Fatal(err)
	}
	f.receive(samPhone, samPhone, false, "C", 2, text("hi"))
	f.expect("new chat", f.text(name, samPhone.String()), "Sam")

	for _, bad := range []string{"", "  ", "12345", strings.Repeat("x", 101)} {
		if f.store.setCustomName([]string{samPhone.String()}, bad) == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	for _, bad := range [][]string{nil, {"nobody"}, {"status@broadcast"}} {
		if f.store.setCustomName(bad, "X") == nil {
			t.Errorf("JIDs %q accepted", bad)
		}
	}
}

func TestMigration(t *testing.T) {
	t.Chdir(t.TempDir())
	os.Mkdir("store", 0700)
	db, err := sql.Open("sqlite3", "file:store/messages.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
			media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid), FOREIGN KEY (chat_jid) REFERENCES chats(jid));
		INSERT INTO chats VALUES ('1@lid', 'Pat', '2026-01-01 10:00:00+00:00');
		INSERT INTO messages (id, chat_jid, content) VALUES ('A', '1@lid', 'kept');`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 { // The second time there is nothing to do
		store, err := NewMessageStore()
		if err != nil {
			t.Fatal(err)
		}
		var content string
		if err := store.db.QueryRow("SELECT content FROM messages WHERE deleted_at IS NULL AND quoted_id IS NULL").Scan(&content); err != nil || content != "kept" {
			t.Fatalf("content %q, %v", content, err)
		}
		store.Close()
	}
}

func TestConnectionStatus(t *testing.T) {
	var shown []string
	status := newConnectionStatus(testAlerter(t, &shown))
	for _, step := range []struct {
		evt  any
		want string
	}{
		{&events.Message{}, stateStarting},
		{&events.Connected{}, stateConnected},
		{&events.Disconnected{}, stateDisconnected},
		{&events.Connected{}, stateConnected},
		{&events.LoggedOut{}, stateUnlinked},
		{&events.Disconnected{}, stateUnlinked},
	} {
		status.handleEvent(step.evt)
		if got, _ := status.get(); got != step.want {
			t.Errorf("after %T: %s, want %s", step.evt, got, step.want)
		}
	}
	if len(shown) != 1 || shown[0] != alertTexts[stateUnlinked] {
		t.Errorf("alerts: %q", shown)
	}
}
