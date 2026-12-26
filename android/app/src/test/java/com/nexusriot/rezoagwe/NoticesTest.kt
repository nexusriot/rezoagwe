package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.Notice
import com.nexusriot.rezoagwe.core.NoticeChoice
import com.nexusriot.rezoagwe.core.Notices
import com.nexusriot.rezoagwe.core.Notices.Companion.GATHER_MS
import com.nexusriot.rezoagwe.core.Notices.Companion.QUIET_MS
import com.nexusriot.rezoagwe.core.ShownNotice
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/** What a person is told and when; the twin of the desktop client's notices.test.js. */
class NoticesTest {
    private class Timer(val at: Long, val run: () -> Unit)

    private var at = 0L
    private var front = false
    private var choice = NoticeChoice()
    private val timers = ArrayList<Timer>()
    private val shown = ArrayList<ShownNotice>()
    private val notices = Notices(shown::add, { choice }, { front }, { at }) { ms, run ->
        val t = Timer(at + ms, run)
        timers += t
        { timers -= t }
    }

    private fun pass(ms: Long) {
        at += ms
        val due = timers.filter { it.at <= at }
        timers -= due.toSet()
        due.forEach { it.run() }
    }

    private fun key(name: String, deleted: Boolean = false, by: String = "anna") = Notice.Key(name, deleted, by)
    private val message = Notice.Message("a:1", "anna", "hi")

    @Test
    fun `changes of chosen keys are gathered into one notice`() {
        choice = NoticeChoice(keys = NoticeChoice.parseKeys("door/, lamp,,lamp"))
        for (k in listOf("door/front", "other", "lamp", "door/front", "xdoor/")) notices.take(key(k))
        notices.take(key("door/back", deleted = true, by = "bert"))
        assertTrue(shown.isEmpty())
        pass(GATHER_MS)
        assertEquals(listOf(ShownNotice("key", "keys", "3 keys changed", "door/back (deleted), lamp, door/front")), shown)
        // A busy key is no alarm.
        repeat(20) {
            notices.take(key("lamp"))
            pass(500)
        }
        assertEquals(1, shown.size)
        pass(QUIET_MS)
        assertEquals(listOf(ShownNotice("key", "keys", "Key changed", "lamp, by anna")), shown.drop(1))
        notices.take(key("lamp"))
        notices.reset()
        pass(10 * QUIET_MS)
        assertEquals(2, shown.size)
    }

    @Test
    fun `nobody is told what they see, or did not ask for`() {
        notices.take(key("lamp"))
        front = true
        notices.take(message)
        front = false
        pass(QUIET_MS)
        notices.take(message)
        front = true // looked in time
        pass(QUIET_MS)
        assertTrue(shown.isEmpty())
        front = false
        choice = NoticeChoice(messages = false, joins = false, keys = listOf("*"))
        notices.take(message)
        notices.take(Notice.Join("x", "a".repeat(32)))
        notices.take(key("any"))
        pass(QUIET_MS)
        assertEquals(listOf("Key changed"), shown.map { it.title })
    }

    @Test
    fun `notices say who, and cannot be made to look like something else`() {
        notices.take(Notice.Message("a:1", "an\u202ena", "one\ntwo ${"x".repeat(500)}"))
        notices.take(Notice.Message("b:1", "", "yo"))
        repeat(2) { notices.take(Notice.Join("phone", "a".repeat(32))) }
        pass(GATHER_MS)
        val (anna, b, join) = shown
        assertEquals("Message from an na", anna.title)
        assertTrue(anna.body, Regex("one two x+…").matches(anna.body) && anna.body.length == 200)
        assertEquals("Message from b:1", b.title)
        assertEquals("A device asks to join" to "peers", join.title to join.screen)
        assertTrue(join.body, join.body.startsWith("phone (aaaaaaaa). Compare"))
    }
}
