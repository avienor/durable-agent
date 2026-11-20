# iona

iona is a durable agent harness written in Go: conversations, model turns and tool calls are stored before anything is shown, so a process that dies mid-turn picks up where it stopped. It is inspired by [pi durable](https://github.com/earendil-works/pi/tree/main/packages/durable) but is its own design, not a port.

Before a core decision, read the matching ADR in [docs/adr/](docs/adr/), then how pi durable does it and why (its README and design documents), then let the author decide. pi durable is marked experimental, so take its reasons, not its current API. Name domain concepts with the terms in [GLOSSARY.md](GLOSSARY.md).
