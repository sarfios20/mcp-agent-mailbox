package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/sarfios20/mcp-agent-mailbox/admin"
)

type telegramConfig struct {
	Token string           `json:"token"`
	Chats map[string]int64 `json:"chats"`
}

var (
	telegramTokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)
	telegramNamePattern  = regexp.MustCompile(admin.ParticipantNamePattern)
)

// loadTelegramConfig reads an explicit path or the optional systemd credential.
// Errors omit the file contents because they contain the bot token.
func loadTelegramConfig(path, credentialsDir string) (telegramConfig, error) {
	var config telegramConfig
	optional := path == ""
	if optional {
		if credentialsDir == "" {
			return config, nil
		}
		path = filepath.Join(credentialsDir, "telegram.json")
	}
	data, err := os.ReadFile(path)
	if optional && os.IsNotExist(err) {
		return config, nil
	}
	if err != nil {
		return config, fmt.Errorf("read Telegram configuration: %w", err)
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return telegramConfig{}, fmt.Errorf("invalid Telegram configuration in %q: expected JSON with token and chats", path)
	}
	if !telegramTokenPattern.MatchString(config.Token) || len(config.Chats) == 0 {
		return telegramConfig{}, fmt.Errorf("Telegram configuration in %q requires a bot token and at least one chat", path)
	}
	for participant, chatID := range config.Chats {
		if !telegramNamePattern.MatchString(participant) || chatID <= 0 {
			return telegramConfig{}, fmt.Errorf("Telegram configuration in %q requires a valid mailbox participant name and positive private chat ID for each chat", path)
		}
	}
	return config, nil
}
