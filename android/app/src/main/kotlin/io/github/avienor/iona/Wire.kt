package io.github.avienor.iona

import java.time.Instant
import kotlinx.serialization.KSerializer
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.descriptors.PrimitiveKind
import kotlinx.serialization.descriptors.PrimitiveSerialDescriptor
import kotlinx.serialization.encoding.Decoder
import kotlinx.serialization.encoding.Encoder
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

// The frames of ADR-0018, as internal/appserver/wire.go writes and reads them.

private val wire = Json {
    classDiscriminator = "type"
    ignoreUnknownKeys = true
    explicitNulls = false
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

@Serializable
private data class Request(val id: String, val method: String, val params: SendParams? = null)

@Serializable
private data class SendParams(val key: String, val text: String, val sent: String)

fun sendRequest(message: Outgoing): String = wire.encodeToString(
    Request.serializer(),
    Request(message.key, "send", SendParams(message.key, message.text, message.sent.toString())),
)

fun abortRequest(id: String): String = wire.encodeToString(Request.serializer(), Request(id, "abort"))

/**
 * The most bytes Iona reads in one request, as requestLimit in
 * internal/appserver/serve.go. Iona closes the connection on a longer one.
 */
const val REQUEST_LIMIT = 1 shl 20

/** Whether a message with [text] goes in one request Iona reads, with the longest key and time a message gets. */
fun fitsInRequest(text: String): Boolean =
    sendRequest(Outgoing(key = "00000000-0000-0000-0000-000000000000", text = text, sent = Instant.MAX))
        .encodeToByteArray().size <= REQUEST_LIMIT

// The outbox file keeps the messages Iona has not shown yet across a
// process the system ended.

fun outboxText(outbox: List<Outgoing>): String = wire.encodeToString(ListSerializer(Outgoing.serializer()), outbox)

fun outboxFrom(text: String): List<Outgoing> = wire.decodeFromString(ListSerializer(Outgoing.serializer()), text)

object InstantText : KSerializer<Instant> {
    override val descriptor = PrimitiveSerialDescriptor("Instant", PrimitiveKind.STRING)
    override fun serialize(encoder: Encoder, value: Instant) = encoder.encodeString(value.toString())
    override fun deserialize(decoder: Decoder): Instant = Instant.parse(decoder.decodeString())
}
