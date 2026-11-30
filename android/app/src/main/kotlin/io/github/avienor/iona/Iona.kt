package io.github.avienor.iona

import android.util.Log
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import java.time.Instant
import java.util.UUID
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okhttp3.Response as HttpResponse

// The emulator reaches the computer's 127.0.0.1 at 10.0.2.2. A phone needs
// the address of Iona's machine on the private network (ADR-0017).
private const val ADDRESS = "ws://10.0.2.2:7777/"

private val longestWait = 30.seconds

/**
 * The app's one connection to Iona (ADR-0018). It holds the screen, sends
 * the owner's messages, and connects again whenever the connection drops.
 * OkHttp calls back on its own threads; every callback moves to the main
 * thread, so only the main thread touches the fields below.
 */
class Iona : ViewModel() {
    private val state = MutableStateFlow(Screen())
    val screen: StateFlow<Screen> = state.asStateFlow()

    private val client = OkHttpClient()
    private var socket: WebSocket? = null
    private var wait = 1.seconds

    init {
        connect()
    }

    fun send(text: String) {
        val message = Outgoing(key = UUID.randomUUID().toString(), text = text, sent = Instant.now())
        apply(Queued(message))
        // Offline, the message waits in the outbox, and opened sends it.
        if (state.value.link == Link.Online) socket?.send(sendRequest(message))
    }

    // An abort goes once. Sent again after a reconnect, it could stop a run
    // the owner started since (ADR-0018).
    fun abort() {
        socket?.send(abortRequest("abort-${UUID.randomUUID()}"))
    }

    private fun apply(event: Event) {
        state.value = reduce(state.value, event)
    }

    private fun connect() {
        socket = client.newWebSocket(
            Request.Builder().url(ADDRESS).build(),
            object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: HttpResponse) = onMain { opened(webSocket) }
                override fun onMessage(webSocket: WebSocket, text: String) = onMain { received(webSocket, text) }
                override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                    webSocket.close(code, null)
                }
                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) = onMain { dropped(webSocket) }
                override fun onFailure(webSocket: WebSocket, t: Throwable, response: HttpResponse?) = onMain {
                    Log.i("Iona", "connection failed: $t")
                    dropped(webSocket)
                }
            },
        )
    }

    private fun onMain(block: () -> Unit) {
        viewModelScope.launch { block() }
    }

    private fun opened(webSocket: WebSocket) {
        if (webSocket !== socket) return
        wait = 1.seconds
        apply(Linked(Link.Online))
        // Iona stores a message sent again with the same key once (ADR-0009).
        for (message in state.value.outbox) {
            if (message.failure.isEmpty()) webSocket.send(sendRequest(message))
        }
    }

    private fun received(webSocket: WebSocket, text: String) {
        if (webSocket !== socket) return
        val event = try {
            parseFrame(text)
        } catch (e: IllegalArgumentException) {
            Log.w("Iona", "dropped a frame Iona sent: ${e.message}")
            return
        }
        apply(event)
    }

    private fun dropped(webSocket: WebSocket) {
        if (webSocket !== socket) return
        socket = null
        apply(Linked(Link.Offline))
        viewModelScope.launch {
            delay(wait)
            wait = (wait * 2).coerceAtMost(longestWait)
            connect()
        }
    }

    override fun onCleared() {
        socket?.close(1000, null)
        socket = null
    }
}
