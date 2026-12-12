package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestAPIToken(t *testing.T) {
	dir := t.TempDir()
	token, err := loadOrCreateAPIToken(dir)
	if err != nil || len(token) != 64 {
		t.Fatalf("token %q, err %v", token, err)
	}
	if again, _ := loadOrCreateAPIToken(dir); again != token {
		t.Fatal("token changed on restart")
	}
	if info, _ := os.Stat(filepath.Join(dir, apiTokenFile)); info.Mode().Perm() != 0600 {
		t.Fatalf("token file mode %v", info.Mode())
	}

	called := false
	handler := requireToken(token, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	for header, want := range map[string]int{
		"":                http.StatusUnauthorized,
		"Bearer wrong":    http.StatusUnauthorized,
		token:             http.StatusUnauthorized,
		"Bearer " + token: http.StatusOK,
	} {
		called = false
		// What a web page can send without a CORS preflight
		req := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(`{"recipient":"1","message":"x"}`))
		req.Header.Set("Content-Type", "text/plain")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want || called != (want == http.StatusOK) {
			t.Errorf("header %q: got %d, handler called %v", header, rec.Code, called)
		}
	}
}

func TestReadOutboxFile(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	outbox := filepath.Join(base, "outbox")
	write := func(path string) {
		os.MkdirAll(filepath.Dir(path), 0700)
		if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(outbox, "ok.txt"))
	write(filepath.Join(outbox, "sub", "ok.txt"))
	write(filepath.Join(base, "secret.txt"))
	write(filepath.Join(base, "outbox-other", "secret.txt"))
	os.Symlink(filepath.Join(base, "secret.txt"), filepath.Join(outbox, "link.txt"))
	os.Symlink(base, filepath.Join(outbox, "linkdir"))

	for _, path := range []string{"ok.txt", filepath.Join(outbox, "ok.txt"), filepath.Join(outbox, "sub", "ok.txt")} {
		if data, err := readOutboxFile(outbox, path); err != nil || string(data) != "data" {
			t.Errorf("%s should be allowed: %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(base, "secret.txt"),
		filepath.Join(base, "outbox-other", "secret.txt"),
		outbox + "/../secret.txt",
		"../secret.txt",
		filepath.Join(outbox, "link.txt"),
		filepath.Join(outbox, "linkdir", "secret.txt"),
		outbox,
		filepath.Join(outbox, "missing.txt"),
	} {
		if _, err := readOutboxFile(outbox, path); err == nil {
			t.Errorf("%s should be refused", path)
		}
	}
}

func TestMediaFilePath(t *testing.T) {
	const chat = "123@s.whatsapp.net"
	for _, name := range []string{
		"../../../.zshrc", "/etc/passwd", `..\..\x`, "..", ".", "", "a\x00b\n.txt", ".hidden",
		strings.Repeat("é", 400) + ".pdf", "normal file.pdf",
	} {
		for _, id := range []string{"ABC", "../../x"} {
			path := mediaFilePath("store", chat, id, name)
			if filepath.Dir(path) != filepath.Join("store", chat) {
				t.Errorf("%q escaped to %q", name, path)
			}
			if len(filepath.Base(path)) > 200 {
				t.Errorf("name too long: %d", len(filepath.Base(path)))
			}
		}
	}
	if !strings.HasSuffix(mediaFilePath("store", chat, "A", strings.Repeat("x", 400)+".pdf"), ".pdf") {
		t.Error("extension lost")
	}
	if mediaFilePath("store", chat, "A", "image.jpg") == mediaFilePath("store", chat, "B", "image.jpg") {
		t.Error("two messages share a file")
	}
}

func TestDirectPathFromURL(t *testing.T) {
	got, err := directPathFromURL("https://mmg.whatsapp.net/v/t62/1_n.enc?ccb=11-4&oh=01_Q5&oe=68&_nc_sid=5e")
	if err != nil || got != "/v/t62/1_n.enc?ccb=11-4&oh=01_Q5&oe=68&_nc_sid=5e" {
		t.Errorf("got %q, %v", got, err)
	}
	if got, _ := directPathFromURL("https://mmg.whatsapp.net/v/x"); got != "/v/x?" {
		t.Errorf("got %q", got)
	}
	if _, err := directPathFromURL(""); err == nil {
		t.Error("empty URL accepted")
	}
}

func TestStoreSentMessage(t *testing.T) {
	client, messages := testBridge(t)
	ctx := context.Background()
	me := *client.Store.ID

	phone := types.NewJID("15550000002", types.DefaultUserServer)
	lid := types.NewJID("99900000002", types.HiddenUserServer)
	if err := client.Store.LIDs.PutLIDMapping(ctx, lid, phone); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := messages.StoreChat(lid.String(), "Pat", old); err != nil {
		t.Fatal(err)
	}
	if err := messages.StoreMessage("OLD", lid.String(), lid.User, "hi", old, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}

	// Sent to the phone number, but the chat is under the private ID
	resp := whatsmeow.SendResponse{ID: "NEW", Timestamp: time.Now(), Chat: phone}
	msg := &waProto.Message{Conversation: proto.String("hello")}
	if err := storeSentMessage(client, messages, phone, resp, "hello", msg, waLog.Noop); err != nil {
		t.Fatal(err)
	}

	var chats int
	var fromMe bool
	var chatJID, name, content, sender string
	messages.db.QueryRow("SELECT COUNT(*) FROM chats").Scan(&chats)
	if err := messages.db.QueryRow(`SELECT m.chat_jid, c.name, m.content, m.sender, m.is_from_me FROM messages m
		JOIN chats c ON c.jid = m.chat_jid AND c.last_message_time = m.timestamp WHERE m.id = 'NEW'`).
		Scan(&chatJID, &name, &content, &sender, &fromMe); err != nil {
		t.Fatal(err)
	}
	if chats != 1 || chatJID != lid.String() || name != "Pat" || content != "hello" || sender != me.User || !fromMe {
		t.Errorf("chats=%d chat=%s name=%s content=%s sender=%s fromMe=%v", chats, chatJID, name, content, sender, fromMe)
	}

	// Someone with no chat yet gets a new one
	stranger := types.NewJID("15550000003", types.DefaultUserServer)
	if got := chatForRecipient(client, messages, stranger, types.EmptyJID); got != stranger {
		t.Errorf("got %s", got)
	}
}

// testBridge returns an unconnected client and an empty store in a temporary folder
func testBridge(t *testing.T) (*whatsmeow.Client, *MessageStore) {
	t.Helper()
	t.Chdir(t.TempDir())
	ctx := context.Background()
	messages, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { messages.Close() })
	container, err := sqlstore.New(ctx, "sqlite3", "file:store/whatsapp.db?_foreign_keys=on", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { container.Close() })
	device := container.NewDevice()
	me := types.NewJID("15550000001", types.DefaultUserServer)
	device.ID = &me
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{1},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := container.PutDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	return whatsmeow.NewClient(device, waLog.Noop), messages
}
