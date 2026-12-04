# An input sent again with the same key is stored once

A frontend can give an input a key. A conversation stores an input with a given key once. A second `Send` with that key stores nothing and returns the ID of the input already stored.

A frontend that gets messages from another program needs this. That program sends a message again when it did not learn that durable-agent stored it, for example because durable-agent crashed or the connection dropped before durable-agent confirmed it. The frontend sends it with the same key, `Send` finds the stored input, and the frontend can confirm it. Without the key, the user's message would reach the model twice.

pi durable does the same. Its `submit` takes an optional `requestId`, "deduplicates within one conversation before any write", and returns the existing submission for a repeated one. durable-agent copies the scope and the answer. The key is a field of `Input`, the value `Send` takes, so a frontend that needs no key leaves it empty.

This covers messages that reach durable-agent. An answer that is stored but never reaches the user is a separate decision.

## Considered Options

- **The frontend writes the last message it handled to a file of its own.** The core does not change. A crash between `Send` and that write still stores the message twice, because the two writes are not one commit.
- **Confirm the message to its sender first, then `Send`.** A crash in between loses the message, and the user has to write it again.
- **A unique index over the key.** An input reaches its conversation through its run, so an index on `inputs` cannot be unique per conversation. `accept` looks the key up in the commit that stores the input instead. SQLite runs one write transaction at a time, so no other commit can store the same key in between.

## Consequences

- Schema version 4 adds `inputs.key`, with an index over the inputs that have one.
- A repeated `Send` with a different text returns the stored input. The key names the input, and the second text is ignored.
- A repeated `Send` reports no event, because nothing changed.
