# The model client speaks durable-agent's own message types

The model client takes and returns durable-agent's own types: messages with a role (user or assistant) and content parts (text now, thinking and tool calls later). Responses API JSON never leaves the client. Provider data that must go back to OpenAI unchanged, such as encrypted reasoning or message IDs, travels in an opaque field on the part it belongs to. pi does the same with `textSignature` and `thinkingSignature`.

OpenAI is durable-agent's only provider, so storing its items as they are would mean less code today. We chose our own types anyway because the durable harness stores messages, and stored data outlives the code that wrote it. If OpenAI's item format became the storage format, a change on their side or a second provider would mean migrating every stored conversation. With our own types, the client is the only place that knows OpenAI's format.

## Considered Options

- **Responses API items as the model.** Less code, and history goes back to OpenAI without translation. Rejected because it ties stored conversations and every package that reads them to one provider's format, against the inward dependencies of [ADR-0001](0001-core-is-a-library.md).
- **Own types without an opaque field.** Simplest, but it drops reasoning and other data OpenAI needs back on the next request, because `store: false` means OpenAI keeps nothing between requests.
