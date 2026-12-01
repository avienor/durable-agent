package io.github.avienor.iona

import androidx.annotation.DrawableRes
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.consumeWindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilledIconButton
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButtonDefaults
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextField
import androidx.compose.material3.TextFieldDefaults
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.tooling.preview.Preview
import androidx.compose.ui.unit.dp
import java.time.Instant

/** Iona's colors: the sea around the island it is named after. */
@Composable
fun IonaTheme(content: @Composable () -> Unit) {
    val ink = Color(0xFF1C2120)
    MaterialTheme(
        colorScheme = lightColorScheme(
            primary = Color(0xFF2F6F6A),
            onPrimary = Color.White,
            background = Color(0xFFF6F7F4),
            onBackground = ink,
            surface = Color(0xFFF6F7F4),
            onSurface = ink,
            onSurfaceVariant = Color(0xFF6B7773),
            secondaryContainer = Color(0xFFE3ECE8),
            onSecondaryContainer = ink,
            surfaceContainerLowest = Color.White,
        ),
        content = content,
    )
}

/** The owner's conversation with Iona, laid out as the Claude app lays out a chat. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ChatScreen(screen: Screen, onSend: (String) -> Unit, onAbort: () -> Unit, modifier: Modifier = Modifier) {
    Scaffold(
        modifier = modifier,
        containerColor = MaterialTheme.colorScheme.background,
        contentWindowInsets = WindowInsets.safeDrawing,
        topBar = {
            TopAppBar(
                title = {
                    Column {
                        Text("Iona", fontFamily = FontFamily.Serif, color = MaterialTheme.colorScheme.primary)
                        val status = when {
                            screen.link == Link.Offline -> "Not connected"
                            screen.refusal.isNotEmpty() -> "Could not stop: ${screen.refusal}"
                            else -> null
                        }
                        if (status != null) {
                            Text(
                                status,
                                style = MaterialTheme.typography.labelMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                },
                colors = TopAppBarDefaults.topAppBarColors(containerColor = MaterialTheme.colorScheme.background),
            )
        },
    ) { inner ->
        Column(
            Modifier
                .fillMaxSize()
                .padding(inner)
                .consumeWindowInsets(inner),
        ) {
            if (screen.runs.isEmpty() && screen.outbox.isEmpty()) {
                Greeting(Modifier.weight(1f))
            } else {
                Conversation(screen, Modifier.weight(1f))
            }
            // Offline the app sends no stop: one sent as the next connection
            // opens could stop a run the owner started since.
            Composer(
                going = screen.link == Link.Online && screen.runs.lastOrNull()?.stop == StopReason.Going,
                onSend = onSend,
                onAbort = onAbort,
            )
        }
    }
}

@Composable
private fun Greeting(modifier: Modifier) {
    Box(modifier.fillMaxWidth(), contentAlignment = Alignment.Center) {
        Text("What's on your mind?", style = MaterialTheme.typography.headlineMedium, fontFamily = FontFamily.Serif)
    }
}

// The list is laid out from the bottom, so the newest line sits above the
// composer and a growing answer pushes older lines up.
@Composable
private fun Conversation(screen: Screen, modifier: Modifier) {
    LazyColumn(
        modifier = modifier.fillMaxWidth(),
        reverseLayout = true,
        contentPadding = PaddingValues(horizontal = 16.dp, vertical = 12.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        items(screen.outbox.asReversed(), key = { "input-${it.key}" }) { message ->
            when {
                message.failure.isNotEmpty() -> Bubble(message.text, caption = "Not sent: ${message.failure}", failed = true)
                message.stored -> Bubble(message.text)
                else -> Bubble(message.text, caption = "Sending…")
            }
        }
        for (run in screen.runs.asReversed()) {
            when {
                run.stop == StopReason.Error -> item(key = "end-${run.ordinal}") {
                    Note(run.failure.ifEmpty { "Iona stopped with an error." }, MaterialTheme.colorScheme.error)
                }
                run.stop == StopReason.Aborted -> item(key = "end-${run.ordinal}") {
                    Note("Stopped.", MaterialTheme.colorScheme.onSurfaceVariant)
                }
                run.stop == StopReason.Going && run.thinking() -> item(key = "end-${run.ordinal}") {
                    Note("Thinking…", MaterialTheme.colorScheme.onSurfaceVariant)
                }
            }
            itemsIndexed(run.rows.asReversed(), key = { i, row -> row.key(run.ordinal, run.rows.size - 1 - i) }) { _, row ->
                when (row) {
                    is Row.Input -> when (row.state) {
                        InputState.Joined -> Bubble(row.text)
                        InputState.Waiting -> Bubble(row.text, caption = "Queued")
                        InputState.Dropped -> Bubble(row.text, caption = "Not sent", failed = true)
                    }
                    is Row.Answer -> Answer(row)
                    is Row.Call -> Call(row)
                }
            }
        }
    }
}

// A message the owner sent while the run went on waits at the end of the
// rows, so the line before it says what Iona is doing.
private fun Run.thinking(): Boolean = when (val last = rows.lastOrNull { it !is Row.Input || it.state == InputState.Joined }) {
    null, is Row.Input -> true
    is Row.Answer -> last.parts.all { it.isBlank() }
    is Row.Call -> false
}

// An input with no key came from another frontend; its place in the run names it.
private fun Row.key(run: Int, index: Int): String = when (this) {
    is Row.Input -> if (key.isEmpty()) "row-$run-$index" else "input-$key"
    is Row.Answer -> "answer-$run-$turn"
    is Row.Call -> "call-$id"
}

@Composable
private fun Bubble(text: String, caption: String? = null, failed: Boolean = false) {
    Column(Modifier.fillMaxWidth(), horizontalAlignment = Alignment.End) {
        Text(
            text,
            modifier = Modifier
                .widthIn(max = 300.dp)
                .clip(RoundedCornerShape(20.dp))
                .background(MaterialTheme.colorScheme.secondaryContainer)
                .padding(horizontal = 16.dp, vertical = 10.dp),
            style = MaterialTheme.typography.bodyLarge,
            color = MaterialTheme.colorScheme.onSecondaryContainer,
        )
        if (caption != null) {
            Text(
                caption,
                modifier = Modifier.padding(top = 4.dp, end = 8.dp),
                style = MaterialTheme.typography.labelSmall,
                color = if (failed) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

@Composable
private fun Answer(row: Row.Answer) {
    val text = row.parts.filter { it.isNotBlank() }.joinToString("\n\n")
    if (text.isNotEmpty()) {
        Text(text, Modifier.fillMaxWidth(), style = MaterialTheme.typography.bodyLarge)
    }
}

@Composable
private fun Call(row: Row.Call) {
    var open by rememberSaveable(row.id) { mutableStateOf(false) }
    val failed = row.result?.error == true
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    val code = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace)
    Column(
        Modifier
            .fillMaxWidth()
            .clip(RoundedCornerShape(12.dp))
            .clickable { open = !open }
            .padding(vertical = 4.dp),
    ) {
        val title = when {
            row.result == null -> "Using ${row.name}…"
            failed -> "${row.name} failed"
            else -> "Used ${row.name}"
        }
        Text(
            if (open) "$title  ⌃" else "$title  ›",
            style = MaterialTheme.typography.labelLarge,
            color = if (failed) MaterialTheme.colorScheme.error else muted,
        )
        if (open) {
            Text(row.arguments, Modifier.padding(top = 6.dp), style = code, color = muted)
            row.result?.let {
                Text(it.text, Modifier.padding(top = 6.dp), style = code, color = muted, maxLines = 12, overflow = TextOverflow.Ellipsis)
            }
        }
    }
}

@Composable
private fun Note(text: String, color: Color) {
    Text(text, Modifier.fillMaxWidth(), style = MaterialTheme.typography.bodyMedium, color = color)
}

// The one button sends what the owner wrote. With nothing written while a
// run goes on, it stops the run. A message written then joins the run.
@Composable
private fun Composer(going: Boolean, onSend: (String) -> Unit, onAbort: () -> Unit) {
    var text by rememberSaveable { mutableStateOf("") }
    val fits = remember(text) { fitsInRequest(text.trim()) }
    Column(Modifier.fillMaxWidth().padding(12.dp)) {
        if (!fits) {
            Text(
                "Too long to send",
                modifier = Modifier.padding(start = 16.dp, bottom = 6.dp),
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.error,
            )
        }
        Surface(
            modifier = Modifier.fillMaxWidth(),
            shape = RoundedCornerShape(28.dp),
            color = MaterialTheme.colorScheme.surfaceContainerLowest,
            shadowElevation = 2.dp,
        ) {
            Row(Modifier.padding(start = 4.dp, end = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                TextField(
                    value = text,
                    onValueChange = { text = it },
                    modifier = Modifier.weight(1f),
                    placeholder = { Text("Ask Iona") },
                    maxLines = 6,
                    colors = TextFieldDefaults.colors(
                        focusedContainerColor = Color.Transparent,
                        unfocusedContainerColor = Color.Transparent,
                        focusedIndicatorColor = Color.Transparent,
                        unfocusedIndicatorColor = Color.Transparent,
                    ),
                )
                when {
                    text.isNotBlank() -> RoundButton(R.drawable.ic_send, "Send", MaterialTheme.colorScheme.primary, enabled = fits) {
                        onSend(text.trim())
                        text = ""
                    }
                    going -> RoundButton(R.drawable.ic_stop, "Stop", MaterialTheme.colorScheme.primary, onClick = onAbort)
                    else -> RoundButton(R.drawable.ic_send, "Send", MaterialTheme.colorScheme.primary, enabled = false) {}
                }
            }
        }
    }
}

@Composable
private fun RoundButton(@DrawableRes icon: Int, label: String, color: Color, enabled: Boolean = true, onClick: () -> Unit) {
    FilledIconButton(
        onClick = onClick,
        enabled = enabled,
        colors = IconButtonDefaults.filledIconButtonColors(containerColor = color, contentColor = Color.White),
    ) {
        Icon(painterResource(icon), contentDescription = label)
    }
}

private val answered = Run(
    ordinal = 1,
    stop = StopReason.Stop,
    rows = listOf(
        Row.Input(key = "k1", text = "Selam, nasılsın?", state = InputState.Joined),
        Row.Answer(turn = 1, attempt = 1, parts = listOf("İyiyim, teşekkürler. Bugün ne yapalım?")),
    ),
)

private val asked = Row.Input(key = "k2", text = "Yarın hava nasıl olacak?", state = InputState.Joined)

private val chat = Screen(
    runs = listOf(
        answered,
        Run(
            ordinal = 2,
            stop = StopReason.Going,
            rows = listOf(
                asked,
                Row.Answer(turn = 1, attempt = 1, parts = listOf("")),
                Row.Call(id = "c1", name = "weather", arguments = """{"city":"Istanbul"}""", result = CallResult("12°C, rain after noon")),
                Row.Answer(turn = 2, attempt = 1, parts = listOf("Yarın İstanbul'da 12 derece, öğleden sonra yağmur var. Şemsiyeni unutma")),
            ),
        ),
    ),
)

@Composable
private fun Shown(screen: Screen, link: Link = Link.Online) {
    IonaTheme { ChatScreen(screen.copy(link = link), onSend = {}, onAbort = {}) }
}

@Preview(widthDp = 360, heightDp = 720)
@Composable
private fun ChatPreview() = Shown(chat)

@Preview(widthDp = 360, heightDp = 720)
@Composable
private fun OfflinePreview() = Shown(chat, Link.Offline)

@Preview(widthDp = 360, heightDp = 720)
@Composable
private fun EmptyPreview() = Shown(Screen())

@Preview(widthDp = 360, heightDp = 720)
@Composable
private fun SendingPreview() = Shown(Screen(runs = listOf(answered), outbox = listOf(Outgoing(key = "k2", text = asked.text, sent = Instant.EPOCH))))

@Preview(widthDp = 360, heightDp = 720)
@Composable
private fun ThinkingPreview() = Shown(Screen(runs = listOf(answered, Run(ordinal = 2, stop = StopReason.Going, rows = listOf(asked)))))

@Preview(widthDp = 360, heightDp = 720)
@Composable
private fun FailedPreview() = Shown(
    Screen(
        runs = listOf(
            answered,
            Run(ordinal = 2, stop = StopReason.Error, failure = "The model did not answer: connection reset.", rows = listOf(asked)),
        ),
        outbox = listOf(Outgoing(key = "k3", text = "Tekrar dene", sent = Instant.EPOCH, failure = "Iona could not store it")),
    ),
)
