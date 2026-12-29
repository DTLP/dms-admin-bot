# dms-admin-bot

A Telegram bot that manages aliases on **[docker-mailserver](https://docker-mailserver.github.io)**.
It is specific to docker-mailserver — it relies on the `setup` CLI and the
`postfix-virtual.cf` database, so it will not work with any other mail server.
It exposes list/add/delete operations over Telegram, restricted to a single
owner.

Written in Go; it runs as a container or a bare binary on the same host as the
mail server.

## How it works

The bot talks to the Docker daemon (through a restricted socket proxy by
default). It reads the alias database (`postfix-virtual.cf`) directly and
executes `docker exec <container> setup alias <add|del>` for changes, which is
how docker-mailserver manages aliases natively.

Because the bot only makes outbound connections to the Telegram API
(long polling), no inbound ports or VPN access are required.

## Usage

| Command                            | Action                                                            |
| ---------------------------------- | ----------------------------------------------------------------- |
| `/alias_list [mailbox\|*]`         | List aliases (sorted, paginated) for one mailbox; `*` lists all   |
| `/alias_add <alias> [mailbox]`     | Add `alias@domain` → `mailbox`                                    |
| `/alias_delete <alias> [mailbox]`  | Remove an alias → mailbox mapping (asks for confirmation)         |
| `/password_reset <mailbox>`        | Reset a mailbox password to a random value (asks for confirmation) |

`alias` is the local part of an address; the domain is appended from
`MAIL_DOMAIN`. `mailbox` is either a local part (an existing account or alias,
which is verified before adding) or a full external address such as
`someone@external.example`. When `DEFAULT_MAILBOX` is set, `mailbox` may be
omitted from any command and the default is used instead; when it is not set,
omitting the mailbox from `/alias_add` or `/alias_delete` is an error. For
`/alias_list`, a bare command lists the default mailbox's aliases when
`DEFAULT_MAILBOX` is set, and `/alias_list *` always lists every alias. For
example, with `MAIL_CONTAINER=mail`, `/alias_add support admin` is equivalent
to:

```sh
docker exec mail setup alias add support@example.com admin@example.com
```

## Password reset

`/password_reset <mailbox>` asks for confirmation, generates a fresh random
password, drops all IMAP/POP3 sessions for the mailbox, flushes Dovecot's auth
cache, and sends the new password in a separate message.

The password is not stored by the bot. If the Telegram message is lost, reset it
again.

## Login alerts

The bot can also watch the mail container's logs and send a Telegram message
when a mailbox logs in from an address it has not seen before. Alerts are opt-in
per mailbox.

### Configuration

Alerts are configured in `config.json` inside `STATE_DIR`. The bot creates a
default file on first start. A typical deployment looks like this:

```json
{
  "alerting": {
    "poll_seconds": 60,
    "allow": ["192.168.1.10"],
    "suppress": [
      { "client": "Example Mail 1.2.3", "network": "Example Network" }
    ],
    "mailboxes": {
      "admin@example.com": {
        "allow": ["192.168.1.0/24"]
      },
      "sales@example.com": {
        "disabled": true,
        "allow": ["192.168.2.10"]
      }
    }
  }
}
```

The addresses above are private-range placeholders, not real hosts. Replace
them with the addresses your mail server actually sees.

What the fields mean:

- **A mailbox present in `mailboxes` is watched.** Omit it to leave it silent.
  Add `"disabled": true` to pause alerts while keeping its allowlist.
- **`allow` at the top level applies to every mailbox.** The per-mailbox
  `allow` list adds to it. This avoids duplicating your home address in every
  mailbox.
- **Allowed is not the same as seen.** Allowed addresses are explicit trust and
  live in `config.json`. Seen addresses are bot state in `state.json`: they have
  produced one alert and will not produce another until the seen entry ages out
  (180 days). Allowing an address removes it from seen; removing it from the
  allowlist makes the next login alert again.
- **`suppress`** drops an alert without sending it when the IMAP client name
  and the RDAP network both contain the given text, ignoring case. Both fields
  are required, so a rule can never match on the network alone. The address is
  not recorded as seen, so a login alerts again if the rule stops matching,
  the client version changes, or the rule is removed. If RDAP fails and the
  network is unknown, the rule does not match and the alert is sent. The client
  name comes from the client's own IMAP ID command, so a rule like this also
  silences an attacker who claims the same client on the same network. The bot
  waits up to 5 seconds for the IMAP ID event before sending an alert, because
  Dovecot logs it separately from the login.
- **`poll_seconds`** is the scan interval, from 10 to 3600 seconds. The default
  is 60.

The bot re-reads `config.json` every scan and wakes early when the file
changes, so no container restart is needed.

### Alert actions

Each alert lists the new address, its network and, when the mail client sends
an IMAP ID command, the client name and version. The buttons are:

- **Lock mailbox** — bans the address in the fail2ban `custom` jail, drops all
  IMAP/POP3 sessions for the mailbox, flushes Dovecot's auth cache, rotates the
  password, and sends the new password in a separate message.
- **Acknowledge** — closes the alert without adding the address to the
  allowlist. The address stays in `state.json` as seen, so it will not alert
  again until the seen entry ages out.

Both buttons ask for confirmation before doing anything. Acknowledge is
deliberately not the same as an allowlist entry: it stops the message without
recording trust. Allowlists live in `config.json`, so mirror any change into
your deployment/Terraform source; the bot does not edit them from Telegram.

A successful Lock also removes the address from `seen` for every mailbox,
because the fail2ban ban is global. If you later unban it, the next login
alerts again. Acknowledge leaves it in `seen`.

The new password is sent to `ALERT_CHAT_ID`, so keep that pointing at a private
chat. The ban applies to mail ports only. Locking does not block SSH, the VPN,
or the Pangolin dashboard.

### State

`STATE_DIR` holds:

- `config.json` — your settings. Safe to edit by hand.
- `state.json` — seen addresses, pending alerts and the log cursor. Owned by the
  bot.

Mount `STATE_DIR` on a persistent volume. Without one, the bot starts fresh
after the container is recreated.

## Setup and running

The image is published to the GitHub Container Registry as
`ghcr.io/dtlp/dms-admin-bot` — `latest` plus version tags (a git tag `v1.0.0`
produces `v1.0.0` and `v1.0`).

1. Create a bot with [@BotFather](https://t.me/BotFather) and note the token.
2. Get your numeric user id from [@userinfobot](https://t.me/userinfobot).
3. Start the bot using the method you prefer (see below), providing these
   required environment variables:

| Variable          | Required | Description                                                         |
| ----------------- | -------- | ------------------------------------------------------------------- |
| `BOT_TOKEN`       | yes      | Telegram bot token from @BotFather                                  |
| `BOT_USER_ID`     | yes      | Your numeric Telegram user id from @userinfobot                     |
| `MAIL_CONTAINER`  | yes      | Name of the docker-mailserver container                             |
| `MAIL_DOMAIN`     | yes      | Domain the mail server hosts                                        |
| `DEFAULT_MAILBOX` | no       | Mailbox used when a command omits it (local part or full address)   |
| `STATE_DIR`       | no       | Directory for `config.json` and `state.json` (default `/var/lib/dms-admin-bot`) |
| `ALERT_CHAT_ID`   | no       | Chat that receives login alerts (defaults to `BOT_USER_ID`)         |

Only `BOT_USER_ID` is allowed to issue commands — everyone else is ignored.

### A note on security

To manage aliases, the bot runs commands inside your mail container. Docker
commands go through a special file called the **Docker socket**, and access to
that socket is effectively full control of Docker on the machine. So it matters
who gets it:

- **With the socket proxy (recommended):** the bot talks to a small helper
  container that forwards a limited set of Docker API calls. The shipped
  configuration still grants the bot *write* access to container endpoints: it
  can create containers from images already on the host, run commands inside
  any container (not just the mail one), attach to running containers, and
  write files into a container's filesystem. It cannot stop, start, restart,
  pause, or remove containers, and it cannot touch images, networks, or
  volumes. This is narrower than the raw socket, but it is still dangerous: if
  the bot is compromised, an attacker can run commands inside any container on
  the host. Treat the bot itself as a highly privileged process.
- **Without the proxy (simplest):** the bot gets direct access to the Docker
  socket. If the bot is ever compromised, so is the whole server. One command to
  run, but only do this if you accept that risk.

Pick one of the following:

### Locally with the socket proxy (Docker Compose)

```sh
BOT_TOKEN=<token> \
BOT_USER_ID=<id> \
MAIL_CONTAINER=mail \
MAIL_DOMAIN=example.com \
  make up        # pulls the published image, then docker compose up -d
```

### Without the proxy (one-line `docker run`)

The bot gets the full Docker socket directly (see the security note above):

```sh
docker run -d \
  --name dms-admin-bot \
  --restart unless-stopped \
  -e BOT_TOKEN=<token> \
  -e BOT_USER_ID=<id> \
  -e MAIL_CONTAINER=mail \
  -e MAIL_DOMAIN=example.com \
  -v /var/run/docker.sock:/var/run/docker.sock \
  ghcr.io/dtlp/dms-admin-bot:latest
```

### Deploy to a remote mail server over SSH (with the proxy)

```sh
BOT_TOKEN=<token> \
BOT_USER_ID=<id> \
MAIL_CONTAINER=mail \
MAIL_DOMAIN=example.com \
  make deploy SSH_KEY=~/.ssh/my-key MAIL_HOST=mail.example.com
```

This copies `docker-compose.yaml` to the host, pulls the published image from
GHCR, and starts it. All four variables above are forwarded to the remote
`docker compose` commands. The host, SSH key and remote directory are
configurable Make variables (`SSH_USER`, `SSH_KEY`, `MAIL_HOST`, `REMOTE_DIR`).
