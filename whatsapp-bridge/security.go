package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	storeDir        = "store"
	apiTokenFile    = "api_token"
	outboxEnv       = "WHATSAPP_OUTBOX"
	maxRequestBytes = 1 << 20
)

// secureStoreDir makes the folder holding the session, messages, media and
// API token readable only by the current user.
func secureStoreDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.Chmod(dir, 0700)
}

// loadOrCreateAPIToken returns the secret that API callers must present. It is
// kept in a file so the MCP server, running as the same user, can read it.
func loadOrCreateAPIToken(dir string) (string, error) {
	path := filepath.Join(dir, apiTokenFile)
	data, err := os.ReadFile(path)
	if err == nil {
		token := strings.TrimSpace(string(data))
		if len(token) < 32 {
			return "", fmt.Errorf("%s is too short: delete it and restart the bridge", path)
		}
		return token, os.Chmod(path, 0600)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	return token, os.WriteFile(path, []byte(token+"\n"), 0600)
}

// requireToken rejects requests without the API token. Other programs and web
// pages can reach a localhost port, but they can't read the token.
func requireToken(token string, next http.Handler) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "Missing or wrong API token", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		next.ServeHTTP(w, r)
	})
}

// outboxDir returns the only folder files may be sent from, creating it if needed.
func outboxDir() (string, error) {
	dir := os.Getenv(outboxEnv)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, "WhatsAppOutbox")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s must be an absolute path", outboxEnv)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// readOutboxFile reads a file only if it really is inside the outbox. Links
// that lead out of the outbox are refused.
func readOutboxFile(outbox, path string) ([]byte, error) {
	refused := fmt.Errorf("files can only be sent from %s: copy the file there first", outbox)
	if !filepath.IsAbs(path) {
		path = filepath.Join(outbox, path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		if rel, relErr := filepath.Rel(outbox, filepath.Clean(path)); relErr != nil || !filepath.IsLocal(rel) {
			return nil, refused
		}
		return nil, fmt.Errorf("file not found in %s", outbox)
	}
	rel, err := filepath.Rel(outbox, real)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, refused
	}

	// os.Root also stops the file being swapped for a link after the check
	root, err := os.OpenRoot(outbox)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("only ordinary files can be sent")
	}
	file, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

// safePathPart turns untrusted text into a single harmless file name.
func safePathPart(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if r == ':' || r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")

	// Keep names well under the 255 byte limit, preserving the extension
	const maxBytes = 150
	if len(name) > maxBytes {
		ext := filepath.Ext(name)
		if len(ext) > 16 {
			ext = ""
		}
		stem := strings.ToValidUTF8(name[:maxBytes-len(ext)], "")
		name = stem + ext
	}
	if name == "" {
		return "file"
	}
	return name
}

// mediaFilePath picks where a downloaded file is saved. Both the file name and
// the message ID come from the sender, so neither is used as it is. Including
// the message ID means files that share a name never overwrite each other.
func mediaFilePath(dir, chatJID, messageID, filename string) string {
	id := sha256.Sum256([]byte(messageID))
	return filepath.Join(dir, safePathPart(chatJID),
		hex.EncodeToString(id[:8])+"_"+safePathPart(filename))
}

// directPathFromURL returns the path and query of a WhatsApp media URL.
// whatsmeow appends "&hash=..." to it, so the query has to be kept.
func directPathFromURL(mediaURL string) (string, error) {
	u, err := url.Parse(mediaURL)
	if err != nil || u.Path == "" || u.Path == "/" {
		return "", errors.New("invalid media URL")
	}
	path := u.EscapedPath()
	if u.RawQuery == "" {
		return path + "?", nil
	}
	return path + "?" + u.RawQuery, nil
}
