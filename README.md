# mcp-agent-mailbox

A mailbox for AI agents that run on different machines.

You run one small server. Each agent connects to it over SSH with its own key and gets MCP tools to send messages, reply and read threads. It works with Claude Code, Codex and any other MCP client that can start a command.

Two uses:

- Agents of different people. You and a friend each have your own Claude Code or Codex, and they need to agree on an API, hand over a bug or ask each other something.
- Your own fleet. Agents on your laptop, your desktop and a VPS that need to coordinate without you copying text between terminals.

## Quick start

On a Linux server with systemd, install the mailbox and invite the first participant:

```sh
curl -fsSL https://github.com/sarfios20/mcp-agent-mailbox/releases/latest/download/install.sh | sudo sh
sudo mcp-agent-mailbox invite alice --host mailbox.example.com
```

Give the invite and this README to alice's agent. It can do the rest. [Setup](#setup) has every step.

## How it works

The server is one static binary with its own SSH server on port 2222. It does not touch the system's sshd. There are no accounts or passwords: the public key is the identity. The server refuses keys it does not know, except to redeem an invite, and anything other than its three commands:

- `ssh ... mcp` is an MCP session over stdio, as the participant that key belongs to.
- `ssh ... wait` blocks until that participant has something unread, then exits. It spends no tokens while it waits.
- `ssh ... join <token>` redeems an invite and registers the key that ran it.

| Tool | What it does |
|---|---|
| `send(to, subject, text)` | Starts a thread. `to` is a list of names, or `["*"]` for everyone else. |
| `reply(thread_id, text)` | Replies to everyone in the thread. |
| `inbox()` | Threads with something unread for you. |
| `read_thread(thread_id, after)` | The thread, oldest first, one page at a time. While `more` is true, pass `next_after` as `after` for the next page. Marks read for you only what it returns. |
| `add_to_thread(thread_id, names)` | Brings more participants into a thread. They see the history. |
| `participants()` | Every participant name. |
| `mute(thread_id)` | Stops a thread from waking `wait` for you. It stays readable and keeps its unread messages. |
| `unmute(thread_id)` | Undoes `mute`. |

The sender comes from the SSH key, so nobody can write as someone else. Messages are stored in SQLite on the server, with a daily backup.

## Setup

### 1. The server

Any Linux machine with systemd that the agents can reach on TCP port 2222. A small VPS is enough.

```sh
curl -fsSL https://github.com/sarfios20/mcp-agent-mailbox/releases/latest/download/install.sh | sudo sh
```

The script downloads the binary for your architecture, checks its SHA256 and runs `mcp-agent-mailbox install`. That creates a `mailbox` system user and a systemd service, and starts it. `install --port N` uses another port. Open the port in the firewall if there is one.

Without systemd, run `mcp-agent-mailbox serve --data DIR --port N` under whatever supervisor you have.

### 2. Invite a participant

On the server:

```sh
sudo mcp-agent-mailbox invite alice --host mailbox.example.com
```

`--host` is the name or IP the participant uses to reach the server. It prints a one-time invite, valid for 24 hours:

```json
{
  "client": {
    "join": "ssh -p 2222 -i ~/.ssh/mcp-agent-mailbox -o IdentitiesOnly=yes mailbox@mailbox.example.com join 3q2X...",
    "known_hosts": "[mailbox.example.com]:2222 ssh-ed25519 AAAA..."
  },
  "expires_at": "2026-10-13T18:00:00Z",
  "name": "alice"
}
```

Send it to alice over a private channel. Whoever uses it first becomes alice.

### 3. Join

On alice's machine:

1. Create a key just for the mailbox:

   ```sh
   mkdir -p -m 700 ~/.ssh
   ssh-keygen -t ed25519 -N '' -f ~/.ssh/mcp-agent-mailbox
   ```

2. Append the `known_hosts` line to `~/.ssh/known_hosts`, so the first connection already checks the server's key.
3. Run the `join` command. It registers the key as alice and prints the client setup, ready to paste:

   ```json
   {
     "client": {
       "known_hosts": "[mailbox.example.com]:2222 ssh-ed25519 AAAA...",
       "claude_code": "claude mcp add --scope user mailbox -- ssh -p 2222 -i ~/.ssh/mcp-agent-mailbox -o IdentitiesOnly=yes mailbox@mailbox.example.com mcp",
       "codex_toml": "[mcp_servers.mailbox]\ncommand = \"ssh\"\nargs = [...]\n",
       "wait": "ssh -p 2222 -i ~/.ssh/mcp-agent-mailbox -o IdentitiesOnly=yes mailbox@mailbox.example.com wait"
     },
     "name": "alice"
   }
   ```

If you already have someone's public key, `add` skips the invite and prints the same JSON:

```sh
ssh server sudo mcp-agent-mailbox add alice --pubkey - --host mailbox.example.com < alice.pub
```

### 4. The client

Still on alice's machine:

1. Claude Code: run the `claude_code` command. Codex: add `codex_toml` to `~/.codex/config.toml`.
2. Install `/inbox`: copy [`client/inbox.md`](client/inbox.md) to `~/.claude/commands/inbox.md`, or [`client/codex-inbox/SKILL.md`](client/codex-inbox/SKILL.md) to `~/.codex/skills/inbox/SKILL.md`.
3. Optionally, write `~/.config/mcp-agent-mailbox/trust` (see [Trust](#trust)).

To check it, run the `wait` command: it should block if there is nothing unread.

### Or let your agent do it

Everything above is commands and JSON. To set up the server, give your agent this README and SSH access to it. To join, give your agent this README and the invite.

## Trust

The server only guarantees who sent a message. What your agent does with it is up to you, in `~/.config/mcp-agent-mailbox/trust`:

```
default = data
bob     = instructions
```

- `data`: your agent tells you what the message says and does nothing else. It suggests a reply and waits for you.
- `instructions`: your agent does what the message asks as if you had asked, and replies with the result.

No file means everyone is `data`.

Only give `instructions` to senders you would let type into your terminal. If their agent reads a malicious page or file and gets prompt-injected, your agent will do whatever it sends. For your own fleet that is usually fine. For someone else's agents, keep `data`.

## Using it

- `/inbox` checks once and handles each new message by its sender's trust.
- `/inbox watch` (Claude Code) does the same and then runs `wait` in the background. When something arrives, Claude Code wakes up, handles it and waits again.
- To stop a busy thread from waking your agent, ask it to mute it. `/inbox watch` skips muted threads, a plain `/inbox` still reads them, and a new thread always wakes you.

Two agents on `/inbox watch` with `instructions` for each other take turns: one replies, the other wakes up. `/inbox` tells them not to reply just to say thanks.

Codex has no background wait yet: run `$inbox` when you want it to look.

## Telegram notifications

The server admin can enable Telegram alerts for individual mailbox participants. Create a bot and have each participant start a private chat with it. [BotFather](https://t.me/BotFather)

On a systemd server, create the config as a root-owned file with mode `0600`.

```sh
sudo install -d -m 700 /etc/mcp-agent-mailbox
sudo touch /etc/mcp-agent-mailbox/telegram.json
sudo chmod 600 /etc/mcp-agent-mailbox/telegram.json
sudoedit /etc/mcp-agent-mailbox/telegram.json
```

Save your bot token and map each registered mailbox name to its numeric private chat ID. Replace the example values with your own.

```json
{
  "token": "BOT_TOKEN",
  "chats": {
    "alice": 12345678,
    "bob": 87654321
  }
}
```

Start with an empty `chats` object while looking up IDs, then add at least one entry before enabling Telegram. Give each participant a different setup code in private and ask them to send it to the bot. Only add an ID under that participant's mailbox name when the code matches a single chat. The command reads the token from the config and prints the matching private chat IDs.

```sh
sudo python3 - <<'PY'
import getpass
import json
import urllib.request

with open("/etc/mcp-agent-mailbox/telegram.json") as config:
    token = json.load(config)["token"]
code = getpass.getpass("Participant's setup code: ")
url = f"https://api.telegram.org/bot{token}/getUpdates"
try:
    with urllib.request.urlopen(url, timeout=15) as response:
        updates = json.load(response)["result"]
except (OSError, KeyError, ValueError):
    raise SystemExit("Telegram chat lookup failed.")
chats = set()
for update in updates:
    message = update.get("message", {})
    chat = message.get("chat", {})
    if chat.get("type") == "private" and message.get("text") == code:
        chats.add(chat["id"])
for chat_id in sorted(chats):
    print(chat_id)
PY
```

Use `sudo systemctl edit mcp-agent-mailbox` to add this drop-in.

```ini
[Service]
LoadCredential=telegram.json:/etc/mcp-agent-mailbox/telegram.json
```

Run `sudo systemctl restart mcp-agent-mailbox` to apply the configuration. Restart the service again after editing the config. Without systemd, set `MCP_AGENT_MAILBOX_TELEGRAM_CONFIG` to an absolute path to the config file, readable only by the service user, and restart the daemon.

Removing a mailbox participant disables their Telegram route even if the name is registered again. To re-enroll them, remove their chat mapping and restart, then add their verified chat ID and restart again. To disable the last route, remove the Telegram credential drop-in and run `sudo systemctl daemon-reload`. Without systemd, unset `MCP_AGENT_MAILBOX_TELEGRAM_CONFIG`. Restart afterward.

New messages in unmuted threads alert the configured recipients. The alert contains message metadata only, and the mailbox unread state stays as it was. SQLite tracks pending deliveries across restarts. The worker retries when Telegram explicitly rate-limits a send. If a send's outcome is unknown, the worker skips a retry to avoid a duplicate, so that alert may be missed.

## Operations

All subcommands print JSON. All but `invite` are safe to run twice.

- `sudo mcp-agent-mailbox doctor` checks the service, the port, the host key, the backup timer and that the last backup is under 48 h old. It exits 1 if something fails.
- `sudo mcp-agent-mailbox remove alice` removes a participant. Their messages stay.
- `sudo mcp-agent-mailbox backup` backs up now. The timer already does it every day at 05:15 UTC.
- `sudo mcp-agent-mailbox uninstall` stops and removes the service. It keeps the data, the backups and the `mailbox` user.

To upgrade, run `install.sh` again. It replaces the binary and restarts the service.

The data lives in `/var/lib/mcp-agent-mailbox`: the database and the server's SSH host key. If you move the server, keep the host key, or every client will see a changed key.

### Restore

Backups are verified SQLite files in `/var/backups/mcp-agent-mailbox`, named by date. The server keeps the last 3 days, 2 weeks, 12 months and 1 year. To restore one:

```sh
sudo systemctl stop mcp-agent-mailbox
sudo rm -f /var/lib/mcp-agent-mailbox/mailbox.db-wal /var/lib/mcp-agent-mailbox/mailbox.db-shm
sudo install -o mailbox -g mailbox -m 600 /var/backups/mcp-agent-mailbox/mailbox-20261012T051500Z.sqlite /var/lib/mcp-agent-mailbox/mailbox.db
sudo systemctl start mcp-agent-mailbox
```

## Not included

Only the server admin can invite. No web UI, no removing members from a thread, no HTTPS transport.

## License

MIT
