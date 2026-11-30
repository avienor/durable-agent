package io.github.avienor.iona

import java.time.Instant
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/**
 * What the chat screen shows: whether the app reaches Iona, the runs Iona
 * sent, in the shape it sent them, and the owner's messages that no run
 * shows yet.
 */
data class Screen(
    val link: Link = Link.Offline,
    val runs: List<Run> = emptyList(),
    val outbox: List<Outgoing> = emptyList(),
)

/** The app watches one connection, so the owner sees one state (ADR-0018). */
enum class Link { Online, Offline }

/**
 * A message the owner wrote at [sent] (ADR-0015). The app sends it again
 * with [key] until a run shows it (ADR-0009), and uses [key] as the
 * request's ID, so a response names its message. [failure] says why Iona
 * refused it.
 */
data class Outgoing(val key: String, val text: String, val sent: Instant, val failure: String = "")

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
    @Serializable
    @SerialName("input")
    data class Input(val key: String, val text: String, val state: InputState) : Row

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
    is Linked -> screen.copy(link = event.link)
    is Queued -> screen.copy(outbox = screen.outbox + event.message)
    is Response -> if (event.error.isEmpty()) screen else screen.copy(
        outbox = screen.outbox.map { if (it.key == event.id) it.copy(failure = event.error) else it },
    )
    is RunFrame -> {
        val shown = event.run.rows.mapNotNullTo(HashSet()) { (it as? Row.Input)?.key }
        screen.copy(
            runs = (screen.runs.filter { it.ordinal != event.run.ordinal } + event.run).sortedBy { it.ordinal },
            outbox = screen.outbox.filterNot { it.key in shown },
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
