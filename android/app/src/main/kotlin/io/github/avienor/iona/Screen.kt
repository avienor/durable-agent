package io.github.avienor.iona

import java.time.Instant
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/**
 * What the chat screen shows: whether the app reaches Iona, the runs Iona
 * sent, in the shape it sent them, the owner's messages that no run shows
 * yet, and why Iona refused to stop a run, if it did.
 */
data class Screen(
    val link: Link = Link.Offline,
    val runs: List<Run> = emptyList(),
    val outbox: List<Outgoing> = emptyList(),
    val refusal: String = "",
)

/** The app watches one connection, so the owner sees one state (ADR-0018). */
enum class Link { Online, Offline }

/**
 * A message the owner wrote at [sent] (ADR-0015). The app sends it again
 * with [key] until Iona answers that it [stored] it (ADR-0009), and uses
 * [key] as the request's ID, so a response names its message. [failure]
 * says why Iona refused it.
 */
@Serializable
data class Outgoing(
    val key: String,
    val text: String,
    @Serializable(with = InstantText::class) val sent: Instant,
    val failure: String = "",
    val stored: Boolean = false,
)

/** The messages the app sends when a connection opens: those Iona neither stored nor refused. */
val Screen.toSend: List<Outgoing> get() = outbox.filter { !it.stored && it.failure.isEmpty() }

@Serializable
data class Run(
    val ordinal: Int,
    val stop: StopReason,
    val failure: String = "",
    val rows: List<Row>,
)

@Serializable
enum class StopReason {
    @SerialName("") Going,
    @SerialName("stop") Stop,
    @SerialName("error") Error,
    @SerialName("aborted") Aborted,
}

/** One line of a run on the screen. */
@Serializable
sealed interface Row {
    // An input another frontend sent, such as iona chat, has no key.
    @Serializable
    @SerialName("input")
    data class Input(val key: String = "", val text: String, val state: InputState) : Row

    @Serializable
    @SerialName("answer")
    data class Answer(
        val turn: Int,
        val attempt: Int,
        val parts: List<String> = emptyList(),
        val failure: String = "",
    ) : Row

    @Serializable
    @SerialName("call")
    data class Call(
        @SerialName("call") val id: String,
        val name: String,
        val arguments: String = "",
        val result: CallResult? = null,
    ) : Row
}

@Serializable
enum class InputState {
    @SerialName("joined") Joined,
    @SerialName("waiting") Waiting,
    @SerialName("dropped") Dropped,
}

@Serializable
data class CallResult(val text: String, val error: Boolean = false)

/** Something that changes the screen: a frame from Iona, the connection, or a message the owner sent. */
sealed interface Event

data class Linked(val link: Link) : Event

data class Queued(val message: Outgoing) : Event

fun reduce(screen: Screen, event: Event): Screen = when (event) {
    // A new connection starts from the runs Iona sends on it. A message Iona
    // stored that they do not show is older than they are.
    is Linked -> if (event.link == Link.Offline) screen.copy(link = event.link) else Screen(
        link = event.link,
        outbox = screen.outbox.filterNot { it.stored },
    )
    is Queued -> screen.copy(outbox = screen.outbox + event.message)
    is Response -> when {
        screen.outbox.none { it.key == event.id } -> if (event.error.isEmpty()) screen else screen.copy(refusal = event.error)
        else -> screen.copy(
            outbox = screen.outbox.map {
                when {
                    it.key != event.id -> it
                    event.error.isEmpty() -> it.copy(stored = true)
                    else -> it.copy(failure = event.error)
                }
            },
        )
    }
    is RunFrame -> {
        val shown = event.run.rows.mapNotNullTo(HashSet()) { (it as? Row.Input)?.key }
        screen.copy(
            runs = (screen.runs.filter { it.ordinal != event.run.ordinal } + event.run).sortedBy { it.ordinal },
            outbox = screen.outbox.filterNot { it.key in shown },
            refusal = if (event.run.stop == StopReason.Going) screen.refusal else "",
        )
    }
    is TextFrame -> screen.copy(
        runs = screen.runs.map { run ->
            if (run.ordinal != event.run) run else run.copy(rows = run.rows.map { it.grownBy(event) })
        },
    )
}

// A text for an attempt the screen does not hold yet changes nothing. Iona
// sends the run with that attempt before the attempt's first text.
private fun Row.grownBy(t: TextFrame): Row {
    if (this !is Row.Answer || turn != t.turn || attempt != t.attempt) return this
    val grown = parts.toMutableList()
    while (grown.size <= t.part) grown += ""
    grown[t.part] += t.text
    return copy(parts = grown)
}
