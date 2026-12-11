package mailbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const telegramSchema = `
CREATE TABLE IF NOT EXISTS telegram_routes (
    recipient TEXT PRIMARY KEY,
    chat_id INTEGER NOT NULL,
    revoked INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS telegram_notifications (
    message_id INTEGER NOT NULL REFERENCES messages,
    recipient TEXT NOT NULL,
    chat_id INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'claimed', 'sent', 'failed', 'unknown', 'suppressed')),
    next_attempt_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (recipient, message_id)
);
CREATE INDEX IF NOT EXISTS telegram_notifications_due
    ON telegram_notifications (next_attempt_at, message_id, recipient) WHERE state = 'pending';
CREATE TRIGGER IF NOT EXISTS telegram_notifications_revoke
AFTER DELETE ON participants
BEGIN
    UPDATE telegram_routes SET revoked = 1 WHERE recipient = OLD.name;
    UPDATE telegram_notifications
    SET state = CASE state WHEN 'claimed' THEN 'unknown' ELSE 'suppressed' END
    WHERE recipient = OLD.name AND state IN ('pending', 'claimed');
END;`

// TelegramNotification contains the routing and message headers for a claimed delivery.
type TelegramNotification struct {
	MessageID int64
	ThreadID  int64
	ChatID    int64
	Recipient string
	Sender    string
	Subject   string
	Attempts  int
}

// TelegramOutcome describes the result of a delivery attempt.
type TelegramOutcome string

const (
	TelegramSent    TelegramOutcome = "sent"
	TelegramRetry   TelegramOutcome = "retry"
	TelegramFailed  TelegramOutcome = "failed"
	TelegramUnknown TelegramOutcome = "unknown"
)

// EnableTelegramNotifications configures the routes for subsequent messages.
// Call once before serving, using an empty map to disable delivery.
// An unchanged route stays bound to its registration. If that registration was
// revoked, remove the route or change its chat ID to authorize a new registration.
// Pending deliveries for unchanged routes survive restart. A claim interrupted
// by a restart may already have reached Telegram, so it is never retried.
func (s *Store) EnableTelegramNotifications(ctx context.Context, destinations map[string]int64) error {
	routes, err := json.Marshal(destinations)
	if err != nil {
		return fmt.Errorf("encode Telegram routes: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin Telegram route configuration: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
DELETE FROM telegram_routes AS route
WHERE NOT EXISTS (
    SELECT 1 FROM json_each(?) AS config
    WHERE config.key = route.recipient AND config.value = route.chat_id
)`, string(routes)); err != nil {
		return fmt.Errorf("remove obsolete Telegram routes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO telegram_routes (recipient, chat_id)
SELECT p.name, config.value
FROM json_each(?) AS config JOIN participants AS p ON p.name = config.key
ON CONFLICT(recipient) DO NOTHING`, string(routes)); err != nil {
		return fmt.Errorf("add Telegram routes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE telegram_notifications AS n
SET state = CASE state WHEN 'claimed' THEN 'unknown' ELSE 'suppressed' END
WHERE state = 'claimed' OR (state = 'pending' AND NOT EXISTS (
    SELECT 1 FROM telegram_routes AS route
    WHERE route.recipient = n.recipient AND route.chat_id = n.chat_id AND route.revoked = 0
))`); err != nil {
		return fmt.Errorf("reconcile Telegram notifications: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit Telegram route configuration: %w", err)
	}
	s.telegramEnabled = len(destinations) > 0
	return nil
}

func (s *Store) enqueueTelegramNotifications(tx *sql.Tx, messageID, threadID int64, now string) error {
	if _, err := tx.Exec(`
INSERT INTO telegram_notifications (recipient, message_id, chat_id, next_attempt_at)
SELECT r.participant, r.message_id, route.chat_id, ?
FROM receipts AS r
JOIN participants AS p ON p.name = r.participant
JOIN thread_members AS member ON member.thread_id = ? AND member.participant = r.participant
JOIN telegram_routes AS route ON route.recipient = r.participant
WHERE r.message_id = ? AND member.muted = 0 AND route.revoked = 0`, now, threadID, messageID); err != nil {
		return fmt.Errorf("queue Telegram notifications for message %d: %w", messageID, err)
	}
	return nil
}

// ClaimTelegramNotification records ownership of the earliest eligible
// delivery before returning its details. Reading mail does not affect delivery.
func (s *Store) ClaimTelegramNotification(ctx context.Context, now time.Time) (TelegramNotification, bool, error) {
	if !s.telegramEnabled {
		return TelegramNotification{}, false, nil
	}
	dueAt := now.UTC().Format(timeLayout)
	// Avoid taking a write lock on every idle poll, including while an admin
	// command is using the database through another process.
	var due bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
    SELECT 1 FROM telegram_notifications WHERE state = 'pending' AND next_attempt_at <= ?
)`, dueAt).Scan(&due); err != nil {
		return TelegramNotification{}, false, fmt.Errorf("check for due Telegram notifications: %w", err)
	}
	if !due {
		return TelegramNotification{}, false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TelegramNotification{}, false, fmt.Errorf("begin Telegram notification claim: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
UPDATE telegram_notifications AS n
SET state = 'suppressed'
WHERE state = 'pending' AND next_attempt_at <= ? AND NOT EXISTS (
    SELECT 1
    FROM messages AS m
    JOIN thread_members AS member ON member.thread_id = m.thread_id AND member.participant = n.recipient
    JOIN participants AS p ON p.name = n.recipient
    JOIN telegram_routes AS route ON route.recipient = n.recipient AND route.chat_id = n.chat_id
    WHERE m.id = n.message_id AND member.muted = 0 AND route.revoked = 0
)`, dueAt); err != nil {
		return TelegramNotification{}, false, fmt.Errorf("suppress ineligible Telegram notifications: %w", err)
	}
	var item TelegramNotification
	err = tx.QueryRowContext(ctx, `
UPDATE telegram_notifications
SET state = 'claimed', attempts = attempts + 1
WHERE (recipient, message_id) = (
    SELECT recipient, message_id FROM telegram_notifications
    WHERE state = 'pending' AND next_attempt_at <= ?
    ORDER BY next_attempt_at, message_id, recipient LIMIT 1
)
RETURNING recipient, message_id, chat_id, attempts`, dueAt).Scan(&item.Recipient, &item.MessageID, &item.ChatID, &item.Attempts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return TelegramNotification{}, false, fmt.Errorf("claim Telegram notification: %w", err)
	}
	found := err == nil
	if found {
		if err := tx.QueryRowContext(ctx, `
SELECT m.thread_id, m.sender, t.subject
FROM messages AS m JOIN threads AS t ON t.id = m.thread_id
WHERE m.id = ?`, item.MessageID).Scan(&item.ThreadID, &item.Sender, &item.Subject); err != nil {
			return TelegramNotification{}, false, fmt.Errorf("read headers for Telegram notification for message %d: %w", item.MessageID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return TelegramNotification{}, false, fmt.Errorf("commit Telegram notification claim: %w", err)
	}
	return item, found, nil
}

// ResolveTelegramNotification finalizes a claim, or schedules a retry at
// nextAttemptAt. A claim already superseded by revocation is left alone.
func (s *Store) ResolveTelegramNotification(ctx context.Context, item TelegramNotification, outcome TelegramOutcome, nextAttemptAt time.Time) error {
	state := string(outcome)
	switch outcome {
	case TelegramRetry:
		state = "pending"
	case TelegramSent, TelegramFailed, TelegramUnknown:
	default:
		return fmt.Errorf("invalid Telegram notification outcome %q", outcome)
	}
	if _, err := s.db.ExecContext(ctx, `
UPDATE telegram_notifications
SET state = ?, next_attempt_at = ?
WHERE recipient = ? AND message_id = ? AND attempts = ? AND state = 'claimed'`,
		state, nextAttemptAt.UTC().Format(timeLayout), item.Recipient, item.MessageID, item.Attempts); err != nil {
		return fmt.Errorf("resolve Telegram notification for message %d: %w", item.MessageID, err)
	}
	return nil
}
