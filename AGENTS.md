# iona

Iona is a personal companion for one owner, reached first through a Telegram bot. Its core is a durable agent harness written in Go. It stores conversations, model turns and tool calls before it shows anything, so a process that dies mid-turn picks up where it stopped. The core is inspired by [pi durable](https://github.com/earendil-works/pi/tree/main/packages/durable) but is its own design, not a port. Read [ADR-0008](docs/adr/0008-a-personal-companion-its-owner-runs-reached-through-telegram.md) before a product or feature decision.

Before a core decision, read the matching ADR in [docs/adr/](docs/adr/), then how pi durable does it and why (its README and design documents), then let the author decide. pi durable is marked experimental, so take its reasons, not its current API. Name domain concepts with the terms in [GLOSSARY.md](GLOSSARY.md).

When pi durable does not cover a case, or to see how a mature harness handles an edge case, read how [Codex](https://github.com/openai/codex) (Rust, in `codex-rs/`) and [oh-my-pi](https://github.com/can1357/oh-my-pi) do it. Both are coding agents and Iona is a personal companion, so take their reasons, not their design.
