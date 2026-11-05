package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.core.StickyHost
import org.junit.Assert.assertEquals
import org.junit.Test

/** Found on the M10: a Wi-Fi drop made the node's own address 127.0.0.1. */
class StickyHostTest {
    @Test
    fun `an outage keeps the last real address`() {
        var detected = "192.168.88.36"
        val host = StickyHost { detected }
        assertEquals("192.168.88.36", host.current())
        detected = "127.0.0.1" // svc wifi disable
        assertEquals("192.168.88.36", host.current())
    }

    @Test
    fun `a real change of address is still followed`() {
        var detected = "192.168.88.36"
        val host = StickyHost { detected }
        host.current()
        detected = "10.0.0.7"
        assertEquals("10.0.0.7", host.current())
    }

    @Test
    fun `with no real address ever seen, loopback is all there is`() {
        assertEquals("127.0.0.1", StickyHost { "127.0.0.1" }.current())
    }
}
