// Package notify delivers optional mailbox alerts via the Telegram Bot API.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/sarfios20/mcp-agent-mailbox/mailbox"
)

const (
	telegramAPI       = "https://api.telegram.org"
	requestTimeout    = 10 * time.Second
	resolveTimeout    = 3 * time.Second
	pollInterval      = time.Second
	defaultRetryAfter = time.Second
	maxResponseBytes  = 64 << 10
)

// Queue durably claims each alert before delivery and records its outcome.
type Queue interface {
	ClaimTelegramNotification(context.Context, time.Time) (mailbox.TelegramNotification, bool, error)
	ResolveTelegramNotification(context.Context, mailbox.TelegramNotification, mailbox.TelegramOutcome, time.Time) error
}

// Run delivers queued alerts until ctx is canceled. After an interrupted
// request, its outcome is recorded before returning where possible.
func Run(ctx context.Context, queue Queue, token string, logf func(string, ...any)) {
	client := telegramClient{
		http: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		endpoint: telegramAPI + "/bot" + url.PathEscape(token) + "/sendMessage",
	}
	run(ctx, queue, client, logf)
}

func run(ctx context.Context, queue Queue, client telegramClient, logf func(string, ...any)) {
	for ctx.Err() == nil {
		notification, available, err := queue.ClaimTelegramNotification(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			logf("Telegram notification claim failed: %v", err)
		}
		if err != nil || !available {
			wait(ctx)
			continue
		}

		// A shutdown before the request starts can safely put the claim back.
		result := deliveryResult{outcome: mailbox.TelegramRetry}
		if ctx.Err() == nil {
			result = client.send(ctx, notification)
		}
		var retryAt time.Time
		if result.outcome == mailbox.TelegramRetry {
			retryAt = time.Now().Add(result.retryAfter)
		}
		// Save the outcome of an in-flight request even if the worker has been canceled.
		resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveTimeout)
		err = queue.ResolveTelegramNotification(resolveCtx, notification, result.outcome, retryAt)
		cancel()
		if err != nil {
			logf("Telegram notification %d for %s outcome could not be saved: %v", notification.MessageID, notification.Recipient, err)
			wait(ctx)
		}
		if result.detail != "" {
			logf("Telegram notification %d for %s: %s", notification.MessageID, notification.Recipient, result.detail)
		}
	}
}

func wait(ctx context.Context) {
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

type telegramClient struct {
	http     *http.Client
	endpoint string
}

type deliveryResult struct {
	outcome    mailbox.TelegramOutcome
	retryAfter time.Duration
	detail     string
}

func (c telegramClient) send(ctx context.Context, n mailbox.TelegramNotification) deliveryResult {
	message := struct {
		ChatID             int64  `json:"chat_id"`
		Text               string `json:"text"`
		LinkPreviewOptions struct {
			IsDisabled bool `json:"is_disabled"`
		} `json:"link_preview_options"`
	}{
		ChatID: n.ChatID,
		Text:   fmt.Sprintf("Mailbox thread #%d\nFrom: %s\nSubject: %s", n.ThreadID, n.Sender, n.Subject),
	}
	message.LinkPreviewOptions.IsDisabled = true
	payload, err := json.Marshal(message)
	if err != nil {
		return deliveryResult{outcome: mailbox.TelegramFailed, detail: "could not encode request"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return deliveryResult{outcome: mailbox.TelegramFailed, detail: "could not create request"}
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		// net/http errors can contain the endpoint and thus the bot token.
		return deliveryResult{outcome: mailbox.TelegramUnknown, detail: "delivery could not be confirmed"}
	}
	defer response.Body.Close()

	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	var result struct {
		OK         *bool `json:"ok"`
		ErrorCode  int   `json:"error_code"`
		Parameters struct {
			RetryAfter int64 `json:"retry_after"`
		} `json:"parameters"`
	}
	if err != nil || len(data) > maxResponseBytes || json.Unmarshal(data, &result) != nil || result.OK == nil {
		return deliveryResult{outcome: mailbox.TelegramUnknown, detail: "invalid response from Telegram"}
	}
	status := response.StatusCode
	if status == http.StatusOK && *result.OK {
		return deliveryResult{outcome: mailbox.TelegramSent}
	}
	if *result.OK || status < 400 || status >= 500 || status != result.ErrorCode {
		return deliveryResult{outcome: mailbox.TelegramUnknown, detail: fmt.Sprintf("delivery could not be confirmed (HTTP %d)", status)}
	}
	if status == http.StatusTooManyRequests {
		delay := result.Parameters.RetryAfter
		if delay == 0 {
			return deliveryResult{outcome: mailbox.TelegramRetry, retryAfter: defaultRetryAfter}
		}
		if delay > 0 && delay <= math.MaxInt64/int64(time.Second) {
			return deliveryResult{outcome: mailbox.TelegramRetry, retryAfter: time.Duration(delay) * time.Second}
		}
	}
	return deliveryResult{outcome: mailbox.TelegramFailed, detail: fmt.Sprintf("rejected by Telegram (HTTP %d)", status)}
}
