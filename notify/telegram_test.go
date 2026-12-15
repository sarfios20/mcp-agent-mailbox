package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sarfios20/mcp-agent-mailbox/mailbox"
)

const testToken = "123:private-test-token"

func TestSendTelegramNotification(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/bot"+testToken+"/sendMessage" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("content type = %q, want application/json", got)
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		preview, _ := payload["link_preview_options"].(map[string]any)
		if len(payload) != 3 || payload["chat_id"] != float64(-123456789) || preview["is_disabled"] != true ||
			payload["text"] != "Mailbox thread #31\nFrom: sam\nSubject: <mailbox> _test_" {
			t.Errorf("unexpected payload: %v", payload)
		}
		io.WriteString(w, `{"ok":true,"result":{"message_id":17}}`)
	}))
	defer server.Close()
	client := telegramClient{http: server.Client(), endpoint: server.URL + "/bot" + testToken + "/sendMessage"}
	notification := mailbox.TelegramNotification{
		MessageID: 137, ThreadID: 31, ChatID: -123456789, Recipient: "alex", Sender: "sam", Subject: "<mailbox> _test_",
	}
	if got := client.send(t.Context(), notification); got.outcome != mailbox.TelegramSent {
		t.Fatalf("outcome = %v, want sent", got)
	}
}

func TestTelegramDeliveryFromSQLiteAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	store, err := mailbox.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	for _, participant := range []string{"sam", "alex", "drew"} {
		if err := store.AddParticipant(participant, participant+"-key"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Send("sam", []string{"alex"}, "old alert", "body available only in the mailbox"); err != nil {
		t.Fatal(err)
	}
	routes := map[string]int64{"alex": 19, "drew": 37}
	if err := store.EnableTelegramNotifications(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	threadID, err := store.Send("sam", []string{"alex", "drew"}, "new alert", "body available only in the mailbox")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reply("sam", threadID, "body available only in the mailbox"); err != nil {
		t.Fatal(err)
	}

	type deliveredAlert struct {
		ChatID int64  `json:"chat_id"`
		Text   string `json:"text"`
	}
	alerts := make(chan deliveredAlert, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var alert deliveredAlert
		if err := json.NewDecoder(r.Body).Decode(&alert); err != nil {
			t.Errorf("decode alert: %v", err)
			return
		}
		select {
		case alerts <- alert:
		default:
			t.Error("received more than four alerts")
		}
		io.WriteString(w, `{"ok":true,"result":{"message_id":17}}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	queue := &observedQueue{
		Store: store,
		onResolve: func(outcome mailbox.TelegramOutcome) {
			if outcome != mailbox.TelegramSent {
				t.Errorf("delivery outcome = %v, want sent", outcome)
				cancel()
			}
			if len(alerts) == cap(alerts) {
				cancel()
			}
		},
	}
	client := telegramClient{http: server.Client(), endpoint: server.URL + "/sendMessage"}
	run(ctx, queue, client, t.Logf)
	if len(alerts) != 4 {
		t.Fatalf("got %d alerts, want four", len(alerts))
	}
	close(alerts)
	counts := make(map[int64]int)
	for alert := range alerts {
		counts[alert.ChatID]++
		if want := fmt.Sprintf("Mailbox thread #%d\nFrom: sam\nSubject: new alert", threadID); alert.Text != want {
			t.Errorf("alert text = %q, want %q", alert.Text, want)
		}
	}
	if counts[19] != 2 || counts[37] != 2 {
		t.Errorf("got notifications per chat %v, want two for each chat", counts)
	}
	inbox, err := store.Inbox("alex")
	if err != nil || len(inbox) != 2 || inbox[0].ThreadID != threadID || inbox[0].Unread != 2 || inbox[1].Unread != 1 {
		t.Fatalf("delivery changed mailbox read state: inbox %v, error %v", inbox, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := mailbox.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.EnableTelegramNotifications(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	if item, found, err := reopened.ClaimTelegramNotification(t.Context(), time.Now()); err != nil || found {
		t.Fatalf("restart replayed a notification: %v, found %t, error %v", item, found, err)
	}
}

type observedQueue struct {
	*mailbox.Store
	onResolve func(mailbox.TelegramOutcome)
}

func (q *observedQueue) ResolveTelegramNotification(ctx context.Context, item mailbox.TelegramNotification, outcome mailbox.TelegramOutcome, nextAttemptAt time.Time) error {
	err := q.Store.ResolveTelegramNotification(ctx, item, outcome, nextAttemptAt)
	if err == nil {
		q.onResolve(outcome)
	}
	return err
}

func TestTelegramResponseOutcomes(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		outcome    mailbox.TelegramOutcome
		retryAfter time.Duration
	}{
		{"rate limited", http.StatusTooManyRequests, `{"ok":false,"error_code":429,"parameters":{"retry_after":7}}`, mailbox.TelegramRetry, 7 * time.Second},
		{"rate limited without delay", http.StatusTooManyRequests, `{"ok":false,"error_code":429}`, mailbox.TelegramRetry, defaultRetryAfter},
		{"ambiguous rate limit", http.StatusTooManyRequests, `{"error_code":429}`, mailbox.TelegramUnknown, 0},
		{"forbidden", http.StatusForbidden, `{"ok":false,"error_code":403,"description":"` + testToken + `"}`, mailbox.TelegramFailed, 0},
		{"upstream error", http.StatusBadGateway, `{"ok":false,"error_code":502}`, mailbox.TelegramUnknown, 0},
		{"malformed success", http.StatusOK, `{"ok":`, mailbox.TelegramUnknown, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer server.Close()
			client := telegramClient{http: server.Client(), endpoint: server.URL + "/bot" + testToken + "/sendMessage"}
			got := client.send(t.Context(), mailbox.TelegramNotification{ChatID: 1})
			if got.outcome != tt.outcome || got.retryAfter != tt.retryAfter {
				t.Errorf("outcome = %v, want %v with delay %v", got, tt.outcome, tt.retryAfter)
			}
			if strings.Contains(got.detail, testToken) {
				t.Error("delivery error exposed the bot token")
			}
		})
	}
}

func TestRunResolvesInterruptedTelegramRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	queue := &interruptedQueue{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !queue.claimed.Load() {
			t.Error("HTTP request reached Telegram before the claim")
		}
		io.Copy(io.Discard, r.Body)
		cancel()
		// In-flight cancellation leaves delivery ambiguous. A late server reply
		// cannot arrive while the worker is still waiting for a response.
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer server.Close()
	client := telegramClient{http: server.Client(), endpoint: server.URL + "/bot" + testToken + "/sendMessage"}
	var logs strings.Builder
	run(ctx, queue, client, func(format string, args ...any) { fmt.Fprintf(&logs, format, args...) })
	if queue.outcome != mailbox.TelegramUnknown || !queue.retryAt.IsZero() {
		t.Errorf("interrupted request resolved to %v, retry at %v", queue.outcome, queue.retryAt)
	}
	if strings.Contains(logs.String(), testToken) {
		t.Error("worker logged the bot token")
	}
}

type interruptedQueue struct {
	t       *testing.T
	claimed atomic.Bool
	outcome mailbox.TelegramOutcome
	retryAt time.Time
}

func (q *interruptedQueue) ClaimTelegramNotification(context.Context, time.Time) (mailbox.TelegramNotification, bool, error) {
	if q.claimed.Swap(true) {
		q.t.Fatal("worker claimed another notification after cancellation")
	}
	return mailbox.TelegramNotification{MessageID: 137, ChatID: 1}, true, nil
}

func (q *interruptedQueue) ResolveTelegramNotification(ctx context.Context, n mailbox.TelegramNotification, outcome mailbox.TelegramOutcome, retryAt time.Time) error {
	if ctx.Err() != nil || n.MessageID != 137 {
		q.t.Errorf("resolution used canceled context or wrong message: %v, %d", ctx.Err(), n.MessageID)
	}
	q.outcome = outcome
	q.retryAt = retryAt
	return nil
}
