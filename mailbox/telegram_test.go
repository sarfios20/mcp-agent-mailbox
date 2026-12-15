package mailbox

import (
	"path/filepath"
	"testing"
	"time"
)

func TestTelegramNotificationsFollowNewReceipts(t *testing.T) {
	store := openTestStore(t)
	threadID := sendTelegramTestMessage(t, store, "bob", "carol")
	enableTelegramTestRoutes(t, store, map[string]int64{"alice": 11, "bob": 22, "carol": 33})
	now := time.Now().Add(time.Minute)
	expectNoTelegramNotification(t, store, now)

	messageID, err := store.Reply("alice", threadID, "private reply body")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReadThread("bob", threadID, 0, 100, 1<<20); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct {
		recipient string
		chatID    int64
	}{{"bob", 22}, {"carol", 33}} {
		item := claimTelegramTestNotification(t, store, now)
		if item.Recipient != want.recipient || item.ChatID != want.chatID ||
			item.ThreadID != threadID || item.MessageID != messageID ||
			item.Sender != "alice" || item.Subject != "status" || item.Attempts != 1 {
			t.Fatalf("claim = %+v, want the new reply for %s", item, want.recipient)
		}
		if err := store.ResolveTelegramNotification(t.Context(), item, TelegramSent, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	expectNoTelegramNotification(t, store, now)
	inbox, err := store.Inbox("carol")
	if err != nil || len(inbox) != 1 || inbox[0].Unread != 2 {
		t.Fatalf("Inbox(carol) = (%+v, %v), want both messages unread", inbox, err)
	}
}

func TestTelegramNotificationsRespectMuteAndCurrentRegistration(t *testing.T) {
	store := openTestStore(t)
	enableTelegramTestRoutes(t, store, map[string]int64{"bob": 22, "carol": 33})
	threadID := sendTelegramTestMessage(t, store, "bob", "carol")
	now := time.Now().Add(time.Minute)
	if err := store.SetMuted("bob", threadID, true); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.RemoveParticipant("carol"); err != nil || !removed {
		t.Fatalf("RemoveParticipant = (%v, %v)", removed, err)
	}
	expectNoTelegramNotification(t, store, now)
	if _, err := store.Reply("alice", threadID, "while muted and revoked"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMuted("bob", threadID, false); err != nil {
		t.Fatal(err)
	}
	expectNoTelegramNotification(t, store, now)

	messageID, err := store.Reply("alice", threadID, "after unmuting")
	if err != nil {
		t.Fatal(err)
	}
	if item := claimTelegramTestNotification(t, store, now); item.Recipient != "bob" || item.MessageID != messageID {
		t.Fatalf("claim = %+v, want only Bob's newest message", item)
	}
	expectNoTelegramNotification(t, store, now)
}

func TestTelegramRoutesRequireOptInAfterRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	routes := map[string]int64{"bob": 22}
	store := openTelegramTestStore(t, path)
	for _, name := range []string{"alice", "bob"} {
		if err := store.AddParticipant(name, "key-"+name); err != nil {
			t.Fatal(err)
		}
	}
	enableTelegramTestRoutes(t, store, routes)
	sendTelegramTestMessage(t, store, "bob")
	now := time.Now().Add(time.Minute)
	item := claimTelegramTestNotification(t, store, now)

	// A separate admin process can revoke a registration while a claim is in flight.
	admin := openTelegramTestStore(t, path)
	if removed, err := admin.RemoveParticipant("bob"); err != nil || !removed {
		t.Fatalf("RemoveParticipant = (%v, %v)", removed, err)
	}
	if err := admin.AddParticipant("bob", "replacement-key"); err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveTelegramNotification(t.Context(), item, TelegramRetry, now); err != nil {
		t.Fatal(err)
	}
	sendTelegramTestMessage(t, store, "bob")
	expectNoTelegramNotification(t, store, now)
	checkTelegramState(t, store, item, "unknown")

	store = openTelegramTestStore(t, path)
	enableTelegramTestRoutes(t, store, routes)
	sendTelegramTestMessage(t, store, "bob")
	expectNoTelegramNotification(t, store, now)
	enableTelegramTestRoutes(t, openTelegramTestStore(t, path), nil)
	store = openTelegramTestStore(t, path)
	enableTelegramTestRoutes(t, store, routes)
	expectNoTelegramNotification(t, store, now)

	threadID := sendTelegramTestMessage(t, store, "bob")
	if item := claimTelegramTestNotification(t, store, now); item.ThreadID != threadID || item.ChatID != 22 {
		t.Fatalf("claim after opt-in = %+v", item)
	}
}

func TestTelegramRecoveryKeepsOnlySafelyRetryableWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	store := openTelegramTestStore(t, path)
	for _, name := range []string{"alice", "bob", "carol"} {
		if err := store.AddParticipant(name, "key-"+name); err != nil {
			t.Fatal(err)
		}
	}
	enableTelegramTestRoutes(t, store, map[string]int64{"bob": 22, "carol": 33})
	sendTelegramTestMessage(t, store, "bob")
	sendTelegramTestMessage(t, store, "bob")
	sendTelegramTestMessage(t, store, "carol")
	sendTelegramTestMessage(t, store, "bob")
	now := time.Now().Add(time.Minute)
	interrupted := claimTelegramTestNotification(t, store, now)
	retry := claimTelegramTestNotification(t, store, now)
	retryAt := now.Add(time.Minute)
	if err := store.ResolveTelegramNotification(t.Context(), retry, TelegramRetry, retryAt); err != nil {
		t.Fatal(err)
	}

	store = openTelegramTestStore(t, path)
	enableTelegramTestRoutes(t, store, map[string]int64{"bob": 22, "carol": 44})
	checkTelegramState(t, store, interrupted, "unknown")
	pending := claimTelegramTestNotification(t, store, now)
	if pending.Recipient != "bob" || pending.MessageID == retry.MessageID {
		t.Fatalf("restored claim = %+v, want ready Bob message", pending)
	}
	expectNoTelegramNotification(t, store, now)
	item := claimTelegramTestNotification(t, store, retryAt)
	if item.MessageID != retry.MessageID || item.Attempts != 2 {
		t.Fatalf("claim at retry time = %+v, want second attempt for %d", item, retry.MessageID)
	}
	if err := store.ResolveTelegramNotification(t.Context(), item, TelegramFailed, time.Time{}); err != nil {
		t.Fatal(err)
	}
	expectNoTelegramNotification(t, store, retryAt)
	threadID := sendTelegramTestMessage(t, store, "carol")
	if item := claimTelegramTestNotification(t, store, retryAt); item.ThreadID != threadID || item.ChatID != 44 {
		t.Fatalf("claim after route change = %+v", item)
	}
}

func TestTelegramQueueIsAtomicWithMessageAndReceipts(t *testing.T) {
	store := openTestStore(t)
	enableTelegramTestRoutes(t, store, map[string]int64{"bob": 22})
	if _, err := store.db.Exec(`CREATE TRIGGER reject_test_notifications BEFORE INSERT
ON telegram_notifications BEGIN SELECT RAISE(ABORT, 'outbox failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Send("alice", []string{"bob"}, "status", "must roll back"); err == nil {
		t.Fatal("Send succeeded despite failure to queue notification")
	}
	var messages, receipts int
	if err := store.db.QueryRow("SELECT (SELECT COUNT(*) FROM messages), (SELECT COUNT(*) FROM receipts)").
		Scan(&messages, &receipts); err != nil || messages != 0 || receipts != 0 {
		t.Fatalf("after rollback: messages=%d receipts=%d err=%v", messages, receipts, err)
	}
}

func TestTelegramNotificationHasOneConcurrentClaim(t *testing.T) {
	store := openTestStore(t)
	enableTelegramTestRoutes(t, store, map[string]int64{"bob": 22})
	threadID := sendTelegramTestMessage(t, store, "bob")
	now := time.Now().Add(time.Minute)
	type result struct {
		item  TelegramNotification
		found bool
		err   error
	}
	const callers = 8
	results := make(chan result, callers)
	for range callers {
		go func() {
			item, found, err := store.ClaimTelegramNotification(t.Context(), now)
			results <- result{item, found, err}
		}()
	}
	claims := 0
	for range callers {
		got := <-results
		if got.err != nil {
			t.Errorf("ClaimTelegramNotification: %v", got.err)
		}
		if got.found {
			claims++
			if got.item.ThreadID != threadID || got.item.Attempts != 1 {
				t.Errorf("unexpected claim: %+v", got.item)
			}
		}
	}
	if claims != 1 {
		t.Errorf("got %d successful claims, want one", claims)
	}
}

func openTelegramTestStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func enableTelegramTestRoutes(t *testing.T, store *Store, routes map[string]int64) {
	t.Helper()
	if err := store.EnableTelegramNotifications(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
}

func sendTelegramTestMessage(t *testing.T, store *Store, recipients ...string) int64 {
	t.Helper()
	threadID, err := store.Send("alice", recipients, "status", "private message body")
	if err != nil {
		t.Fatal(err)
	}
	return threadID
}

func claimTelegramTestNotification(t *testing.T, store *Store, now time.Time) TelegramNotification {
	t.Helper()
	item, found, err := store.ClaimTelegramNotification(t.Context(), now)
	if err != nil || !found {
		t.Fatalf("ClaimTelegramNotification = (%+v, %v, %v), want notification", item, found, err)
	}
	return item
}

func expectNoTelegramNotification(t *testing.T, store *Store, now time.Time) {
	t.Helper()
	if item, found, err := store.ClaimTelegramNotification(t.Context(), now); err != nil || found {
		t.Fatalf("ClaimTelegramNotification = (%+v, %v, %v), want no notification", item, found, err)
	}
}

func checkTelegramState(t *testing.T, store *Store, item TelegramNotification, want string) {
	t.Helper()
	var state string
	if err := store.db.QueryRow("SELECT state FROM telegram_notifications WHERE recipient = ? AND message_id = ?", item.Recipient, item.MessageID).
		Scan(&state); err != nil || state != want {
		t.Fatalf("notification state = (%q, %v), want %q", state, err, want)
	}
}
