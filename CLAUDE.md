# Iona

Iona is a durable agent harness written in Go: conversations, model turns and tool calls are stored before anything is shown, so a process that dies mid-turn picks up where it stopped. It is inspired by [pi durable](https://github.com/earendil-works/pi/tree/main/packages/durable) but is its own design, not a port. Models are reached through the user's ChatGPT subscription via "Sign in with ChatGPT".

It is a learning and portfolio project: every design decision should be one its author can explain. Recorded decisions live in `docs/adr/`.

pi durable is the main reference. Before a core decision, look at how pi durable does it and why (its README and design documents), then let the author decide. Each ADR says what pi does and whether Iona does the same. pi durable is marked experimental, so take its reasons, not its current API.
