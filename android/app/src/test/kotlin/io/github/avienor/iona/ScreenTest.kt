package io.github.avienor.iona

import org.junit.Assert.assertEquals
import org.junit.Test

class ScreenTest {
    private fun Screen.after(vararg frames: String) =
        frames.fold(this) { screen, frame -> reduce(screen, parseFrame(frame)) }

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
        val queued = Screen().let { reduce(it, Queued(Outgoing(key = "k2", text = "selam"))) }
            .let { reduce(it, Queued(Outgoing(key = "k3", text = "orada misin"))) }

        val screen = queued.after(
            """{"event":"run","run":{"ordinal":1,"stop":"","rows":[{"type":"input","key":"k2","text":"selam","state":"waiting"}]}}""",
        )

        assertEquals(listOf(Outgoing(key = "k2", text = "selam"), Outgoing(key = "k3", text = "orada misin")), queued.outbox)
        assertEquals(listOf(Outgoing(key = "k3", text = "orada misin")), screen.outbox)
    }

    @Test
    fun anErrorResponseMarksItsMessageAsNotSent() {
        val screen = Screen().let { reduce(it, Queued(Outgoing(key = "k2", text = "selam"))) }
            .let { reduce(it, Queued(Outgoing(key = "k3", text = "orada misin"))) }
            .after(
                """{"id":"k3","error":"disk full"}""",
                """{"id":"k2","result":{}}""",
            )

        assertEquals(
            listOf(Outgoing(key = "k2", text = "selam"), Outgoing(key = "k3", text = "orada misin", failure = "disk full")),
            screen.outbox,
        )
    }
}
