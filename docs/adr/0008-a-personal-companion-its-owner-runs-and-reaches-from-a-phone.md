# Iona is a personal companion its owner runs and reaches from a phone

Iona is a companion for one person's own life. It learns about its owner over time and keeps a map of them: who they are, the people around them, their habits and their goals. It helps its owner grow and reminds them of what matters in hard times. Iona is open source. Each person installs it on a machine they control, so their map stays with them.

A companion has to reach its owner away from the desk, so Iona must answer from a phone. The owner reaches it through an Android app ([ADR-0016](0016-the-phone-app-is-an-android-app-in-kotlin-and-jetpack-compose.md)), which talks to an Iona process on the owner's machine ([ADR-0017](0017-one-iona-process-serves-the-app-and-the-phone-reaches-it-over-a-private-network.md)). The app is a thin frontend over the same core as the CLI ([ADR-0001](0001-core-is-a-library.md)).

pi-chat connects chat channels to a pi session, and each user runs their own ([pi-chat](https://github.com/earendil-works/pi-chat)). Iona does not copy its micro-VM per channel or its memory files. How Iona keeps the map is decided separately.

## Consequences

- Iona answers only its owner, because it answers from its owner's map.
- Where Iona runs is a choice of setup ([ADR-0017](0017-one-iona-process-serves-the-app-and-the-phone-reaches-it-over-a-private-network.md)). A reminder that must arrive while the owner's laptop sleeps needs a machine that is always on, and that question is decided together with reminders.
- What the map holds and how Iona learns it are still open.
