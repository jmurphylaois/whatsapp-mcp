package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	transcribeEnv      = "WHATSAPP_TRANSCRIBE" // "off" turns transcription off
	modelEnv           = "WHISPER_MODEL"
	defaultModel       = "models/ggml-large-v3-turbo-q5_0.bin"
	maxAudioBytes      = 50 << 20
	maxAudioSeconds    = "3600"
	transcribeTimeout  = 15 * time.Minute
	transcribeAttempts = 3
	// WhatsApp deletes media from its servers after a while, so there is no
	// point working through very old voice notes
	transcribeMaxAge = 60 * 24 * time.Hour
)

var errNoTranscriber = errors.New("transcription isn't set up: see 'Voice notes' in the README")

// transcriber turns voice notes into text with whisper.cpp, on this computer.
type transcriber struct {
	whisper, ffmpeg, model string
	mu                     sync.Mutex // One at a time: it uses a lot of the machine
}

// newTranscriber returns nil if transcription is turned off or not installed.
func newTranscriber() *transcriber {
	if strings.EqualFold(os.Getenv(transcribeEnv), "off") {
		return nil
	}
	t := &transcriber{whisper: findProgram("whisper-cli"), ffmpeg: findProgram("ffmpeg"), model: os.Getenv(modelEnv)}
	if t.model == "" {
		t.model = defaultModel
	}
	if _, err := os.Stat(t.model); err != nil || t.whisper == "" || t.ffmpeg == "" {
		return nil
	}
	return t
}

// findProgram also looks where Homebrew installs, which isn't on the PATH of
// a background service.
func findProgram(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

func (t *transcriber) transcribe(ctx context.Context, audio []byte) (string, error) {
	if t == nil {
		return "", errNoTranscriber
	}
	if len(audio) > maxAudioBytes {
		return "", errors.New("the recording is too large")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, transcribeTimeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "whatsapp-voice-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	input, wav := filepath.Join(dir, "input"), filepath.Join(dir, "audio.wav")
	if err := os.WriteFile(input, audio, 0600); err != nil {
		return "", err
	}

	// The file comes from someone else, so only allow plain audio formats and
	// nothing that can point ffmpeg at other files
	if _, err := run(ctx, t.ffmpeg, "-nostdin", "-v", "error",
		"-protocol_whitelist", "file", "-format_whitelist", "ogg,mp3,mov,aac,wav,flac,amr",
		"-i", input, "-vn", "-t", maxAudioSeconds, "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav); err != nil {
		return "", fmt.Errorf("couldn't read the recording: %w", err)
	}
	text, err := run(ctx, t.whisper, "-m", t.model, "-f", wav, "-l", "auto", "-nt", "-np", "-sns")
	if err != nil {
		return "", fmt.Errorf("couldn't transcribe the recording: %w", err)
	}
	return strings.Join(strings.Fields(text), " "), nil
}

func run(ctx context.Context, program string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, program, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return "", fmt.Errorf("%w: %s", err, lines[len(lines)-1])
	}
	return stdout.String(), nil
}

type voiceNote struct{ id, chatJID string }

// nextVoiceNote finds the newest recording still to be transcribed.
func (store *MessageStore) nextVoiceNote(since time.Time) (voiceNote, bool) {
	var note voiceNote
	// Stored dates carry a time zone, so compare them as dates, not text
	err := store.db.QueryRow(`
		SELECT m.id, m.chat_jid FROM messages m
		LEFT JOIN transcripts t ON t.message_id = m.id AND t.chat_jid = m.chat_jid
		WHERE m.media_type = 'audio' AND (m.deleted_at IS NULL OR NOT ?) AND datetime(m.timestamp) > datetime(?)
			AND (t.message_id IS NULL OR (t.text IS NULL AND t.attempts < ?))
		ORDER BY COALESCE(t.attempts, 0), datetime(m.timestamp) DESC LIMIT 1`,
		store.eraseDeleted, since.UTC().Format("2006-01-02 15:04:05"), transcribeAttempts).Scan(&note.id, &note.chatJID)
	return note, err == nil
}

func (store *MessageStore) transcript(note voiceNote) (string, bool) {
	var text string
	err := store.db.QueryRow("SELECT text FROM transcripts WHERE message_id = ? AND chat_jid = ? AND text IS NOT NULL",
		note.id, note.chatJID).Scan(&text)
	return text, err == nil
}

// saveTranscript stores the text, or counts a failed attempt if text is nil.
// It does nothing if the message has been erased in the meantime.
func (store *MessageStore) saveTranscript(note voiceNote, text *string) error {
	_, err := store.db.Exec(`
		INSERT INTO transcripts (message_id, chat_jid, text, attempts)
		SELECT id, chat_jid, ?, 1 FROM messages WHERE id = ? AND chat_jid = ? AND (deleted_at IS NULL OR NOT ?)
		ON CONFLICT (message_id, chat_jid) DO UPDATE SET
			text = COALESCE(excluded.text, text), attempts = attempts + 1`,
		text, note.id, note.chatJID, store.eraseDeleted)
	return err
}

// transcribeNote fetches and transcribes one recording, and saves the text.
func transcribeNote(t *transcriber, store *MessageStore, note voiceNote, fetch func(voiceNote) ([]byte, error)) (string, error) {
	if t == nil {
		return "", errNoTranscriber
	}
	audio, err := fetch(note)
	var text string
	if err == nil {
		text, err = t.transcribe(context.Background(), audio)
	}
	if err != nil {
		if saveErr := store.saveTranscript(note, nil); saveErr != nil {
			return "", errors.Join(err, saveErr)
		}
		return "", err
	}
	return text, store.saveTranscript(note, &text)
}

// transcribeInBackground works through voice notes as they arrive. The queue
// is the database, so nothing is lost if the bridge restarts.
func transcribeInBackground(t *transcriber, store *MessageStore, online func() bool, fetch func(voiceNote) ([]byte, error), logger waLog.Logger) {
	for {
		for online() {
			note, found := store.nextVoiceNote(time.Now().Add(-transcribeMaxAge))
			if !found {
				break
			}
			if _, err := transcribeNote(t, store, note, fetch); err != nil {
				logger.Warnf("Failed to transcribe a voice note: %v", err)
				time.Sleep(5 * time.Second)
			}
		}
		select {
		case <-store.newAudio:
		case <-time.After(5 * time.Minute):
		}
	}
}
