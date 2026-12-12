package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	maxQuoteRunes = 300
	maxNameRunes  = 100

	eraseDeletedEnv = "WHATSAPP_ERASE_DELETED" // "on" erases deleted messages
)

var errNotAllowed = errors.New("sender isn't allowed to change that message")

// migrate adds what newer versions need to a database made by an older one.
func (store *MessageStore) migrate() error {
	existing := map[string]bool{}
	rows, err := store.db.Query("SELECT name FROM pragma_table_info('messages')")
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, column := range []struct{ name, kind string }{
		{"quoted_id", "TEXT"}, {"quoted_sender", "TEXT"}, {"quoted_text", "TEXT"},
		{"edited_at", "TIMESTAMP"}, {"deleted_at", "TIMESTAMP"},
	} {
		if !existing[column.name] {
			if _, err := store.db.Exec("ALTER TABLE messages ADD COLUMN " + column.name + " " + column.kind); err != nil {
				return err
			}
		}
	}

	_, err = store.db.Exec(`
		CREATE TABLE IF NOT EXISTS reactions (
			message_id TEXT,
			chat_jid TEXT,
			sender TEXT,
			emoji TEXT,
			is_from_me BOOLEAN,
			timestamp TIMESTAMP,
			PRIMARY KEY (message_id, chat_jid, sender)
		);

		-- What was said in voice notes. The text is NULL if it hasn't worked yet.
		CREATE TABLE IF NOT EXISTS transcripts (
			message_id TEXT,
			chat_jid TEXT,
			text TEXT,
			attempts INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (message_id, chat_jid)
		);

		-- Names the user chose. These win over every other source.
		CREATE TABLE IF NOT EXISTS custom_names (
			jid TEXT PRIMARY KEY,
			name TEXT NOT NULL
		);
	`)
	if err != nil {
		return err
	}
	return store.convertTimesToUTC()
}

// convertTimesToUTC rewrites times saved with another offset. They are stored
// and sorted as text, so summer and winter times mixed together end up in the
// wrong order.
func (store *MessageStore) convertTimesToUTC() error {
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, column := range []struct{ table, name string }{{"messages", "timestamp"}, {"chats", "last_message_time"}} {
		where := " WHERE " + column.name + " NOT LIKE '%+00:00'"
		rows, err := tx.Query("SELECT rowid, " + column.name + " FROM " + column.table + where)
		if err != nil {
			return err
		}
		times := map[int64]time.Time{}
		for rows.Next() {
			var id int64
			var at time.Time
			if err := rows.Scan(&id, &at); err != nil {
				rows.Close()
				return err
			}
			times[id] = at.UTC()
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for id, at := range times {
			if _, err := tx.Exec("UPDATE "+column.table+" SET "+column.name+" = ? WHERE rowid = ?", at, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// messageContext returns the part of a message that says what it replies to.
func messageContext(msg *waProto.Message) *waE2E.ContextInfo {
	for _, info := range []*waE2E.ContextInfo{
		msg.GetExtendedTextMessage().GetContextInfo(),
		msg.GetImageMessage().GetContextInfo(),
		msg.GetVideoMessage().GetContextInfo(),
		msg.GetAudioMessage().GetContextInfo(),
		msg.GetDocumentMessage().GetContextInfo(),
		msg.GetPtvMessage().GetContextInfo(),
		msg.GetStickerMessage().GetContextInfo(),
		msg.GetLocationMessage().GetContextInfo(),
		msg.GetContactMessage().GetContextInfo(),
		msg.GetContactsArrayMessage().GetContextInfo(),
		pollOf(msg).GetContextInfo(),
	} {
		if info != nil {
			return info
		}
	}
	return nil
}

// storeQuote records which message a reply is answering. The quoted text is
// kept because the original may be older than the local history.
func (store *MessageStore) storeQuote(id, chatJID string, info *waE2E.ContextInfo) error {
	if info.GetStanzaID() == "" || info.GetQuotedMessage() == nil {
		return nil
	}
	sender := info.GetParticipant()
	if jid, err := types.ParseJID(sender); err == nil {
		sender = jid.User
	}
	text := extractTextContent(info.GetQuotedMessage())
	if text == "" {
		if mediaType, _, _, _, _, _, _ := extractMediaInfo(info.GetQuotedMessage()); mediaType != "" {
			text = "[" + mediaType + "]"
		}
	}
	if runes := []rune(text); len(runes) > maxQuoteRunes {
		text = string(runes[:maxQuoteRunes]) + "…"
	}
	_, err := store.db.Exec(
		"UPDATE messages SET quoted_id = ?, quoted_sender = ?, quoted_text = ? WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL",
		info.GetStanzaID(), sender, text, id, chatJID)
	return err
}

// storedMessage is what's needed to decide who may change a message.
type storedMessage struct {
	chatJID  string
	sender   string
	isFromMe bool
}

// findMessage looks a message up under either ID its chat may be stored as.
func findMessage(client *whatsmeow.Client, store *MessageStore, chat types.JID, id string) (storedMessage, error) {
	chat = chat.ToNonAD()
	var found storedMessage
	err := store.db.QueryRow(
		"SELECT chat_jid, sender, is_from_me FROM messages WHERE id = ? AND chat_jid IN (?, ?) LIMIT 1",
		id, chat.String(), alternateJID(client, chat).String(),
	).Scan(&found.chatJID, &found.sender, &found.isFromMe)
	return found, err
}

// userPart strips the server and device from a stored sender.
func userPart(sender string) string {
	sender, _, _ = strings.Cut(sender, "@")
	sender, _, _ = strings.Cut(sender, ":")
	return sender
}

// senderUsers lists every ID the sender of an event is known by.
func senderUsers(client *whatsmeow.Client, source types.MessageSource) map[string]bool {
	users := map[string]bool{}
	for _, jid := range []types.JID{source.Sender, source.SenderAlt, alternateJID(client, source.Sender.ToNonAD())} {
		if jid.User != "" {
			users[jid.User] = true
		}
	}
	return users
}

// isAuthor reports whether an event came from whoever wrote a stored message.
// Anyone can send an edit that names someone else's message, so check.
func isAuthor(client *whatsmeow.Client, source types.MessageSource, msg storedMessage) bool {
	if source.IsFromMe || msg.isFromMe {
		return source.IsFromMe && msg.isFromMe
	}
	return senderUsers(client, source)[userPart(msg.sender)]
}

// isGroupAdmin reports whether the sender of an event can delete other
// people's messages in the group.
func isGroupAdmin(client *whatsmeow.Client, source types.MessageSource) bool {
	if source.Chat.Server != types.GroupServer {
		return false
	}
	group, err := client.GetGroupInfo(context.Background(), source.Chat)
	if err != nil {
		return false
	}
	users := senderUsers(client, source)
	for _, p := range group.Participants {
		if (p.IsAdmin || p.IsSuperAdmin) && (users[p.JID.User] || users[p.LID.User] || users[p.PhoneNumber.User]) {
			return true
		}
	}
	return false
}

func applyEdit(client *whatsmeow.Client, store *MessageStore, source types.MessageSource, id string, edited *waProto.Message, at time.Time) error {
	text := extractTextContent(edited)
	if text == "" {
		return nil
	}
	msg, err := findMessage(client, store, source.Chat, id)
	if err != nil {
		return err
	}
	if !isAuthor(client, source, msg) {
		return errNotAllowed
	}
	at = at.UTC()
	_, err = store.db.Exec(`UPDATE messages SET content = ?, edited_at = ?
		WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL AND (edited_at IS NULL OR edited_at <= ?)`,
		text, at, id, msg.chatJID, at)
	return err
}

func applyDelete(client *whatsmeow.Client, store *MessageStore, source types.MessageSource, id string, at time.Time) error {
	msg, err := findMessage(client, store, source.Chat, id)
	if err != nil {
		return err
	}
	if !isAuthor(client, source, msg) && !isGroupAdmin(client, source) {
		return errNotAllowed
	}
	return store.markDeleted(id, msg.chatJID, at)
}

// markDeleted records that a message was deleted. What it said is kept, unless
// the user has chosen to erase deleted messages.
func (store *MessageStore) markDeleted(id, chatJID string, at time.Time) error {
	if !store.eraseDeleted {
		_, err := store.db.Exec("UPDATE messages SET deleted_at = ? WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL",
			at.UTC(), id, chatJID)
		return err
	}

	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE messages SET content = '', filename = '', url = '', media_key = NULL,
		file_sha256 = NULL, file_enc_sha256 = NULL, file_length = 0,
		quoted_id = NULL, quoted_sender = NULL, quoted_text = NULL, deleted_at = ?
		WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL`, at.UTC(), id, chatJID); err != nil {
		return err
	}
	for _, table := range []string{"reactions", "transcripts"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE message_id = ? AND chat_jid = ?", id, chatJID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// applyReaction saves a reaction. Each person has at most one per message, and
// an empty emoji takes it back.
func applyReaction(client *whatsmeow.Client, store *MessageStore, source types.MessageSource, id, emoji string, at time.Time) error {
	msg, err := findMessage(client, store, source.Chat, id)
	if err != nil {
		return err
	}

	// Store one ID per person, so a changed reaction replaces the old one
	sender := source.Sender.User
	if source.IsFromMe && client.Store.ID != nil {
		sender = client.Store.ID.User
	} else if source.Sender.Server == types.HiddenUserServer {
		if phone := alternateJID(client, source.Sender.ToNonAD()); !phone.IsEmpty() {
			sender = phone.User
		} else if source.SenderAlt.Server == types.DefaultUserServer {
			sender = source.SenderAlt.User
		}
	}

	if emoji == "" {
		_, err = store.db.Exec("DELETE FROM reactions WHERE message_id = ? AND chat_jid = ? AND sender = ?", id, msg.chatJID, sender)
		return err
	}
	_, err = store.db.Exec(
		"INSERT OR REPLACE INTO reactions (message_id, chat_jid, sender, emoji, is_from_me, timestamp) VALUES (?, ?, ?, ?, ?, ?)",
		id, msg.chatJID, sender, emoji, source.IsFromMe, at.UTC())
	return err
}

// handleMessageChange deals with events that change an earlier message, rather
// than being messages themselves. It reports whether the event was one.
func handleMessageChange(client *whatsmeow.Client, store *MessageStore, evt *events.Message, logger waLog.Logger) bool {
	ctx := context.Background()
	source, at := evt.Info.MessageSource, evt.Info.Timestamp
	var action string
	var err error

	// Some edits and reactions arrive with an extra layer of encryption
	msg := evt.Message
	var editTarget string
	if secret := msg.GetSecretEncryptedMessage(); secret != nil {
		if secret.GetSecretEncType() != waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
			return true
		}
		editTarget = secret.GetTargetMessageKey().GetID()
		if msg, err = client.DecryptSecretEncryptedMessage(ctx, evt); err != nil {
			logger.Warnf("Failed to decrypt an edit: %v", err)
			return true
		}
	}
	reaction := msg.GetReactionMessage()
	if msg.GetEncReactionMessage() != nil {
		target := msg.GetEncReactionMessage().GetTargetMessageKey()
		if reaction, err = client.DecryptReaction(ctx, evt); err != nil {
			logger.Warnf("Failed to decrypt a reaction: %v", err)
			return true
		}
		reaction.Key = target
	}

	protocol := msg.GetProtocolMessage()
	switch {
	case reaction != nil:
		action = "reaction"
		err = applyReaction(client, store, source, reaction.GetKey().GetID(), reaction.GetText(), at)
	case protocol != nil && protocol.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT:
		action = "edit"
		err = applyEdit(client, store, source, protocol.GetKey().GetID(), protocol.GetEditedMessage(), at)
	case protocol != nil && protocol.Type != nil && protocol.GetType() == waE2E.ProtocolMessage_REVOKE:
		action = "deletion"
		err = applyDelete(client, store, source, protocol.GetKey().GetID(), at)
	case editTarget != "":
		action = "edit"
		err = applyEdit(client, store, source, editTarget, msg, at)
	case protocol != nil:
		return true // Housekeeping between devices
	default:
		return false
	}

	if errors.Is(err, sql.ErrNoRows) {
		logger.Infof("Ignored a %s for a message that isn't in the local history", action)
	} else if err != nil {
		logger.Warnf("Ignored a %s: %v", action, err)
	}
	return true
}

// storeHistoryMessage saves one message from a history sync, and reports
// whether there was anything to save.
func storeHistoryMessage(client *whatsmeow.Client, store *MessageStore, chat types.JID, web *waWeb.WebMessageInfo) (bool, error) {
	if web.GetKey().GetID() == "" || web.GetMessageTimestamp() == 0 {
		return false, nil
	}
	chatJID := chat.String()
	if web.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
		at := time.Unix(int64(web.GetMessageTimestamp()), 0)
		return false, store.markDeleted(web.GetKey().GetID(), chatJID, at)
	}
	if web.GetMessage() == nil {
		return false, nil
	}
	evt, err := client.ParseWebMessage(chat, web)
	if err != nil {
		return false, err
	}

	content := extractTextContent(evt.Message)
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(evt.Message)
	if content == "" && mediaType == "" {
		return false, nil
	}
	sender := evt.Info.Sender.User
	if evt.Info.IsFromMe {
		sender = client.Store.ID.User
	}
	if err := store.StoreMessage(evt.Info.ID, chatJID, sender, content, evt.Info.Timestamp, evt.Info.IsFromMe,
		mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength); err != nil {
		return false, err
	}
	if err := store.storeQuote(evt.Info.ID, chatJID, messageContext(evt.Message)); err != nil {
		return true, err
	}

	for _, reaction := range web.GetReactions() {
		key := reaction.GetKey()
		source := types.MessageSource{Chat: chat, Sender: chat, IsFromMe: key.GetFromMe()}
		if key.GetParticipant() != "" {
			if source.Sender, err = types.ParseJID(key.GetParticipant()); err != nil {
				continue
			}
		} else if chat.Server == types.GroupServer && !source.IsFromMe {
			continue // No way to tell who it was
		}
		at := time.UnixMilli(reaction.GetSenderTimestampMS())
		if err := applyReaction(client, store, source, evt.Info.ID, reaction.GetText(), at); err != nil {
			return true, err
		}
	}
	return true, nil
}

// customName returns the name the user gave a person or group, if any.
func (store *MessageStore) customName(jids ...types.JID) string {
	for _, jid := range jids {
		var name string
		if store.db.QueryRow("SELECT name FROM custom_names WHERE jid = ?", jid.String()).Scan(&name) == nil {
			return name
		}
	}
	return ""
}

// setCustomName names a person or group. A person may have several JIDs.
func (store *MessageStore) setCustomName(jids []string, name string) error {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, name))
	if name == "" || isNumericName(name) {
		return errors.New("a name needs at least one letter or symbol")
	}
	if len([]rune(name)) > maxNameRunes {
		return fmt.Errorf("a name can be at most %d characters", maxNameRunes)
	}
	if len(jids) == 0 || len(jids) > 2 {
		return errors.New("expected one person or group")
	}

	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, text := range jids {
		jid, err := types.ParseJID(text)
		if err != nil || jid.User == "" {
			return fmt.Errorf("invalid JID %q", text)
		}
		switch jid.Server {
		case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
		default:
			return fmt.Errorf("can't name %q", text)
		}
		jid = jid.ToNonAD()
		if _, err := tx.Exec("INSERT OR REPLACE INTO custom_names (jid, name) VALUES (?, ?)", jid.String(), name); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE chats SET name = ? WHERE jid = ?", name, jid.String()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
