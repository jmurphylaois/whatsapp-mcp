package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
)

// fakeTranscriber uses small scripts in place of ffmpeg and whisper
func fakeTranscriber(t *testing.T, ffmpeg, whisper string) *transcriber {
	t.Helper()
	dir := t.TempDir()
	script := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	return &transcriber{ffmpeg: script("ffmpeg", ffmpeg), whisper: script("whisper", whisper), model: "model"}
}

func (f fixture) voiceNote(id string, at time.Time) voiceNote {
	f.Helper()
	minute := int(at.Sub(start) / time.Minute)
	f.receive(patLID, patLID, false, id, minute, &waProto.Message{AudioMessage: &waE2E.AudioMessage{}})
	return voiceNote{id: id, chatJID: patLID.String()}
}

func TestVoiceNoteQueue(t *testing.T) {
	f := newFixture(t)
	older := f.voiceNote("OLDER", start.Add(time.Hour))
	newer := f.voiceNote("NEWER", start.Add(2*time.Hour))
	f.voiceNote("ANCIENT", start.Add(-time.Hour))
	f.receive(patLID, patLID, false, "TEXT", 200, text("hi"))
	select {
	case <-f.store.newAudio:
	default:
		t.Error("no signal for a new voice note")
	}

	next := func() string {
		note, _ := f.store.nextVoiceNote(start)
		return note.id
	}
	fetch := func(voiceNote) ([]byte, error) { return []byte("audio"), nil }
	good := fakeTranscriber(t, "exit 0", "echo ' Hello   there'")

	f.expect("newest first", next(), "NEWER")
	got, err := transcribeNote(good, f.store, newer, fetch)
	if err != nil {
		t.Fatal(err)
	}
	f.expect("text", got, "Hello there")
	saved, _ := f.store.transcript(newer)
	f.expect("saved", saved, "Hello there")
	f.expect("then the next", next(), "OLDER")

	// A recording that can't be fetched is given up on after a few attempts
	for range transcribeAttempts {
		f.expect("retry", next(), "OLDER")
		if _, err := transcribeNote(good, f.store, older, func(voiceNote) ([]byte, error) { return nil, errors.New("gone") }); err == nil {
			t.Error("expected an error")
		}
	}
	f.expect("given up", next(), "")

	// Silence is a result too, not a failure
	quiet := f.voiceNote("QUIET", start.Add(3*time.Hour))
	if _, err := transcribeNote(fakeTranscriber(t, "exit 0", "true"), f.store, quiet, fetch); err != nil {
		t.Fatal(err)
	}
	if text, done := f.store.transcript(quiet); text != "" || !done {
		t.Errorf("got %q, %v", text, done)
	}
	f.expect("not retried", next(), "")

	// A deleted voice note keeps its transcript, and can still get one
	doomed := f.voiceNote("DOOMED", start.Add(4*time.Hour))
	if err := f.store.markDeleted(doomed.id, doomed.chatJID, start); err != nil {
		t.Fatal(err)
	}
	f.expect("deleted but kept", next(), "DOOMED")
	f.store.eraseDeleted = true
	f.expect("deleted and erased", next(), "")

	// When erasing, deleting a voice note deletes what it said, even if it's still being worked on
	if err := f.store.markDeleted(newer.id, newer.chatJID, start); err != nil {
		t.Fatal(err)
	}
	late := "late"
	if err := f.store.saveTranscript(newer, &late); err != nil {
		t.Fatal(err)
	}
	if _, done := f.store.transcript(newer); done {
		t.Error("transcript of a deleted message was kept")
	}
}

func TestTranscriberErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := (*transcriber)(nil).transcribe(ctx, nil); !errors.Is(err, errNoTranscriber) {
		t.Errorf("got %v", err)
	}
	if _, err := fakeTranscriber(t, "echo bad file >&2; exit 1", "true").transcribe(ctx, nil); err == nil || !strings.Contains(err.Error(), "bad file") {
		t.Errorf("got %v", err)
	}
	if _, err := fakeTranscriber(t, "true", "exit 3").transcribe(ctx, nil); err == nil {
		t.Error("whisper failure ignored")
	}
}

// Uses the real programs, so it only runs where they're set up
func TestRealTranscription(t *testing.T) {
	voice := newTranscriber()
	say, err := exec.LookPath("say")
	if voice == nil || err != nil {
		t.Skip("needs whisper.cpp with its model, ffmpeg and macOS")
	}
	dir := t.TempDir()
	aiff, ogg := filepath.Join(dir, "a.aiff"), filepath.Join(dir, "a.ogg")
	if out, err := exec.Command(say, "-o", aiff, "The trailer is ready to collect on Friday").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := exec.Command(voice.ffmpeg, "-v", "error", "-i", aiff, "-c:a", "libopus", ogg).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	audio, err := os.ReadFile(ogg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := voice.transcribe(context.Background(), audio)
	if err != nil || !strings.Contains(strings.ToLower(got), "trailer is ready to collect on friday") {
		t.Errorf("got %q, %v", got, err)
	}

	// A playlist is a way to make ffmpeg open other files
	playlist := "#EXTM3U\n#EXTINF:1,\n" + aiff + "\n#EXT-X-ENDLIST\n"
	if _, err := voice.transcribe(context.Background(), []byte(playlist)); err == nil {
		t.Error("playlist accepted")
	}
}
