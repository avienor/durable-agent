# The app and Iona talk over one WebSocket, in frames of Iona's own

The Android app and the Iona process ([ADR-0017](0017-one-iona-process-serves-the-app-and-the-phone-reaches-it-over-a-private-network.md)) talk over one WebSocket. Each frame is one JSON object of one of three kinds. A request carries an `id`, a method and its parameters. A response carries the `id` of its request and a result or an error. An event carries what a run reported. The app sends a message, aborts a run and starts a new conversation with requests. Iona sends the conversation's events after it commits what they report.

Every run frame carries the input key of each message in the run, so the app ties a run to the messages it sent, whether a message's response or its run frame arrives first. The app watches one connection, so it shows the owner one state, connected or not. Iona will later talk by voice, and the phone will then stream audio to Iona while Iona answers. A WebSocket carries both streams on one connection.

The phone loses its connection often, and Android stops apps in the background. A reconnecting app first gets the current view of the conversation, then live events. Iona does not send an earlier event again. The store holds what happened, and the events carry no number to replay from. pi durable does the same: "A client that joins late or reconnects starts from the current view; nothing is replayed" ([README](https://github.com/earendil-works/pi/blob/main/packages/durable/README.md#watching-a-conversation)). OpenClaw's Android app reaches its gateway over a WebSocket on a Tailscale network, and after a reconnect it reloads the history and the run in flight ([OpenClaw clients](https://docs.openclaw.ai/gateway/clients)).

## Considered options

- **HTTP POST for requests and Server-Sent Events for events.** Go's standard library serves both, a POST's response confirms a message, and `curl` can test it. The app has two connections to watch and two connection states to show. Audio from the phone has no stream to travel on.
- **JSON-RPC 2.0 over a WebSocket.** Codex's app server uses it ([app-server](https://learn.chatgpt.com/docs/app-server)). Its frames would be almost the same as Iona's. JSON-RPC adds batches and a version field that the app must handle and Iona never uses.

## Consequences

- Go's standard library has no WebSocket server, so Iona takes on a WebSocket library.
- A delta that commits while Iona builds the view reaches Iona after the view. Each text event carries its place in its run, and the view holds how far each answer had got, so Iona sends the app no delta twice.
- A conversation never resets ([ADR-0010](0010-the-owner-has-one-conversation-that-never-resets-on-its-own.md)), so the view holds the newest 20 runs. How the app asks for older runs is still open.
- The app sends a message again with the same input key until a response confirms it ([ADR-0009](0009-an-input-sent-again-with-the-same-key-is-stored-once.md)). It starts a new conversation only after Iona has confirmed every message it sent.
- An abort stops whichever run goes on ([ADR-0007](0007-the-core-stays-open-in-its-hosts-process.md)), so an abort sent again after a reconnect could stop a run the owner started since. The app sends an abort once, and the owner stops the run again if it still goes on.
- The app does not get a tool's output as the tool writes it. A call shows when it starts, and again with its result.
- The frames' fields are in `internal/appserver/wire.go`. How the app proves it belongs to the owner, and how an answer reaches the phone while the app is closed, are still open.
