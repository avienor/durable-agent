# durable-agent

durable-agent is a Go library, a durable agent harness built on the design of [pi durable](https://github.com/earendil-works/pi/tree/main/packages/durable). It stores conversations, model turns and tool calls before it shows anything, so a process that dies mid-turn picks up where it stopped. The CLI in `cmd/durable-agent` is an example frontend.

Before a design decision, read the matching ADR in [docs/adr/](docs/adr/), then how a reference does it and why, then let the author decide. For storage, recovery and inputs, read pi durable (its README and design documents). For the agent loop, model clients and tools, read [Codex](https://github.com/openai/codex) (Rust, in `codex-rs/`) and [oh-my-pi](https://github.com/can1357/oh-my-pi). Take their reasons, not their API. pi durable is marked experimental. Name domain concepts with the terms in [GLOSSARY.md](GLOSSARY.md).
