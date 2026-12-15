package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/sarfios20/mcp-agent-mailbox/admin"
	"github.com/sarfios20/mcp-agent-mailbox/mailbox"
	"github.com/sarfios20/mcp-agent-mailbox/notify"
)

// main dispatches non-interactive subcommands and emits one JSON result for administration.
func main() {
	os.Exit(run(os.Args[1:]))
}

// run validates subcommand arguments and returns the CLI exit status.
func run(args []string) int {
	usage := func() int {
		_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"error": "usage: mcp-agent-mailbox serve [--data DIR] [--port N] | install [--port N] | add <name> --pubkey <file|-> --host <ssh-host> [--data DIR] | invite <name> --host <ssh-host> [--data DIR] | remove <name> [--data DIR] | doctor | backup [--data DIR] | uninstall", "detail": nil})
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	var result any
	var err error
	exitCode := 0
	switch args[0] {
	case "serve":
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		data := flags.String("data", defaultDataDir, "data directory")
		port := flags.Int("port", defaultPort, "SSH port")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *port < 1 || *port > 65535 {
			return usage()
		}
		err = serve(*data, *port)
		if err == nil {
			return 0
		}
	case "install":
		flags := flag.NewFlagSet("install", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		port := flags.Int("port", defaultPort, "SSH port")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *port < 1 || *port > 65535 {
			return usage()
		}
		result, err = admin.Install(*port)
	case "add":
		if len(args) < 2 {
			return usage()
		}
		flags := flag.NewFlagSet("add", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		pubkey := flags.String("pubkey", "", "OpenSSH public key file or - for stdin")
		host := flags.String("host", "", "SSH host")
		data := flags.String("data", defaultDataDir, "data directory")
		name := args[1]
		if flags.Parse(args[2:]) != nil || flags.NArg() != 0 {
			return usage()
		}
		if *pubkey == "" || *host == "" {
			return usage()
		}
		result, err = admin.Add(name, *pubkey, *host, *data)
	case "invite":
		if len(args) < 2 {
			return usage()
		}
		flags := flag.NewFlagSet("invite", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		host := flags.String("host", "", "SSH host")
		data := flags.String("data", defaultDataDir, "data directory")
		if flags.Parse(args[2:]) != nil || flags.NArg() != 0 || *host == "" {
			return usage()
		}
		result, err = admin.Invite(args[1], *host, *data)
	case "remove":
		if len(args) < 2 {
			return usage()
		}
		flags := flag.NewFlagSet("remove", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		data := flags.String("data", defaultDataDir, "data directory")
		if flags.Parse(args[2:]) != nil || flags.NArg() != 0 {
			return usage()
		}
		result, err = admin.Remove(args[1], *data)
	case "doctor":
		if len(args) != 1 {
			return usage()
		}
		var diagnosis admin.DoctorResult
		diagnosis, err = admin.Doctor()
		result = diagnosis
		if !diagnosis.OK {
			exitCode = 1
		}
	case "backup":
		flags := flag.NewFlagSet("backup", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		data := flags.String("data", defaultDataDir, "data directory")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
			return usage()
		}
		result, err = admin.Backup(*data)
	case "uninstall":
		if len(args) != 1 {
			return usage()
		}
		result, err = admin.Uninstall()
	default:
		return usage()
	}
	if err != nil {
		_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"error": err.Error(), "detail": nil})
		return 1
	}
	_ = json.NewEncoder(os.Stdout).Encode(result)
	return exitCode
}

// serve opens the data directory and serves MCP over its own SSH listener.
func serve(dataDir string, port int) error {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return err
	}
	// MkdirAll keeps an existing directory's mode, and SQLite creates files 0644 under a usual umask.
	info, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("data directory %s has mode %04o; other users could read the mailbox, chmod 700 it", dataDir, info.Mode().Perm())
	}
	if err := admin.BecomeDataOwner(dataDir); err != nil {
		return err
	}
	telegram, err := loadTelegramConfig(os.Getenv("MCP_AGENT_MAILBOX_TELEGRAM_CONFIG"), os.Getenv("CREDENTIALS_DIRECTORY"))
	if err != nil {
		return err
	}
	store, err := mailbox.Open(filepath.Join(dataDir, "mailbox.db"))
	if err != nil {
		return err
	}
	defer store.Close()
	server, err := newSSHServer(store, dataDir, port)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := store.EnableTelegramNotifications(context.Background(), telegram.Chats); err != nil {
		return err
	}
	data, err := json.Marshal(map[string]int{"port": port})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dataDir, "server.json"), append(data, '\n'), 0600); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"serving": true, "port": port, "data": dataDir}); err != nil {
		return err
	}
	if len(telegram.Chats) == 0 {
		return server.Serve(listener)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		notify.Run(ctx, store, telegram.Token, log.Printf)
	}()
	serverClosed := make(chan struct{})
	go func() {
		defer close(serverClosed)
		<-ctx.Done()
		_ = listener.Close()
		_ = server.Close()
	}()
	err = server.Serve(listener)
	stopping := ctx.Err() != nil
	cancel()
	<-workerDone
	<-serverClosed
	if stopping {
		return nil
	}
	return err
}
