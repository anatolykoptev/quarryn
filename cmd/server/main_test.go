package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/quarryn/internal/config"
	"github.com/anatolykoptev/quarryn/internal/watch"
)

func shortTokenConfig(t *testing.T, token string) config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "watch-notify-token")
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Config{
		Port:                 "invalid-port",
		WatchNotifyTokenFile: path,
	}
}

// A short token is refused before the listener starts; the error may carry
// its length, never the token bytes.
func TestRunMCPServerRefusesShortWatchNotifyToken(t *testing.T) {
	cfg := shortTokenConfig(t, strings.Repeat("s", 31))

	err := runMCPServer(cfg)
	if err == nil {
		t.Fatal("expected startup refusal for a short token")
	}
	if !strings.Contains(err.Error(), "WATCH_NOTIFY_TOKEN_FILE") ||
		!strings.Contains(err.Error(), "token length 31") {
		t.Fatal("startup error does not identify the short token length")
	}
}

// main logs the startup error as its single failure line; that line must not
// become a secret leak when the token file is invalid.
func TestWatchNotifyTokenNotInStartupLog(t *testing.T) {
	token := strings.Repeat("l", 31)
	cfg := shortTokenConfig(t, token)

	err := runMCPServer(cfg)
	if err == nil {
		t.Fatal("expected startup refusal for a short token")
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Error("server failed", slog.Any("error", err))
	out := buf.String()
	if !strings.Contains(out, "server failed") {
		t.Fatal("startup error was not logged")
	}
	if strings.Contains(out, token) {
		t.Fatal("startup log contains the token")
	}
}

// The production notifier selection must wire the configured file into the
// alertmanager notifier, not just construct it correctly in watch tests.
func TestNewWatchNotifierSendsBearerTokenFile(t *testing.T) {
	token := strings.Repeat("w", 32)
	path := filepath.Join(t.TempDir(), "watch-notify-token")
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	authz := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		authz <- r.Header.Get("Authorization")
	}))
	t.Cleanup(srv.Close)

	notifier := newWatchNotifier(config.Config{
		WatchNotifyURL:       srv.URL,
		WatchNotifyTokenFile: path,
	})
	_, err := notifier.Notify(context.Background(),
		watch.Watch{ID: 1, Kind: watch.KindOffer, URL: "https://ex.test/x", Currency: "USD"},
		watch.Observation{Outcome: watch.OutcomeOK}, "price")
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := <-authz; got != "Bearer "+token {
		t.Fatal("notifier selection dropped the token file")
	}
}

// A configured token file that does not exist yet must not stop the server:
// startup goes on (sends fail closed), unlike a present-but-short token.
func TestRunMCPServerToleratesMissingWatchNotifyTokenFile(t *testing.T) {
	cfg := shortTokenConfig(t, strings.Repeat("s", 40))
	cfg.WatchNotifyTokenFile = filepath.Join(t.TempDir(), "absent")
	err := watch.ValidateNotifyTokenFile(cfg.WatchNotifyTokenFile)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected fs.ErrNotExist from validation, got %v", err)
	}
	if err := startupTokenCheck(cfg); err != nil {
		t.Fatalf("missing token file refused startup: %v", err)
	}
}
