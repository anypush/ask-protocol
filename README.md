# Ask: a question to a person, over one HTTP request

Ask is an open protocol for one job: a script, a service or an AI agent asks a person a question and gets the answer
back. The sender posts a message to a channel address with the answers it accepts (two to eight choices, a written
reply, or both). The request can stay open until the person answers, the answer can be read later at a status
address, or it can arrive in a signed callback. AI agents get the same operations as four MCP tools.

```sh
curl -H "Actions: Deploy, Hold" -H "Default: Hold" -H "Wait: 10m" \
     -d "Deploy build 412 to production?" https://ask.example.com/h/YOUR_CHANNEL_TOKEN
```

```json
{"id":1042,"duplicate":false,"status_url":"https://ask.example.com/h/YOUR_CHANNEL_TOKEN/messages/1042",
 "ask":{"choices":["Deploy","Hold"],"reply":false,"default":"Hold","sensitive":false,
        "expires_at":"2026-12-10T09:00:00Z","status":"answered","answer":"Deploy",
        "answered_at":"2026-12-09T09:01:12Z","answered_via":"notification"},
 "answer":"Deploy","timed_out":false}
```

This repository holds:

- **[The specification, Ask 1.0](spec/ask-1.0.md)**: what a server and a sender do, in RFC 2119 words.
- **`askd`**, a reference server you can run yourself: one Go binary, one SQLite file, no other services.
- **`askconform`**, a conformance suite that checks any server from its channel address.

[anypush](https://anypush.app) runs this protocol in production, with a phone app that shows the question as a
notification with its choices as buttons. `askd` is for running it yourself: on a laptop, in a test, or on a server
of your own, with a small web inbox as the place where questions are answered. How anypush takes an ask from a
script or an AI agent, with live examples: [anypush.app/ai-agent-approvals](https://anypush.app/ai-agent-approvals).

## Start in one minute

With Docker, from a clone of this repository:

```sh
docker build -t askd .
docker run -p 8080:8080 -v askd:/data askd
```

Or with Go 1.26 or later:

```sh
go install github.com/anypush/ask-protocol/cmd/askd@latest
askd serve
```

The first start makes a person and a channel and prints both, once:

```
First start. Keep these two; they are shown once.

  Your key, to sign in to the inbox at http://localhost:8080/inbox:
    ask_...

  The channel address, to send and ask:
    http://localhost:8080/h/...

  Try:  curl -H "Actions: Yes, No" -H "Wait: 2m" -d "Does it work?" http://localhost:8080/h/...
```

Run the `curl` line. It waits. Open <http://localhost:8080/inbox>, sign in with the key, press **Yes**, and the
`curl` returns the answer.

## Sending and asking

Everything a sender can do is in [the specification](spec/ask-1.0.md); the short version:

| Want | Send |
|---|---|
| A message | `curl -d "Backup done" $CHANNEL` |
| A title, a priority, a link | `-H "Title: Backups" -H "Priority: high" -H "Click: https://example.com/backups"` |
| A question with choices | `-H "Actions: Approve, Reject"` (2 to 8, each at most 32 characters) |
| A written answer | `-H "Reply: yes"` (with or without choices) |
| An answer when nobody answers | `-H "Default: Reject"`, applied when the ask expires or a held wait runs out |
| How long the question stays open | `-H "Expires: 2h"` (at most 7 days; 24 hours when absent) |
| To wait for the answer in the same request | `-H "Wait: 10m"` (at most 15 minutes) |
| Answered only in the app, never from a lock screen | `-H "Sensitive: yes"` |
| The answer posted to you, signed | `-H "Callback: https://example.com/answers"` |
| Safe retries | `-H "Idempotency-Key: deploy-412"` |

The same in JSON:

```sh
curl -H "Content-Type: application/json" $CHANNEL -d '{
  "message": "Deploy build 412 to production?",
  "ask": {"choices": ["Deploy", "Hold"], "default": "Hold", "wait": "10m"}
}'
```

Read the answer later at the `status_url`; add `?wait=60` to hold up to that many seconds for a change.

A held request answers `200` with spaces every ten seconds before the JSON, so proxies keep it open; every JSON
parser skips them. Behind your own proxy, turn off its response buffering and its read timeout for `/h/`, or keep
`Wait` under its timeout.

### The callback

A callback is a `POST` of the status JSON, signed the [Standard Webhooks](https://www.standardwebhooks.com/) way
with HMAC-SHA256 keyed by the channel token: the secret is `whsec_` followed by the base64 of the token. Appendix B
of the specification has the verification in Python, Go and JavaScript. Failed deliveries are retried after 10
seconds, 1 minute, 5 minutes, 30 minutes and 2 hours.

### MCP

`askd` serves the four MCP tools (`notify`, `ask`, `get_answer`, `cancel_ask`) at `/mcp` over streamable HTTP. The
bearer token is the channel's token, so an agent's questions go to that channel:

```json
{"mcpServers": {"ask": {"type": "http", "url": "http://localhost:8080/mcp",
  "headers": {"Authorization": "Bearer YOUR_CHANNEL_TOKEN"}}}}
```

## Install

Each release at [github.com/anypush/ask-protocol/releases](https://github.com/anypush/ask-protocol/releases) has
`askd` and `askconform` for Linux, macOS, Windows and FreeBSD, with checksums and build provenance, and `askd` is an
image for amd64 and arm64:

```sh
docker run -p 8080:8080 -v askd:/data ghcr.io/anypush/askd
```

Or build from source: `go install github.com/anypush/ask-protocol/cmd/askd@latest`.

## Running askd

```
askd serve                     run the server
askd channel add NAME          make a channel and print its address
askd channel list              list the channels and their addresses
askd channel new-token NAME    replace a channel's token
askd channel delete NAME       delete a channel and its messages
askd person add NAME           add a person and print their key
askd person new-key NAME       replace a person's key
askd person list               list the people
askd version                   print the version
```

| Flag | Environment | Default | |
|---|---|---|---|
| `-db` | `ASKD_DB` | `askd.db` | the SQLite file |
| `-addr` | `ASKD_ADDR` | `:8080` | where to listen |
| `-base-url` | `ASKD_BASE_URL` | the address each request came to | the public address, such as `https://ask.example.com`, used in `status_url` and answer links |
| `-allow-local-callbacks` | | off | allow `http` callbacks and callbacks to private addresses; for testing on one machine only |
| `-beat` | | `10s` | how often a held request writes a space |
| `-rate` | | `60` | messages a channel may send a minute; `-1` for no limit |

Put it behind a TLS proxy before it leaves your machine: the channel token is in the address and the key signs
in. Messages are kept 30 days.

Every person sees every channel's messages: `askd` is for one person or a small team that shares its questions.
The first answer wins.

### The answer side

A person answers in one of three ways. Each takes the answer as JSON `{"answer": "Approve"}` or as plain text.

| Route | Who | `answered_via` |
|---|---|---|
| `/inbox` | the web inbox: sign in with the key, press a choice or write a reply | `app` |
| `POST /api/messages/{id}/answer` | a client with `Authorization: Bearer <key>` | `app` |
| `POST /answers/{capability}` | a notification's button: no sign-in, one message, never a sensitive ask | `notification` |

- `GET /api/messages?limit=50&before=<id>` lists the newest messages with `Authorization: Bearer <key>`. Each
  waiting ask that is not sensitive carries an `answer_url`, the capability address for that message and person.
  Reading the list marks its messages delivered.
- `GET /api/events` is a server-sent event stream. A `message` event carries a new message, with its id as the
  event id: reconnect with `Last-Event-ID` (or `?after=<id>`) to get what you missed. An `ask` event carries a
  message whose ask changed: answered, expired or cancelled.

`answered_by`, an optional field of the ask object, holds the name of the person who answered.

## Conformance

`askconform` sends real messages to a channel and checks what comes back: the three send forms, every validation
error, idempotency, the held request and its spaces, the default on a timeout, the status address and its wait,
expiry, answers and the first-answer rule, the callback's signature and its retry, and the MCP tools.

```sh
go install github.com/anypush/ask-protocol/cmd/askconform@latest

# The checks that need no person:
ASK_CHANNEL=https://ask.example.com/h/YOUR_CHANNEL_TOKEN askconform

# All of them, against askd on this machine:
askd serve -allow-local-callbacks &
ASK_CHANNEL=http://localhost:8080/h/YOUR_CHANNEL_TOKEN \
ASK_ANSWER_URL='http://localhost:8080/api/messages/{id}/answer' ASK_ANSWER_TOKEN=YOUR_KEY \
ASK_MCP_URL=http://localhost:8080/mcp ASK_MCP_TOKEN=YOUR_CHANNEL_TOKEN \
askconform -local-callbacks -callback-listen 127.0.0.1:8099 -callback-url http://127.0.0.1:8099
```

| Flag | |
|---|---|
| `-answer-url` (`ASK_ANSWER_URL`) | answer as a person: `POST {"answer": ...}` here, `{id}` replaced by the message id, with `Authorization: Bearer $ASK_ANSWER_TOKEN` |
| `-answer-cmd` | or: a shell command run with `ASK_ID` and `ASK_ANSWER` set, that prints the server's JSON response |
| `-callback-listen`, `-callback-url` | a local address for callbacks, and the public `https` address that reaches it (a tunnel, for a server elsewhere) |
| `-mcp-url` (`ASK_MCP_URL`), `ASK_MCP_TOKEN` | the MCP endpoint and its bearer token |
| `-local-callbacks` | the server allows local callbacks: skip the checks that it refuses them |
| `-expiry-budget` | how long to wait for an ask to expire on its own (default `150s`: a server may sweep once a minute) |
| `-only ask.,wait.` | run only the checks whose names start with these |
| `-json` | print the results as JSON |

Checks that need something not given are skipped and say what they need. The token never appears in the output.
`go test ./...` runs the whole suite against `askd` in-process.

## Licence

The specification is licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). The code is licensed
under the [MIT licence](LICENSE). Copyright (c) 2026 anypush.
