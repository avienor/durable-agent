# The app and Iona talk over one WebSocket, in frames of Iona's own

The Android app and the Iona process ([ADR-0017](0017-one-iona-process-serves-the-app-and-the-phone-reaches-it-over-a-private-network.md)) talk over one WebSocket. Each frame is one JSON object of one of three kinds. A request carries an `id`, a method and its parameters. A response carries the `id` of its request and a result or an error. An event carries what a run reported. The app sends a message, aborts a run and starts a new conversation with requests. Iona sends the conversation's events after it commits what they report.

One connection keeps everything in one order. The response that confirms a message and the event that reports it joining a run arrive in the order Iona sent them, so the app can tie each event to its message. The app watches one connection, so it shows the owner one state, connected or not. Iona will later talk by voice, and the phone will then stream audio to Iona while Iona answers. A WebSocket carries both streams on one connection.

The phone loses its connection often, and Android stops apps in the background. A reconnecting app first gets the current view of the conversation, then live events. Iona does not send an earlier event again. The store holds what happened, and the events carry no number to replay from. pi durable does the same: "A client that joins late or reconnects starts from the current view; nothing is replayed" ([README](https://github.com/earendil-works/pi/blob/main/packages/durable/README.md#watching-a-conversation)). OpenClaw's Android app reaches its gateway over a WebSocket on a Tailscale network, and after a reconnect it reloads the history and the run in flight ([OpenClaw clients](https://docs.openclaw.ai/gateway/clients)).

## Considered options

- **HTTP POST for requests and Server-Sent Events for events.** Go's standard library serves both, a POST's response confirms a message, and `curl` can test it. The confirmation and the events travel on two connections in no fixed order, and the app has two connection states to show. Audio from the phone has no stream to travel on.
- **JSON-RPC 2.0 over a WebSocket.** Codex's app server uses it ([app-server](https://learn.chatgpt.com/docs/app-server)). Its frames would be almost the same as Iona's. JSON-RPC adds batches and a version field that the app must handle and Iona never uses.

## Consequences

- Go's standard library has no WebSocket server, so Iona takes on a WebSocket library.
- An event that commits while Iona builds the view reaches the app twice, once in the view and once live. The app drops the copy by the event's position in its run, so events need a position, which they lack today.
- A conversation never resets ([ADR-0010](0010-the-owner-has-one-conversation-that-never-resets-on-its-own.md)), so the view holds its newest part, and the app asks for older parts as the owner scrolls back. How much the view holds is still open.
- The app sends a message again with the same input key until a response confirms it ([ADR-0009](0009-an-input-sent-again-with-the-same-key-is-stored-once.md)). It starts a new conversation only after Iona has confirmed every message it sent.
- The fields of each frame, how the app proves it belongs to the owner, and how an answer reaches the phone while the app is closed are still open.
