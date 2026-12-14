# Ask 1.0: a question to a person, over one HTTP request

- **Version:** 1.0
- **Date:** 2026-12-09
- **Status:** stable. A change that would break a conforming sender or server gets a new major version.
- **Licence:** this document is licensed under [Creative Commons Attribution 4.0 International (CC BY
  4.0)](https://creativecommons.org/licenses/by/4.0/). Copyright (c) 2026 anypush.
- **Reference server and conformance suite:** <https://github.com/anypush/ask-protocol>

## Abstract

Ask is a small HTTP protocol for one job: a script, a service or an AI agent asks a person a question on their
phone and gets the answer back. The sender posts a message to a channel address with the answers it accepts (two
to eight choices, a written reply, or both). The request can stay open until the person answers, the answer can be
read later at a status address, or it can be delivered to the sender in a signed callback. The same operations are
offered to AI agents as four Model Context Protocol (MCP) tools.

The protocol is what anypush (<https://anypush.app>) runs in production. Any server may implement it; the
reference server in the repository above is one that you can run yourself.

## Contents

1. [Conventions](#1-conventions)
2. [Overview](#2-overview)
3. [The channel address](#3-the-channel-address)
4. [Sending a message](#4-sending-a-message)
5. [Asking a question](#5-asking-a-question)
6. [The response to a send](#6-the-response-to-a-send)
7. [Holding the request open for the answer](#7-holding-the-request-open-for-the-answer)
8. [The status address](#8-the-status-address)
9. [The ask object](#9-the-ask-object)
10. [Answering](#10-answering)
11. [Expiry](#11-expiry)
12. [Cancelling](#12-cancelling)
13. [The callback](#13-the-callback)
14. [Idempotency](#14-idempotency)
15. [Errors](#15-errors)
16. [The MCP binding](#16-the-mcp-binding)
17. [Security considerations](#17-security-considerations)
18. [Conformance](#18-conformance)
- [Appendix A: examples](#appendix-a-examples)
- [Appendix B: verifying a callback](#appendix-b-verifying-a-callback)

## 1. Conventions

The key words "MUST", "MUST NOT", "REQUIRED", "SHALL", "SHALL NOT", "SHOULD", "SHOULD NOT", "RECOMMENDED", "NOT
RECOMMENDED", "MAY", and "OPTIONAL" in this document are to be interpreted as described in BCP 14 (RFC 2119, RFC
8174) when, and only when, they appear in all capitals, as shown here.

A **character** is a Unicode code point. **Text** is valid UTF-8 with no NUL (U+0000). A **duration** is written as
section 5.5 says. Times in JSON are RFC 3339 timestamps in UTC. JSON field names are case-sensitive; HTTP header
names are not.

`{token}`, `{id}` and the like in a path stand for values. In examples, `YOUR_CHANNEL_TOKEN` stands for a real
token, which is a secret (section 3).

## 2. Overview

Four parties take part:

- The **sender**: a script, a service or an agent that sends messages and asks questions.
- The **server**: what keeps channels, takes messages, delivers them to the person's devices and keeps the answers.
- The **person**: who receives the messages and answers the questions.
- The **person's client**: the app (or web page) where the person reads messages and answers. How a server reaches
  it (push notifications, a web inbox, a stream) is the server's choice and outside this document, except where
  section 10 sets rules for answers.

A **channel** is one stream of messages from senders to a person, reached at one **channel address**. A **message**
is text, with an optional title, priority and link. An **ask** is a message that asks something: it carries the
answers the sender accepts and, once answered, the answer.

An ask's life:

```
                send                    person answers
  sender ─────────────▶ waiting ─────────────────────────▶ answered
                           │
                           ├── expires (with or without a default) ──▶ expired
                           │
                           └── sender cancels ──────────────────────▶ cancelled
```

The sender learns the outcome in one of three ways, which it may combine:

1. it holds its send open until the outcome (`Wait`, section 7);
2. it reads the message's status address, optionally holding that open (section 8);
3. it names a callback address that receives the outcome in a signed POST (section 13).

## 3. The channel address

A channel address is an absolute `https` URL whose last path segment is the channel's **token**, for example
`https://anypush.app/h/YOUR_CHANNEL_TOKEN`.

- The token is a capability: whoever holds the address can send to the channel and read the status of its messages.
  A server MUST generate tokens with at least 120 bits of randomness from a cryptographically secure source.
- A token SHOULD be lowercase base32 (`[a-z2-7]`), 24 to 52 characters, so that it survives being copied, typed and
  put into a URL or a mail address unchanged.
- The token is also the key that signs the channel's callbacks (section 13).
- A server MAY let the person replace a channel's token. The old address then stops working, and callbacks are
  signed with the new token from then on.

A request to an address whose token names no channel is answered `404` with the code `app_channel_unknown`.

A sender SHOULD keep the address in configuration or an environment variable, not in code, and SHOULD NOT log it.

## 4. Sending a message

A sender sends a message with `POST {channel address}`. The body is one of three forms, chosen by its
`Content-Type`.

### 4.1 JSON

`Content-Type: application/json`, with an object:

| Field | Type | Meaning |
|---|---|---|
| `message` | string | REQUIRED. The text. |
| `title` | string | A short title shown above the text. |
| `priority` | string | `low`, `normal` or `high`; `normal` when absent. |
| `url` | string | An `http` or `https` address the message opens when tapped. `click` is accepted as another name for it. |
| `actions` | array | A list of strings: the choices of an ask (section 5.1). |
| `ask` | object | The rest of an ask (section 5). |

Unknown fields MUST be ignored. A body that is not valid JSON is answered `422` with `app_message_invalid`.

### 4.2 Form

`Content-Type: multipart/form-data`, with the fields `message` (REQUIRED), `title`, `priority`, `url` (or `click`),
and the ask fields as text: `actions`, `reply`, `default`, `wait`, `expires`, `sensitive`, `callback`, read as the
headers of section 5 are. A form without a non-empty `message` field is answered `422` with `app_message_invalid`.

### 4.3 Plain text

Any other body is the message's text, as it is. The other fields come from headers:

| Header | Meaning |
|---|---|
| `X-Title` or `Title` | The title. |
| `X-Priority` or `Priority` | The priority. A `Priority` header whose value is not a priority the server reads is ignored, because HTTP clients send `Priority` for their own purposes (RFC 9218). |
| `X-Url`, `X-Click` or `Click` | The link. |

### 4.4 Limits

| What | Limit |
|---|---|
| The whole body | 64 KiB; a larger body is answered `413` with `app_message_too_large`. |
| `message` | Required after trimming white space; at most 4096 characters. |
| `title` | At most 256 characters. |
| `url` | An absolute `http` or `https` address, at most 2048 bytes. |
| `priority` | `low`, `normal` or `high`. |
| `Idempotency-Key` | At most 128 bytes (section 14). |

`message`, `title` and `url` MUST be text, and are trimmed of leading and trailing white space. A value outside these
limits is answered `422` with `app_message_invalid`.

A server MAY read other words for the three priorities (for example `min` and `max`, or the numbers 1 to 5 where 1
and 2 are low, 3 normal and 4 and 5 high), so that tools written for other push services can send to it. A sender
that wants to be understood everywhere sends the three words.

A server MAY keep a channel below a priority the person chose; the response then carries `"priority_lowered": true`.

### 4.5 Rate limits

A server SHOULD limit how fast one channel may send. anypush allows 60 messages a minute per channel. A send over a
limit is answered `429` with a `Retry-After` header in seconds (section 15).

## 5. Asking a question

A message becomes an ask when it carries **choices**, a **reply**, or both. The ask fields can be given as headers,
in any of the three body forms, with or without the `X-` prefix (`Actions` or `X-Actions`):

| Header | JSON | Form | Meaning |
|---|---|---|---|
| `Actions` | `actions` (array of strings) or `ask.choices` | `actions` | The choices (5.1). |
| `Reply` | `ask.reply` (boolean) | `reply` | Whether the person may write an answer (5.2). |
| `Default` | `ask.default` | `default` | The answer when nobody answers in time (5.3). |
| `Wait` | `ask.wait` | `wait` | How long the send itself waits for the answer (section 7). |
| `Expires` | `ask.expires` | `expires` | How long the question stays open (section 11). |
| `Sensitive` | `ask.sensitive` (boolean) | `sensitive` | Answered only in the person's client, signed in (5.4). |
| `Callback` | `ask.callback` | `callback` | An `https` address told the outcome (section 13). |

A sender SHOULD give each field once. A JSON or form body and headers MAY be combined (an `Actions` header on a JSON
body, for example); a server combines choices from both and, for the other fields, uses the body's value where both
give one.

### 5.1 Choices

As a header or form field, `Actions` is a list separated by commas, semicolons or line breaks:
`Actions: Deploy, Hold`. In JSON it is an array of strings, in `actions` or `ask.choices`.

- Each choice is trimmed; empty ones are skipped.
- There MUST be at least 2 and at most 8 choices.
- Each choice MUST be text of at most 32 characters.
- No two choices may be equal when compared without regard to case (`Yes` and `yes` are the same choice).

A server MAY recognise another tool's action-button grammar in `Actions` (for example a list of link buttons with
URLs) and read it as that grammar instead; such a value is not a list of choices. A list of plain words, such as
`view, edit, delete`, is always choices. In JSON, an `actions` array of objects rather than strings is likewise not
choices.

### 5.2 Reply

`Reply` is a yes/no word (5.6). When yes, the person may write an answer of at most 1000 characters. An ask MAY have
both choices and a reply: the person taps a choice or writes something else.

### 5.3 Default

`Default` MUST be one of the choices, compared without regard to case; it is kept as the sender spelled the
choice, so `Actions: Deploy, Hold` with `Default: hold` has the default `Hold`. A default is the answer when the
question expires (section 11) or when a send's `Wait` runs out (section 7). A written reply cannot be a default.

### 5.4 Sensitive

`Sensitive` is a yes/no word (5.6). A sensitive ask is answered only in the person's client with the person signed
in; never from a notification's button or reply field, nor with an answer capability (section 10.3). Use it when a
wrong tap would be costly: paying, deleting, deploying to production.

### 5.5 Durations

`Wait` and `Expires` are durations:

- a bare non-negative integer is seconds: `90`;
- an integer followed by `s`, `m`, `h` or `d` is seconds, minutes, hours or days: `90s`, `10m`, `1h`, `2d`.

A server MAY accept more (combined units such as `1h30m`, fractions). A duration is at most 16 characters and is
truncated to whole seconds. In JSON a duration is a string as above, or a number of seconds.

### 5.6 Yes/no words

A yes/no header or form field is read without regard to case and surrounding white space:

- no: empty, `0`, `no`, `false`, `off`;
- yes: `1`, `yes`, `true`, `on`, `text`.

Any other value is answered `422` with `app_message_invalid`. In JSON, `reply` and `sensitive` are booleans.

### 5.7 Fields that need an ask

`Default`, `Wait`, `Sensitive` and `Callback` mean something only for an ask. A message that gives any of them
non-empty without choices or a reply is answered `422` with `app_message_invalid`, so a sender learns at once that
its question was not asked. `Expires` without choices or a reply is ignored.

### 5.8 Limits and errors

| Field | Limit | When broken |
|---|---|---|
| choices | 2 to 8, each 1 to 32 characters of text, distinct without regard to case | `422` |
| reply | a written answer is at most 1000 characters | refused when answered (section 10) |
| `Default` | one of the choices | `422` |
| `Wait` | at most 15 minutes | `422` |
| `Expires` | at most 7 days; 24 hours when absent or zero; never shorter than `Wait` | `422` |
| `Callback` | section 13.1 | `422` |

When `Wait` is longer than `Expires`, the question stays open for `Wait`: `Expires` is raised to it.

Every error here is answered `422` with the code `app_message_invalid` and a `message` that names the field, for
example `The default is one of the choices.` or `The wait is at most 15 minutes.`

## 6. The response to a send

A message that was kept is answered `202 Accepted` with a JSON object (unless the send waits, section 7):

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | The message's id: a positive integer that identifies the message on its channel. |
| `duplicate` | boolean | `true` when this send repeated an earlier one's `Idempotency-Key` (section 14); the fields then describe the earlier message. |
| `status_url` | string | The message's status address (section 8). |
| `priority_lowered` | boolean | Present and `true` when the server sent the message at a lower priority than asked (4.4). |
| `ask` | object | For an ask: the ask object (section 9). Absent for a message that asks nothing. |

`202` means the server has the message and is delivering it; whether a device has it is read at `status_url`.

Example:

```json
{
  "id": 1042,
  "duplicate": false,
  "status_url": "https://anypush.app/h/YOUR_CHANNEL_TOKEN/messages/1042",
  "ask": {
    "choices": ["Deploy", "Hold"],
    "reply": false,
    "default": "Hold",
    "sensitive": false,
    "expires_at": "2026-12-10T09:30:00Z",
    "status": "waiting",
    "answer": null,
    "answered_at": null,
    "answered_via": null
  }
}
```

## 7. Holding the request open for the answer

With `Wait` (at most 15 minutes) the server holds the send open until the first of:

- the ask stops waiting (answered, expired or cancelled);
- the `Wait` runs out;
- the server cannot hold the call any longer (it is shutting down, or holds as many calls as it allows).

### 7.1 Keeping the connection alive

Proxies close a connection that carries no bytes for 30 to 60 seconds. A server that holds a call SHOULD write one
space (U+0020) every 10 seconds. The first space commits the response: from then on the status is `200 OK`, the
headers are `Content-Type: application/json`, `Cache-Control: no-store` and `X-Accel-Buffering: no`, and the
outcome comes after the spaces as one JSON object. JSON parsers skip the leading spaces; a sender MUST NOT treat
them as an error.

A call that ends before the first space is answered with its own status, as below.

### 7.2 The outcome

The outcome is a JSON object with the fields of section 6 plus:

| Field | Type | Meaning |
|---|---|---|
| `answer` | string or null | The answer, when there is one. |
| `timed_out` | boolean | `true` when the `Wait` ran out, or the ask had expired, before a person answered. |
| `pending` | boolean | Present and `true` when the server could not hold the call (7.3). |

It is answered `200 OK`, except a pending outcome that nothing was written for, which is `202 Accepted`.

1. **Answered**: `answer` is the answer, `timed_out` is `false`, `ask.status` is `answered`.
2. **The wait ran out, with a default**: the server closes the ask with its default at that moment, exactly as if it
   had expired (section 11), so the sender and the person read the same answer. `answer` is the default,
   `timed_out` is `true`, `ask.status` is `expired`, `ask.answered_via` is `default`.
3. **The wait ran out, without a default**: `answer` is `null`, `timed_out` is `true`, and the ask stays `waiting`
   until it is answered or expires. The sender reads the answer later at `status_url`.
4. **Expired** during the wait: `timed_out` is `true` and `answer` is the default or `null`.
5. **Cancelled** during the wait: `answer` is `null`, `timed_out` is `false`, `ask.status` is `cancelled`.

If a person answers in the same moment the wait runs out, the answer wins: a server MUST NOT close with the default
an ask that was answered first.

A sender SHOULD treat `"answer": null` as "no".

### 7.3 Pending

A server MAY limit how many calls it holds (anypush holds at most 10 per channel). A send over the limit, or one
held while the server shuts down, is answered at once with the outcome `"answer": null, "pending": true` and the ask
as it is; the sender reads the answer at `status_url`. A server MUST NOT refuse the message because it cannot hold
the call.

### 7.4 After the first space

If the server fails after it committed `200`, it writes an error object (section 15) in place of the outcome. A
sender tells them apart by the `code` field, which an outcome never has.

If the sender's connection drops, the ask stays as it is. The sender can read it at `status_url`, or repeat the send
with the same `Idempotency-Key` to wait on the same ask again (section 14).

## 8. The status address

`GET {status_url}` reads a message. The status address SHOULD be `{channel address}/messages/{id}`. It is answered
`200` with:

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | The message's id. |
| `created_at` | string | When the server took the message. |
| `delivered` | boolean | Whether the message reached at least one of the person's devices. |
| `delivered_at` | string or null | When it first did. |
| `ask` | object | For an ask: the ask object (section 9). Absent otherwise. |

A message that is not on this channel, or that the server no longer keeps, is answered `404` with
`app_message_unknown`.

### 8.1 Waiting at the status address

`GET {status_url}?wait={seconds}` holds the call, as section 7.1 describes, until the ask stops waiting or the
seconds run out, then answers the status. `wait` is a whole number from 0 to 900; any other value is answered `422`
with the code `app_message_wait`. On a message that asks nothing, `wait` is ignored.

Unlike a send's `Wait`, a status wait that runs out does not apply the default: it reports the ask as it is.

## 9. The ask object

| Field | Type | Meaning |
|---|---|---|
| `choices` | array of strings | The choices, as the sender spelled them; empty for a reply-only ask. |
| `reply` | boolean | Whether a written answer is allowed. |
| `default` | string or null | The default, or `null`. |
| `sensitive` | boolean | Whether the ask is sensitive. |
| `expires_at` | string | When the question closes. |
| `status` | string | `waiting`, `answered`, `expired` or `cancelled`. |
| `answer` | string or null | The answer: a choice as the sender spelled it, the person's written reply, or the default. |
| `answered_at` | string or null | When the ask stopped waiting: answered, expired or cancelled. |
| `answered_via` | string or null | How the answer came: `notification`, `app` or `default`. |
| `answered_by` | string or null | OPTIONAL. Who answered, on a channel that more than one person answers. |

The states:

| `status` | `answer` | `answered_at` | `answered_via` |
|---|---|---|---|
| `waiting` | `null` | `null` | `null` |
| `answered` | the answer | set | `notification` or `app` |
| `expired`, with a default | the default | set | `default` |
| `expired`, without a default | `null` | set | `null` |
| `cancelled` | `null` | set | `null` |

`answered_via` is `notification` for an answer given from the notification itself (a button or a reply field, with
an answer capability, section 10.3) and `app` for one given in the person's client while signed in.

`answered_by` names the person who answered in words the server chooses (a display name, for example). A server
whose channels reach one person MAY leave it out. A sender MUST accept an ask object without it, and MUST ignore
fields it does not know, which a later minor version may add.

`waiting`, `answered`, `expired` and `cancelled` are the only states. `answered`, `expired` and `cancelled` are final:
an ask never leaves them.

## 10. Answering

How the person's client fetches messages and sends answers is the server's own interface. Whatever it is, these
rules hold.

### 10.1 What is an answer

An answer is trimmed of surrounding white space, and MUST be non-empty text. It is accepted when:

- it equals one of the choices without regard to case, and is then recorded as the sender spelled that choice; or
- the ask allows a reply and the answer is at most 1000 characters, and is then recorded as written.

Anything else is refused with `app_answer_invalid`.

### 10.2 The first answer wins

An ask takes one answer. A server MUST record it atomically, so that of two answers in the same moment exactly one is
kept.

- An answer equal (without regard to case) to the one already recorded succeeds again and changes nothing, so a
  person who taps twice, or a client that retries, sees success.
- A different answer to an answered ask is refused with `app_ask_answered`.
- An answer to an expired ask, or one past its `expires_at`, is refused with `app_ask_expired`.
- An answer to a cancelled ask is refused with `app_ask_cancelled`.
- An answer to a message that asks nothing is refused with `app_ask_unknown`.

### 10.3 Answer capabilities

A server MAY put an **answer capability** in what it delivers to a device: a secret that lets the holder answer one
ask without signing in, so that a button on a locked phone's notification can answer.

- A capability MUST be bound to one ask, and SHOULD be bound to the device it was delivered to, so that the server
  knows which device answered and can stop honouring one device's capabilities.
- It MUST be unguessable: a message authentication code under a server secret, or at least 128 random bits.
- It MUST NOT answer a sensitive ask. A server MUST NOT deliver one for a sensitive ask, and MUST refuse a
  capability answer to a sensitive ask with `app_ask_sensitive`.
- It answers nothing once the ask stopped waiting.

### 10.4 What the person sees

A server SHOULD show the person the choices as buttons where the device allows (Android shows up to three on a
notification; an iPhone shows a fixed pair such as Yes and No, or Approve and Deny) and SHOULD open the question in the client when there are more, or when the ask allows a reply. A
sensitive ask SHOULD be shown in the client only, after the person unlocked the device and signed in.

## 11. Expiry

An ask that is still `waiting` at its `expires_at` expires:

- with a default, its `answer` becomes the default and `answered_via` becomes `default`;
- without one, `answer` and `answered_via` stay `null`;
- `status` becomes `expired` and `answered_at` the moment it expired.

A server MAY close expired asks in a periodic sweep; anypush sweeps once a minute. Between `expires_at` and the sweep,
reads MAY still show `waiting`, but no answer is accepted.

## 12. Cancelling

A sender that no longer needs the answer cancels the ask: `status` becomes `cancelled`, `answered_at` the moment,
and the person can no longer answer it. Only an ask that is `waiting` can be cancelled; cancelling an ask that is
already closed changes nothing and is reported as an error naming its state.

In this version, cancelling is part of the MCP binding (`cancel_ask`, section 16). Only the channel that sent an ask
can cancel it. A server MAY offer other ways to cancel.

## 13. The callback

A sender that can neither hold its send nor poll gives a `Callback` address. When the ask stops waiting (answered,
expired or cancelled) the server posts the message's status to it.

### 13.1 The address

The `Callback` MUST be an absolute `https` URL of at most 2000 characters, with a host, without a user name or
password, without a fragment, and without white space, quotation marks, angle brackets, backslashes, backticks,
braces, vertical bars or carets. A host given as an IP address MUST be a public one. Anything else is answered `422` with `app_message_invalid` when the message is sent.

### 13.2 The request

```
POST {callback}
Content-Type: application/json
webhook-id: ask_{message id}
webhook-timestamp: {Unix time of this attempt, in seconds}
webhook-signature: v1,{base64 of the HMAC-SHA256 signature}

{the message's status, exactly as GET status_url answers it}
```

The server SHOULD also identify itself with a `User-Agent`. The body is the object of section 8, with the ask in its
final state.

### 13.3 The signature

The signature follows Standard Webhooks (<https://www.standardwebhooks.com>):

```
signed  = webhook-id + "." + webhook-timestamp + "." + body
key     = the channel token, as its ASCII bytes
webhook-signature = "v1," + base64(HMAC-SHA256(key, signed))
```

The key is the one secret the sender already holds; no other key is set up. A Standard Webhooks library takes it as
the secret `whsec_` followed by the base64 of the token. A receiver:

1. reads `webhook-id`, `webhook-timestamp`, `webhook-signature` and the raw body bytes;
2. MUST refuse a timestamp more than 5 minutes from its own clock;
3. computes the signature over the raw body, and MUST compare it in constant time with each space-separated `v1,`
   entry of `webhook-signature`;
4. SHOULD drop a `webhook-id` it has already handled: every attempt for one ask carries the same id.

Appendix B has code.

### 13.4 Delivery

- An attempt succeeds when the receiver answers `2xx` within 10 seconds. Any other answer, a redirect included, or no
  answer, fails it. A server MUST NOT follow redirects.
- After a failed attempt the server retries after 10 seconds, 1 minute, 5 minutes, 30 minutes and 2 hours: six
  attempts in all, then it gives up.
- The server reads at most 4 KiB of the receiver's body and discards it.
- A server MUST resolve the callback's host when it connects and MUST refuse to connect to an address that is not
  public (loopback, private, link-local and the like), so that a sender cannot reach the server's own network
  through a name that resolves inside it.
- After the person replaced the channel's token, callbacks are signed with the current token.

The callback is made at least once, not exactly once: the receiver deduplicates by `webhook-id`.

## 14. Idempotency

A sender that retries SHOULD send an `Idempotency-Key` header (at most 128 bytes) unique to the message. A server
MUST keep each key per channel for at least 24 hours. A send that repeats a kept key creates nothing: it is
answered with the first message's `id`, `status_url` and ask, and `"duplicate": true`. The server does not compare
the bodies.

A repeated send with `Wait` waits on the first message's ask, so a sender whose held call dropped repeats the same
request and receives the same outcome.

## 15. Errors

An error is answered with an HTTP status and a JSON object:

```json
{"code": "app_message_invalid", "kind": "validation", "message": "The default is one of the choices.", "retryable": false}
```

| Field | Meaning |
|---|---|
| `code` | What went wrong, from the table below. Stable; a sender branches on it. |
| `kind` | The class: `validation`, `not_found`, `conflict`, `forbidden`, `rate_limited`, `unavailable`, `internal`. |
| `message` | One sentence for a person; it may change. |
| `retryable` | Whether the same request may succeed later. |
| `retry_after_seconds` | For `rate_limited`: as the `Retry-After` header. |

| Status | Code | When |
|---|---|---|
| 404 | `app_channel_unknown` | No channel at this address. |
| 404 | `app_message_unknown` | No such message on this channel. |
| 413 | `app_message_too_large` | The body is over 64 KiB. |
| 422 | `app_message_invalid` | A field is wrong (sections 4 and 5); `message` names it. |
| 422 | `app_message_wait` | A status `wait` that is not 0 to 900. |
| 429 | `app_channel_rate_limited` | Too many messages for this channel; `Retry-After` says when to try again. |
| 429 | `app_channel_daily_limit` | The channel sent as many messages today as its person allows. |
| 503 | (varies) | The server is briefly unavailable; retry with backoff. |

Answer-side codes (section 10), for the person's client: `app_answer_invalid` (422), `app_ask_answered` (409),
`app_ask_expired` (409), `app_ask_cancelled` (409), `app_ask_unknown` (404), `app_ask_sensitive` (403).

A sender MUST NOT retry a `4xx` other than `429` unchanged.

## 16. The MCP binding

A server MAY offer the protocol to AI agents as a remote MCP server (<https://modelcontextprotocol.io>) over
Streamable HTTP. How an agent authenticates is the server's choice (anypush uses OAuth, with the person approving
the agent in the app; the reference server takes the channel token as a bearer token). Whatever it is, it MUST
identify one channel, and every tool acts as that channel.

There are four tools. Each returns its result as `structuredContent` and as the same object in a JSON text content
block. A failure the agent can act on (a wrong argument, a closed ask) is a tool result with `isError: true` and one
sentence of text, not a protocol error. Unknown arguments are refused.

### 16.1 `notify`

Sends a message.

| Argument | Type | Meaning |
|---|---|---|
| `message` | string | REQUIRED. The text. |
| `title` | string | The title. |
| `priority` | string | `low`, `normal` or `high`. |
| `link` | string | The address the message opens. |

Result: `{"id": 1042}`, with `"priority_lowered": true` when the server lowered the priority.

### 16.2 `ask`

Asks a question.

| Argument | Type | Meaning |
|---|---|---|
| `question` | string | REQUIRED. The text. |
| `title` | string | The title. |
| `choices` | array of strings | 2 to 8 choices, each at most 32 characters. |
| `reply` | boolean | Whether a written answer is allowed. |
| `default` | string | One of the choices. |
| `expires` | string | A duration, at most 7 days; 24 hours when absent. |
| `sensitive` | boolean | Whether the ask is sensitive. |
| `wait_seconds` | integer | 0 to 50: how long the call waits for the answer. |

An `ask` without `choices` or `reply: true` is an error that points the agent to `notify`.

Result: `{"id": 1043, "status": "waiting", "answer": null, "timed_out": false}`. When `wait_seconds` runs out with
a default, the ask is closed with it as in section 7.2: `"status": "expired", "answer": "<default>", "timed_out":
true`. MCP clients commonly end a tool call after about a minute, which is why the wait is at most 50 seconds; an
agent that needs longer calls `get_answer` again.

### 16.3 `get_answer`

Reads an ask the same channel sent.

| Argument | Type | Meaning |
|---|---|---|
| `id` | integer | REQUIRED. The id `ask` returned. |
| `wait_seconds` | integer | 0 to 50: how long to wait for the answer while the ask is waiting. |

Result: `{"id", "status", "answer", "answered_via", "answered_at"}`. A wait that runs out reports the ask as it is,
without applying the default (as section 8.1). An id this channel did not ask is an error.

### 16.4 `cancel_ask`

Cancels a waiting ask the same channel sent (section 12).

| Argument | Type | Meaning |
|---|---|---|
| `id` | integer | REQUIRED. The id `ask` returned. |

Result: `{"id": 1043, "status": "cancelled"}`. An ask that was answered is an error that says so and points to
`get_answer`; one that expired or was cancelled is an error that names its state.

### 16.5 How the tools map to HTTP

| Tool | HTTP |
|---|---|
| `notify` | `POST {channel address}` without ask fields |
| `ask` | `POST {channel address}` with the ask fields; `wait_seconds` as `Wait` |
| `get_answer` | `GET {status_url}?wait={wait_seconds}` |
| `cancel_ask` | (MCP only in this version) |

An ask sent with `ask` is an ordinary ask: it has a status, expires, and is answered as any other.

Tool annotations: `get_answer` is read-only and idempotent; the others are neither. None is destructive, and none
reaches outside the server (`openWorldHint: false`).

## 17. Security considerations

**The channel address is a credential.** Anyone who has it can send to the person and read the status and answers of
the channel's messages. Servers MUST NOT put tokens in logs or analytics; senders SHOULD keep them out of code and
logs. A leaked address is fixed by replacing the token (section 3).

**An answer is a decision someone else acts on.** The protocol makes sure a sender learns one answer, from the
person, once:

- the first answer wins, and a server records it atomically (10.2);
- an answer capability answers one ask only, is unguessable, and is never issued for a sensitive ask (10.3);
- a sensitive ask is answered only in the person's client, signed in, so a stolen or borrowed phone's lock screen
  cannot approve it;
- a default is applied only by expiry or by the sender's own `Wait` running out, never by a delivery failure, and the
  outcome says `answered_via: default`, so a sender can tell a person's "yes" from a timer's.

A sender SHOULD choose the safe answer as the default (`Hold`, not `Deploy`) and SHOULD treat no answer as no.

**Senders cannot reach inside the server's network.** A callback is `https` only, its address is checked when given
and again when connected, and redirects are not followed (13.4).

**Callbacks are authenticated.** A receiver MUST verify the signature and the timestamp before acting on a callback,
and deduplicate by `webhook-id` (13.3). Because the key is the channel token, anyone who can verify a callback can
also send to the channel: a receiver keeps the token as secret as the sender does.

**Holding calls costs the server.** A server SHOULD bound held calls per channel and in total, and answer `pending`
past the bound (7.3), and SHOULD rate-limit sends (4.5).

**Message text is untrusted.** The person's client MUST show message text, titles and choices as text, never as
markup, and SHOULD show a link's address before opening it.

**Agents.** An agent that can ask can also pressure: a server SHOULD let the person limit an agent's channel (how
many messages a day, the highest priority, quiet hours) and disconnect it at once.

## 18. Conformance

A **conforming server** implements sections 3 to 15. It MAY implement section 16; if it does, it implements all
four tools. A **conforming sender** sends only what sections 4 and 5 allow, and handles every response of sections
6 to 8 and 15, including a held `200` whose body begins with spaces.

The conformance suite in the repository named at the top runs against any server: it needs a channel address, and
for the checks that need a person, a command that answers an ask. Its README says how to run it.

## Appendix A: examples

Ask and wait up to ten minutes, with a safe default:

```sh
curl -H "Actions: Deploy, Hold" -H "Default: Hold" -H "Wait: 10m" \
     -d "Deploy build 412 to production?" \
     https://anypush.app/h/YOUR_CHANNEL_TOKEN
```

```json
{"id":1042,"duplicate":false,"status_url":"https://anypush.app/h/YOUR_CHANNEL_TOKEN/messages/1042","ask":{"choices":["Deploy","Hold"],"reply":false,"default":"Hold","sensitive":false,"expires_at":"2026-12-10T09:30:00Z","status":"answered","answer":"Deploy","answered_at":"2026-12-09T09:31:12Z","answered_via":"notification"},"answer":"Deploy","timed_out":false}
```

The same as JSON, asking for a written reply as well, answered later at the status address:

```sh
curl -H "Content-Type: application/json" -H "Idempotency-Key: deploy-412" \
     -d '{"message":"Deploy build 412 to production?","actions":["Deploy","Hold"],"ask":{"reply":true,"expires":"2h"}}' \
     https://anypush.app/h/YOUR_CHANNEL_TOKEN
curl "https://anypush.app/h/YOUR_CHANNEL_TOKEN/messages/1042?wait=300"
```

A shell script that acts only on a yes:

```sh
answer=$(curl -fsS -m 960 -H "Actions: Yes, No" -H "Default: No" -H "Wait: 15m" \
  -d "Restart the database now?" "$CHANNEL" | jq -r .answer)
[ "$answer" = "Yes" ] && systemctl restart postgresql
```

## Appendix B: verifying a callback

Python:

```python
import base64, hashlib, hmac, time

def verify(token: str, headers: dict, body: bytes) -> bool:
    msg_id, ts = headers["webhook-id"], headers["webhook-timestamp"]
    if abs(time.time() - int(ts)) > 300:
        return False
    signed = f"{msg_id}.{ts}.".encode() + body
    want = base64.b64encode(hmac.new(token.encode(), signed, hashlib.sha256).digest()).decode()
    return any(
        part.startswith("v1,") and hmac.compare_digest(part[3:], want)
        for part in headers["webhook-signature"].split()
    )
```

Go:

```go
func verify(token string, h http.Header, body []byte) bool {
	id, ts := h.Get("webhook-id"), h.Get("webhook-timestamp")
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || math.Abs(float64(time.Now().Unix()-sec)) > 300 {
		return false
	}
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte(id + "." + ts + "."))
	m.Write(body)
	want := base64.StdEncoding.EncodeToString(m.Sum(nil))
	for _, part := range strings.Fields(h.Get("webhook-signature")) {
		if sig, ok := strings.CutPrefix(part, "v1,"); ok && hmac.Equal([]byte(sig), []byte(want)) {
			return true
		}
	}
	return false
}
```

With a Standard Webhooks library (Node shown):

```js
import { Webhook } from "standardwebhooks";
const wh = new Webhook("whsec_" + Buffer.from(token).toString("base64"));
const status = wh.verify(rawBody, headers); // throws when the signature or timestamp is wrong
```
