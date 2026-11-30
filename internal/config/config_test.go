package config

import "testing"

func TestLoadWatchNotifyTokenFile(t *testing.T) {
	t.Setenv("WATCH_NOTIFY_TOKEN_FILE", "/run/secrets/watch-notify-token")
	if got := Load().WatchNotifyTokenFile; got != "/run/secrets/watch-notify-token" {
		t.Fatal("WATCH_NOTIFY_TOKEN_FILE was not loaded")
	}
}
