# The Telegram frontend records which answers reached Telegram, in a file of its own

When a run ends with an answer, the Telegram frontend sends the answer with `sendMessage`. If the process dies before that, or the laptop is offline, the answer is stored but the owner never sees it. Opening the conversation again does not show it either, because the run has ended and only an unfinished run goes on.

So the frontend keeps a record. After Telegram accepts the last message of an answer, the frontend writes down that this run's answer reached Telegram. When it starts, and when sending works again after a failure, it reads the conversation with `Harness.Read` and sends every answer that came after the recorded one.

Sending a message and writing the record can never be one commit, because Telegram stores one and Iona the other. The record therefore lives in a file of the frontend's own, `telegram.json` in Iona's directory, written to a temporary file and renamed into place. It also holds the current conversation's ID ([ADR-0010](0010-the-owner-has-one-conversation-that-never-resets-on-its-own.md)). The core does not change ([ADR-0001](0001-core-is-a-library.md)).

A send can fail in a way that leaves its outcome unknown, for example a timeout after Telegram received the request. The Bot API has no key that makes a repeated `sendMessage` safe. The frontend then sends the answer again, with a short note at its start that it may be a repeat. Each answer reaches the owner at least once.

Hermes Agent does the same. Its gateway keeps a "delivery ledger" around each send, sends a reply again after a restart, and marks a reply whose earlier send may have arrived with "♻️ Recovered reply — … may be a duplicate".

Telegram refuses some messages for good with a 400 error, such as a message of only spaces. Sending one again cannot work, and it would hold up every answer after it. The frontend sends a short note in its place and goes on, so such a message is the one exception to at least once.

Replies to commands, such as "New conversation." or "Nothing to stop.", are not answers and are not recorded. Each is queued after its command took effect, so a reply that a crash cuts off loses only the confirmation, and the owner can send the command again. A reply whose send fails is dropped, except when Telegram asked for a wait. Then it stays queued and is sent after the wait, because a 429 means Telegram did not take it.

The frontend sends one conversation's answers before it moves on to the next one. Two quick `/new` commands could therefore make it skip the conversation in between, so `/new` is refused until every answer of the current conversation reached Telegram. Only one process uses `telegram.json`. The frontend holds a flock on `telegram.json.lock` until its last send has finished, so a new process cannot start while an old one may still write the record.

## Considered Options

- **No record.** An answer whose send failed is lost, and the owner asks again. A laptop that drops its Wi-Fi would lose answers far more often than a crash would.
- **A record in the core.** `Conv` would store, for each frontend, which runs it has shown. It would need to know about frontends, no second frontend needs this today, and it would not make sending and recording one commit.
