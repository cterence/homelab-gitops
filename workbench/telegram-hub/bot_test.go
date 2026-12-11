package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestIsAllowedUser(t *testing.T) {
	tests := []struct {
		name     string
		allowed  []string
		userID   int64
		expected bool
	}{
		{"empty list allows no one (fail closed)", nil, 123, false},
		{"user in list", []string{"111", "222"}, 222, true},
		{"user not in list", []string{"111", "222"}, 333, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isAllowedUser(tt.allowed, tt.userID); got != tt.expected {
				t.Errorf("isAllowedUser(%v, %d) = %v, want %v", tt.allowed, tt.userID, got, tt.expected)
			}
		})
	}
}

func TestIsValidURL(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		expected bool
	}{
		{"https url", "https://example.com/article", true},
		{"http url", "http://example.com", true},
		{"no scheme", "example.com/article", false},
		{"ftp scheme", "ftp://example.com", false},
		{"plain text", "hello there", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isValidURL(tt.text); got != tt.expected {
				t.Errorf("isValidURL(%q) = %v, want %v", tt.text, got, tt.expected)
			}
		})
	}
}

// Channel auto-forwards arrive with no From; serve must not crash on them.
func TestHandleUpdateNilFromDoesNotPanic(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{"url message", "https://example.com/article"},
		{"start command", "/start"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &bot{logger: discardLogger()}
			update := tgbotapi.Update{Message: &tgbotapi.Message{Text: tt.text}}

			b.handleUpdate(context.Background(), update)
		})
	}
}

func TestProcessURLCache(t *testing.T) {
	t.Setenv("TTS_REMUX", "0")
	t.Chdir(t.TempDir())

	var chatCalls, ttsCalls int

	client := newMistralTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/chat/completions":
			chatCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop",
					"message": map[string]any{"content": "cleaned text"}}},
			})
		case "/v1/audio/speech":
			ttsCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"audio_data": base64.StdEncoding.EncodeToString([]byte("fake-mp3-bytes")),
			})
		default:
			t.Errorf("unexpected API path %q", r.URL.Path)
		}
	})

	const pageURL = "https://example.com/article"

	tests := []struct {
		name        string
		wantTTSAdds int
	}{
		{"cache miss generates and caches audio", 1},
		{"cache hit serves the cached file without new API calls", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := ttsCalls

			cacheFile, err := processURL(context.Background(), discardLogger(), client, pageURL, "raw article text")
			if err != nil {
				t.Fatalf("processURL() error = %v", err)
			}

			if want := getCacheFilename(pageURL); cacheFile != want {
				t.Errorf("processURL() = %q, want %q", cacheFile, want)
			}

			audio, err := os.ReadFile(cacheFile)
			if err != nil {
				t.Fatalf("reading cached audio: %v", err)
			}

			if string(audio) != "fake-mp3-bytes" {
				t.Errorf("cached audio = %q, want %q", audio, "fake-mp3-bytes")
			}

			if ttsCalls-before != tt.wantTTSAdds {
				t.Errorf("TTS API calls = %d, want %d", ttsCalls-before, tt.wantTTSAdds)
			}
		})
	}

	if chatCalls != 1 {
		t.Errorf("chat API calls = %d, want 1 (only the miss cleans text)", chatCalls)
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("reading cache dir: %v", err)
	}

	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); ext != ".mp3" {
			t.Errorf("stray non-mp3 cache entry %q", e.Name())
		}
	}
}

func TestRemuxEnabled(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want bool
	}{
		{"unset", "", true},
		{"explicitly on", "1", true},
		{"anything but 0", "yes", true},
		{"disabled", "0", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TTS_REMUX", tt.env)

			if got := remuxEnabled(os.Getenv("TTS_REMUX")); got != tt.want {
				t.Errorf("remuxEnabled(%q) = %v, want %v", tt.env, got, tt.want)
			}
		})
	}
}
