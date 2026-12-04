# The core is a library; the CLI is a thin frontend

Auth, the model client and the durable harness are packages that know nothing about how they are driven. The CLI (`cmd/durable-agent`) only parses arguments, calls them and prints results. Dependencies point inward: frontends import the core, never the reverse. This keeps the door open for other frontends (a chat bot, an HTTP server) without touching the core, the same split pi uses between `durable` and its TUI.
