package io.github.avienor.iona

import java.time.Instant
import org.junit.Assert.assertEquals
import org.junit.Test

class ScreenTest {
    private fun Screen.after(vararg frames: String) =
        frames.fold(this) { screen, frame -> reduce(screen, parseFrame(frame)) }

    private val selam = Outgoing(key = "k2", text = "selam", sent = Instant.parse("2026-12-01T07:00:00Z"))
    private val orada = Outgoing(key = "k3", text = "orada misin", sent = Instant.parse("2026-12-01T07:01:00Z"))
    private val queued = Screen().let { reduce(it, Queued(selam)) }.let { reduce(it, Queued(orada)) }

    @Test
    fun runFrameShowsTheRunAsIonaSentIt() {
        val screen = Screen().after(
            """{"event":"run","run":{"ordinal":1,"stop":"stop","rows":[
                {"type":"input","key":"k1","text":"hava nasil","sent":"2026-12-01T10:00:00+03:00","state":"joined"},
                {"type":"answer","turn":1,"attempt":1,"parts":["",""]},
                {"type":"call","call":"c1","name":"read","arguments":"{}","result":{"text":"gunesli","error":true}},
                {"type":"answer","turn":2,"attempt":2,"parts":["Gunesli."],"failure":"timeout"}
            ]}}""",
        )

        assertEquals(
            listOf(
                Run(
                    ordinal = 1,
                    stop = StopReason.Stop,
                    rows = listOf(
                        Row.Input(key = "k1", text = "hava nasil", state = InputState.Joined),
                        Row.Answer(turn = 1, attempt = 1, parts = listOf("", "")),
                        Row.Call(id = "c1", name = "read", arguments = "{}", result = CallResult(text = "gunesli", error = true)),
                        Row.Answer(turn = 2, attempt = 2, parts = listOf("Gunesli."), failure = "timeout"),
                    ),
                ),
            ),
            screen.runs,
        )
    }

    @Test
    fun aLaterRunFrameReplacesTheRunWithItsOrdinalAndRunsStayInOrder() {
        val screen = Screen().after(
            """{"event":"run","run":{"ordinal":2,"stop":"","rows":[{"type":"answer","turn":1,"attempt":1,"parts":["Dus"]}]}}""",
            """{"event":"run","run":{"ordinal":1,"stop":"aborted","rows":[]}}""",
            """{"event":"run","run":{"ordinal":2,"stop":"error","failure":"model down","rows":[{"type":"answer","turn":1,"attempt":1,"parts":["Dusun"]}]}}""",
        )

        assertEquals(
            listOf(
                Run(ordinal = 1, stop = StopReason.Aborted, rows = emptyList()),
                Run(ordinal = 2, stop = StopReason.Error, failure = "model down", rows = listOf(Row.Answer(turn = 1, attempt = 1, parts = listOf("Dusun")))),
            ),
            screen.runs,
        )
    }

    @Test
    fun textFramesGrowTheAnswerOfTheirAttemptOnly() {
        val screen = Screen().after(
            """{"event":"run","run":{"ordinal":1,"stop":"","rows":[{"type":"answer","turn":1,"attempt":2,"parts":["Mer"]}]}}""",
            """{"event":"text","run":1,"turn":1,"attempt":2,"part":0,"text":"haba"}""",
            """{"event":"text","run":1,"turn":1,"attempt":2,"part":2,"text":"Bitti"}""",
            """{"event":"text","run":1,"turn":1,"attempt":1,"part":0,"text":"eski deneme"}""",
            """{"event":"text","run":9,"turn":1,"attempt":2,"part":0,"text":"baska run"}""",
        )

        assertEquals(
            listOf(Run(ordinal = 1, stop = StopReason.Going, rows = listOf(Row.Answer(turn = 1, attempt = 2, parts = listOf("Merhaba", "", "Bitti"))))),
            screen.runs,
        )
    }

    @Test
    fun aSentMessageWaitsInTheOutboxUntilARunShowsItsKey() {
        val screen = queued.after(
            """{"event":"run","run":{"ordinal":1,"stop":"","rows":[{"type":"input","key":"k2","text":"selam","state":"waiting"}]}}""",
        )

        assertEquals(listOf(selam, orada), queued.outbox)
        assertEquals(listOf(orada), screen.outbox)
    }

    @Test
    fun anErrorResponseMarksItsMessageAsNotSentAndASuccessAsStored() {
        val screen = queued.after(
            """{"id":"k3","error":"disk full"}""",
            """{"id":"k2","result":{}}""",
        )

        assertEquals(listOf(selam.copy(stored = true), orada.copy(failure = "disk full")), screen.outbox)
        assertEquals(emptyList<Outgoing>(), screen.toSend)
        assertEquals(listOf(selam, orada), queued.toSend)
    }

    @Test
    fun anInputAnotherFrontendSentHasNoKeyAndKeepsItsRun() {
        val screen = Screen().after(
            """{"event":"run","run":{"ordinal":1,"stop":"stop","rows":[
                {"type":"input","text":"terminalden","sent":"2026-12-01T10:00:00+03:00","state":"joined"},
                {"type":"answer","turn":1,"attempt":1,"parts":["Tamam."]}
            ]}}""",
        )

        assertEquals(
            listOf(Row.Input(key = "", text = "terminalden", state = InputState.Joined), Row.Answer(turn = 1, attempt = 1, parts = listOf("Tamam."))),
            screen.runs.single().rows,
        )
    }

    // Iona sends the newest runs when a connection opens, and a run the app
    // held from before may have ended while nobody watched.
    @Test
    fun aNewConnectionStartsOverFromWhatIonaSends() {
        val before = queued.after(
            """{"id":"k2","result":{}}""",
            """{"event":"run","run":{"ordinal":1,"stop":"","rows":[]}}""",
        )

        val offline = reduce(before, Linked(Link.Offline))
        val online = reduce(offline, Linked(Link.Online))

        assertEquals(before.runs, offline.runs)
        assertEquals(emptyList<Run>(), online.runs)
        assertEquals(listOf(orada), online.outbox)
    }

    @Test
    fun aStopIonaRefusedShowsUntilTheRunEnds() {
        val going = """{"event":"run","run":{"ordinal":1,"stop":"","rows":[]}}"""
        val refused = Screen().after(going, """{"id":"abort-1","error":"store down"}""", going)
        val ended = refused.after("""{"event":"run","run":{"ordinal":1,"stop":"stop","rows":[]}}""")

        assertEquals("store down", refused.refusal)
        assertEquals("", ended.refusal)
    }

    @Test
    fun theOutboxReadsBackAsItWasWritten() {
        val outbox = listOf(selam.copy(stored = true), orada.copy(failure = "disk full"))

        assertEquals(outbox, outboxFrom(outboxText(outbox)))
    }

    @Test
    fun aMessageFitsOnlyIfItsRequestFitsWhatIonaReads() {
        assertEquals(true, fitsInRequest("selam"))
        assertEquals(false, fitsInRequest("a".repeat(REQUEST_LIMIT)))
        // JSON writes a newline as two bytes.
        assertEquals(false, fitsInRequest("\n".repeat(REQUEST_LIMIT / 2)))
    }

    @Test
    fun requestsCarryTheFieldsIonaReads() {
        assertEquals(
            """{"id":"k2","method":"send","params":{"key":"k2","text":"selam","sent":"2026-12-01T07:00:00Z"}}""",
            sendRequest(selam),
        )
        assertEquals("""{"id":"a1","method":"abort"}""", abortRequest("a1"))
    }
}
