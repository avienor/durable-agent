package io.github.avienor.iona

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

// The frames of ADR-0018, as internal/appserver/wire.go writes them.

private val wire = Json {
    classDiscriminator = "type"
    ignoreUnknownKeys = true
}

/** A run frame replaces run [Run.ordinal] on the screen. */
@Serializable
data class RunFrame(val run: Run) : Event

/** A text frame appends [text] to part [part] of the answer of attempt [attempt] of turn [turn] in run [run]. */
@Serializable
data class TextFrame(val run: Int, val turn: Int, val attempt: Int, val part: Int, val text: String) : Event

/** A response answers the request with ID [id]; an empty [error] means Iona did what it asked. */
@Serializable
data class Response(val id: String, val error: String = "") : Event

/** Parses one WebSocket message from Iona; throws on a message it does not know. */
fun parseFrame(text: String): Event {
    val obj = wire.parseToJsonElement(text).jsonObject
    return when (val event = obj["event"]?.jsonPrimitive?.content) {
        "run" -> wire.decodeFromJsonElement(RunFrame.serializer(), obj)
        "text" -> wire.decodeFromJsonElement(TextFrame.serializer(), obj)
        null -> wire.decodeFromJsonElement(Response.serializer(), obj)
        else -> throw IllegalArgumentException("unknown frame event $event")
    }
}
