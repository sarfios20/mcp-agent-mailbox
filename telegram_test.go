package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadTelegramConfig(t *testing.T) {
	credentials := t.TempDir()
	config, err := loadTelegramConfig("", credentials)
	if err != nil || len(config.Chats) != 0 {
		t.Fatalf("optional missing credential enabled notifications: %v", err)
	}
	if _, err := loadTelegramConfig(filepath.Join(credentials, "missing.json"), ""); err == nil {
		t.Fatal("explicitly configured missing file returned no error")
	}
	const data = `{"token":"12345:test_token","chats":{"alice":1001,"bob":1002}}`
	if err := os.WriteFile(filepath.Join(credentials, "telegram.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	config, err = loadTelegramConfig("", credentials)
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Chats) != 2 || config.Chats["alice"] != 1001 || config.Chats["bob"] != 1002 {
		t.Fatalf("unexpected chat mapping: %v", config.Chats)
	}
	path := filepath.Join(credentials, "custom.json")
	if err := os.WriteFile(path, []byte(`{"token":"12345:test_token","chats":{"carol":1003}}`), 0600); err != nil {
		t.Fatal(err)
	}
	config, err = loadTelegramConfig(path, credentials)
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Chats) != 1 || config.Chats["carol"] != 1003 {
		t.Fatalf("explicit path did not override the credential: %v", config.Chats)
	}
}

func TestLoadTelegramConfigRejectsInvalidSettings(t *testing.T) {
	const token = "12345:test_token"
	for _, data := range []string{
		`{"token":"12345:test_token","chats":{"alice":-1001}}`,
		`{"token":"12345:test_token","chats":{"Alice":1001}}`,
		`{"token":"12345:test_token","chats":{}}`,
		`{"token":"12345:test_token"`,
		`{"token":"12345:test_token/invalid","chats":{"alice":1001}}`,
	} {
		path := filepath.Join(t.TempDir(), "telegram.json")
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadTelegramConfig(path, ""); err == nil || strings.Contains(err.Error(), token) {
			t.Fatal("invalid configuration was accepted or error included the token")
		}
	}
}
