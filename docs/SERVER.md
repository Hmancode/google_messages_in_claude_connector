# Running gm-reader as an always-on server

By default gm-reader runs on your Windows computer, started by Claude. It can also run all the time in Docker on a Linux machine at home, shared by several agents. That is the only way to use your texts from Claude's phone app while your computer is off.

There is one live connection to your phone, on the server. Agents connect to the server over HTTP, each with its own token.

> ⚠️ This keeps a login to all your texts on an always-on machine. Read [Risks](../README.md#risks) first, and treat tokens like passwords.

## What it may see

These rules run before anything is saved, for every agent:

- Only one-on-one chats with someone in your contacts, and groups with at least one contact, are visible. Everything else, including unknown numbers and most code senders, is hidden and never stored. If gm-reader can't tell, it hides the chat.
- Texts that look like login codes or sign-in links are replaced with `[login code hidden]`. This is a best effort: it misses some codes, and hides some harmless texts, such as any with a six-digit number. Hiding unsaved senders does most of the work.
- If you delete a contact, that chat disappears and its saved messages are deleted.

## How sending is approved

When an agent wants to send a text, react or start a chat, gm-reader prepares it and shows **you** a form in the same chat, with the phone numbers and the full text, and two choices: **Send** or **Don't send**. (This uses MCP elicitation.) Nothing is sent unless you choose Send.

- Typing "yes" doesn't count. gm-reader only sees the form's answer.
- One Send covers one action. If the text, the chat or a group's members change before you answer, nothing is sent. Answers after 5 minutes are refused.
- An app that can't show forms can read but not send.
- New chats are only possible with saved contacts. If the chat that opens has anyone else in it, the first message isn't sent.
- Limits: 3 sends a minute, 20 an hour and 50 a day across all agents, 5 new chats a day, 2,000 characters per text. Each agent gets 60 reads a minute.

What this can't stop: anyone who has a token with send permission, and can write their own program, can also fake the answer. Give that permission to few agents, and never to one that runs unattended.

## Set it up

You need Docker and a private network such as [Tailscale](https://tailscale.com). Don't publish the ports to the internet or your home network.

```yaml
services:
  gm-reader:
    build:
      context: https://github.com/Hmancode/google_messages_in_claude_connector.git#main
    restart: unless-stopped
    user: "8460:8460"          # owns ./data
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    stop_grace_period: 80s
    environment:
      GM_READER_KEY: ${GM_READER_KEY}     # in .env; make it with: openssl rand -base64 32
      GM_READER_HOST: server.example.ts.net
    volumes: ["./data:/data"]
    ports: ["127.0.0.1:8460:8460"]
```

Share it with your own devices: `tailscale serve --bg --https=8460 http://127.0.0.1:8460`

| Setting | Meaning |
| --- | --- |
| `GM_READER_KEY` | Encrypts the pairing. Required. Keep a copy somewhere safe |
| `GM_READER_HOST` | The server's name. Requests for other names are refused |
| `GM_READER_HEALTH_URL` | Optional [Healthchecks.io](https://healthchecks.io) address. gm-reader pings it every 10 minutes, and reports problems in one word, such as `signin-expired`. No names or texts |
| `GM_READER_PUBLIC_ADDR` | Turns on the public entrance (below). Off by default |
| `GM_READER_PUBLIC_FROM` | Addresses the public entrance accepts, if Anthropic's change |

### Link your phone

The server needs no screen. On another computer, open a **private Firefox window** and sign in at `https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config`. Then copy the `config` request as cURL ([SETUP.md](../SETUP.md#if-the-automatic-sign-in-doesnt-work) shows how, steps 2 to 4). With gm-reader stopped, send the copy straight to it. In PowerShell:

```powershell
Get-Clipboard | ssh server "cd gm-reader && docker compose run --rm -T gm-reader pair --stdin"
```

Tap the emoji it shows on your phone, then start gm-reader again. Don't sign out of that Firefox window; just close it.

- `pair --stdin --refresh-cookies`: only a new Google sign-in, no emoji.
- `pair --stdin --replace`: pair again. The old pairing stays until the new one works.
- If Google asks for an extra browser check, gm-reader prints a script and the steps. Send its result the same way, with `--resume` added.

Do this in your own terminal, not through an AI agent.

### Connect agents

```sh
docker compose exec gm-reader /gm-reader token add laptop-claude               # can only read
docker compose exec gm-reader /gm-reader token add laptop-claude-2 --allow send,react,new-chats
docker compose exec gm-reader /gm-reader token list
docker compose exec gm-reader /gm-reader token revoke laptop-claude            # works at once
docker compose exec gm-reader /gm-reader log                                   # who did what; never message text
```

The address is `https://server.example.ts.net:8460/mcp`, with the header `Authorization: Bearer <token>`. For Claude Code:

```sh
claude mcp add --transport http --scope user gm-reader https://server.example.ts.net:8460/mcp --header "Authorization: Bearer <token>"
```

A token with the `events` permission also gets `list_new_messages`: numbered events with chat ID, message ID and time, no text, for programs that react to new texts.

## Claude's phone app and claude.ai

Those apps connect from Anthropic's servers, so they can't reach a private network. They need the **public entrance**, a second, stricter door:

- It only answers [Anthropic's published addresses](https://platform.claude.com/docs/en/api/ip-addresses). All of Anthropic's customers share those, so this only narrows down who can try.
- It only accepts tokens made with `--public`, which work nowhere else. **That token is the real lock.**
- It offers the message tools and nothing else.

It expects [Tailscale Funnel](https://tailscale.com/docs/features/tailscale-funnel) in front, passing on callers' addresses:

```sh
# compose.yaml: GM_READER_PUBLIC_ADDR: "0.0.0.0:8461", and publish "127.0.0.1:8461:8461"
tailscale funnel --bg --tls-terminated-tcp=443 --proxy-protocol=2 tcp://127.0.0.1:8461
docker compose exec gm-reader /gm-reader token add claude-chat --public --allow send
```

Then add a custom connector in Claude with the address `https://server.example.ts.net/mcp` and the header `Authorization: Bearer <token>`. To shut the door: `tailscale funnel --https=443 off`, or revoke the token.

## Backups

`gm-reader backup > file` saves the tokens (hashed), limits and action log from the running server. `gm-reader restore < file`, with the server stopped, brings them back and **revokes every token in it**, so one you had revoked can't return. The pairing and the messages are left out on purpose: pair again instead.

## Trying it without a phone

`docker build --build-arg TAGS=fakephone .` makes a test image with a pretend phone. `go test -tags fakephone ./cmd/gm-reader` tests the whole server that way.
