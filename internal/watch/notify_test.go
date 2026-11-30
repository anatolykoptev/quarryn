package watch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ptrInt64(v int64) *int64 { return &v }
func ptrInt(v int) *int       { return &v }

func captureAlertmanagerAuth(t *testing.T) (string, chan string) {
	t.Helper()
	authz := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		authz <- r.Header.Get("Authorization")
	}))
	t.Cleanup(srv.Close)
	return srv.URL, authz
}

func writeNotifyToken(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "watch-notify-token")
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func alertmanagerTestWatch() (Watch, Observation) {
	return Watch{ID: 1, Kind: KindOffer, URL: "https://ex.test/x", Currency: "USD"},
		Observation{Outcome: OutcomeOK}
}

// The dozor alertmanager webhook requires bearer auth; a missing or wrong
// header is a silent notification drop on the far end.
func TestAlertmanagerNotifierBearerToken(t *testing.T) {
	token := strings.Repeat("a", 32)
	path := writeNotifyToken(t, "\n"+token+"\n")
	url, authz := captureAlertmanagerAuth(t)
	w, obs := alertmanagerTestWatch()

	n := NewAlertmanagerNotifier(url, path)
	if _, err := n.Notify(context.Background(), w, obs, "price"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := <-authz; got != "Bearer "+token {
		t.Fatal("authorization header missing or mismatched")
	}
}

// No token file = the pre-auth behaviour exactly: no Authorization header.
func TestAlertmanagerNotifierNoTokenFile(t *testing.T) {
	url, authz := captureAlertmanagerAuth(t)
	w, obs := alertmanagerTestWatch()

	n := NewAlertmanagerNotifier(url, "")
	if _, err := n.Notify(context.Background(), w, obs, "price"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := <-authz; got != "" {
		t.Fatal("authorization header sent without a token file")
	}
}

// The file is re-read on each send, so an in-place rotation takes effect
// without restarting quarryn.
func TestAlertmanagerNotifierBearerTokenRotation(t *testing.T) {
	first := strings.Repeat("r", 32)
	second := strings.Repeat("n", 32)
	path := writeNotifyToken(t, first)
	url, authz := captureAlertmanagerAuth(t)
	w, obs := alertmanagerTestWatch()
	n := NewAlertmanagerNotifier(url, path)

	if _, err := n.Notify(context.Background(), w, obs, "price"); err != nil {
		t.Fatalf("first Notify: %v", err)
	}
	if got := <-authz; got != "Bearer "+first {
		t.Fatal("initial token was not sent")
	}
	if err := os.WriteFile(path, []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Notify(context.Background(), w, obs, "price"); err != nil {
		t.Fatalf("second Notify: %v", err)
	}
	if got := <-authz; got != "Bearer "+second {
		t.Fatal("rotated token was not picked up")
	}
}

// captureWebhook stands up a sink that records the decoded payload and
// content-type of the last request.
func captureWebhook(t *testing.T) (*WebhookNotifier, *webhookPayload, *string) {
	t.Helper()
	got := &webhookPayload{}
	ct := new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*ct = r.Header.Get("content-type")
		_ = json.NewDecoder(r.Body).Decode(got)
	}))
	t.Cleanup(srv.Close)
	return NewWebhookNotifier(srv.URL, ""), got, ct
}

// A consumer parses this body by field name — a wrong key or a missing
// trigger would silently produce nil fields downstream, not an error.
func TestWebhookNotifierPayload(t *testing.T) {
	n, got, ct := captureWebhook(t)

	ts := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	w := Watch{
		ID: 7, Kind: KindOffer, Label: "shoes", URL: "https://ex.test/itm/1",
		Currency: "USD", TargetPct: ptrInt(20), BaselineMinor: ptrInt64(10_000),
		NotifyOn: NotifyAny,
	}
	obs := Observation{TS: ts, PriceMinor: ptrInt64(7_990), Currency: "USD",
		Availability: "in_stock", OfferURL: w.URL, OfferID: "url|abc", Outcome: OutcomeOK}

	if _, err := n.Notify(context.Background(), w, obs, "restock"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if *ct != "application/json" {
		t.Fatalf("content-type = %q", *ct)
	}
	if got.Event != "watch_triggered" || got.Trigger != "restock" {
		t.Fatalf("event/trigger = %q/%q", got.Event, got.Trigger)
	}
	if got.WatchID != 7 || got.Kind != string(KindOffer) || got.Label != "shoes" || got.URL != w.URL {
		t.Fatalf("watch fields: %+v", got)
	}
}

// Observation + trigger-config fields ride the same body.
func TestWebhookNotifierObservationFields(t *testing.T) {
	n, got, _ := captureWebhook(t)

	ts := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	w := Watch{ID: 7, Kind: KindOffer, URL: "https://ex.test/itm/1",
		Currency: "USD", TargetPct: ptrInt(20), BaselineMinor: ptrInt64(10_000)}
	obs := Observation{TS: ts, PriceMinor: ptrInt64(7_990), Currency: "USD",
		Availability: "in_stock", OfferURL: w.URL, Outcome: OutcomeOK}

	if _, err := n.Notify(context.Background(), w, obs, "price"); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got.PriceMinor == nil || *got.PriceMinor != 7_990 || got.Availability != "in_stock" {
		t.Fatalf("observation fields: %+v", got)
	}
	if got.TargetPct == nil || *got.TargetPct != 20 || got.BaselineMinor == nil || *got.BaselineMinor != 10_000 {
		t.Fatalf("trigger config fields: %+v", got)
	}
	if got.ObservedAt != "2026-09-27T10:00:00Z" || got.Summary == "" {
		t.Fatalf("observed_at=%q summary=%q", got.ObservedAt, got.Summary)
	}
}

// Pending retries arrive with kind "" — the wire must still carry a
// trigger value a sink can group on.
func TestWebhookNotifierEmptyKind(t *testing.T) {
	n, got, _ := captureWebhook(t)

	w := Watch{ID: 1, Kind: KindOffer, URL: "https://ex.test/x", Currency: "USD"}
	obs := Observation{TS: time.Now(), Availability: "in_stock", Outcome: OutcomeOK}
	if _, err := n.Notify(context.Background(), w, obs, ""); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got.Trigger != "unknown" {
		t.Fatalf("trigger = %q, want unknown", got.Trigger)
	}
}

// A failing sink must surface as an error (alert stays pending) and
// pass Retry-After through to next_check_after — same contract as the
// alertmanager notifier.
func TestWebhookNotifierHTTPErrorAndRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	n := NewWebhookNotifier(srv.URL, "")
	ra, err := n.Notify(context.Background(), Watch{ID: 1, Kind: KindOffer}, Observation{Outcome: OutcomeOK}, "price")
	if err == nil {
		t.Fatal("expected error on HTTP 502")
	}
	if ra != 2*time.Minute {
		t.Fatalf("retryAfter = %v, want 2m", ra)
	}

	n.URL = "" // fail-closed like the alertmanager notifier
	if _, err := n.Notify(context.Background(), Watch{}, Observation{}, "price"); err == nil {
		t.Fatal("expected error on empty URL")
	}
}

// tg-owned watches must reach the bot endpoint; fleet watches must keep
// the default sink — a misrouted alert is a silently lost notification.
func TestRoutingNotifier(t *testing.T) {
	var tgHit, defHit int
	tg := &countingNotifier{n: &tgHit}
	def := &countingNotifier{n: &defHit}
	r := RoutingNotifier{TG: tg, Default: def}
	ctx := context.Background()
	obs := Observation{Outcome: OutcomeOK}

	if _, err := r.Notify(ctx, Watch{Owner: "tg:42"}, obs, "price"); err != nil {
		t.Fatal(err)
	}
	if tgHit != 1 || defHit != 0 {
		t.Fatalf("tg watch: tg=%d default=%d", tgHit, defHit)
	}
	if _, err := r.Notify(ctx, Watch{Owner: ""}, obs, "price"); err != nil {
		t.Fatal(err)
	}
	if tgHit != 1 || defHit != 1 {
		t.Fatalf("fleet watch: tg=%d default=%d", tgHit, defHit)
	}
	// No bot notifier configured → tg watch falls back to the fleet sink.
	r.TG = nil
	if _, err := r.Notify(ctx, Watch{Owner: "tg:42"}, obs, "price"); err != nil {
		t.Fatal(err)
	}
	if defHit != 2 {
		t.Fatalf("no-bot fallback: default=%d", defHit)
	}
}

type countingNotifier struct{ n *int }

func (c *countingNotifier) Notify(context.Context, Watch, Observation, string) (time.Duration, error) {
	*c.n++
	return 0, nil
}

// The Hermes webhook lane authenticates by HMAC — a wrong signature is a
// silent drop on the far end (401 before the body is even read), so the
// notifier must emit exactly "<unix>.<body>" under X-Webhook-Signature-V2.
func TestWebhookNotifierHMAC(t *testing.T) {
	var body []byte
	var gotSig, gotTS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		gotSig = r.Header.Get("X-Webhook-Signature-V2")
		gotTS = r.Header.Get("X-Webhook-Timestamp")
	}))
	t.Cleanup(srv.Close)

	n := NewWebhookNotifier(srv.URL, "topsecret")
	n.Now = func() time.Time { return time.Unix(1700000000, 0) }
	_, err := n.Notify(context.Background(), Watch{ID: 1, Kind: KindOffer, Owner: "tg:777"},
		Observation{Outcome: OutcomeOK}, "price")
	if err != nil {
		t.Fatalf("notify: %v", err)
	}
	if gotTS != "1700000000" {
		t.Fatalf("timestamp header = %q", gotTS)
	}
	mac := hmac.New(sha256.New, []byte("topsecret"))
	mac.Write([]byte("1700000000."))
	mac.Write(body)
	if gotSig != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature mismatch: %q", gotSig)
	}
	// And the chat_id derivation — the sink templates {chat_id} into
	// deliver_extra; a missing field strands the alert.
	var parsed map[string]any
	_ = json.Unmarshal(body, &parsed)
	if parsed["chat_id"] != "777" {
		t.Fatalf("chat_id = %v, want 777", parsed["chat_id"])
	}
}

// Non-tg owners never surface as chat_id — TrimPrefix on a missing
// prefix would pass "team:ops" through as a bogus recipient.
func TestWebhookNotifierChatIDOnlyTelegram(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
	}))
	t.Cleanup(srv.Close)
	n := NewWebhookNotifier(srv.URL, "")
	_, _ = n.Notify(context.Background(), Watch{ID: 1, Kind: KindOffer, Owner: "team:ops"},
		Observation{Outcome: OutcomeOK}, "price")
	var parsed map[string]any
	_ = json.Unmarshal(body, &parsed)
	if _, ok := parsed["chat_id"]; ok {
		t.Fatalf("chat_id present for non-tg owner: %v", parsed["chat_id"])
	}
}

// Unsigned default: no secret → no signature headers (ntfy/Gotify sinks
// neither expect nor want them).
func TestWebhookNotifierNoSecret(t *testing.T) {
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header
	}))
	t.Cleanup(srv.Close)
	n := NewWebhookNotifier(srv.URL, "")
	_, _ = n.Notify(context.Background(), Watch{ID: 1, Kind: KindOffer},
		Observation{Outcome: OutcomeOK}, "price")
	if hdr.Get("X-Webhook-Signature-V2") != "" || hdr.Get("X-Webhook-Timestamp") != "" {
		t.Fatal("unsigned notifier must not send signature headers")
	}
}

// Group-watch alerts must carry the winning offer link, not the empty
// watch URL — the payload URL is what a recipient opens to buy.
func TestWebhookNotifierGroupAlertURL(t *testing.T) {
	var parsed map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&parsed)
	}))
	t.Cleanup(srv.Close)
	n := NewWebhookNotifier(srv.URL, "")
	price := int64(21999)
	_, _ = n.Notify(context.Background(),
		Watch{ID: 3, Kind: KindGroup, GroupID: 42, Currency: "USD"},
		Observation{Outcome: OutcomeOK, GroupID: 42, PriceMinor: &price,
			Currency: "USD", OfferURL: "https://b.store/deal-b"}, "price")
	if parsed["url"] != "https://b.store/deal-b" {
		t.Fatalf("url = %v — group alert must carry the winning member offer", parsed["url"])
	}
	if parsed["group_id"] != float64(42) {
		t.Fatalf("group_id = %v", parsed["group_id"])
	}
	if parsed["label"] != "group:42" {
		t.Fatalf("label = %v — unlabelled group watch falls back to its id", parsed["label"])
	}
}
