package com.nexusriot.rezoagwe

import com.nexusriot.rezoagwe.net.MAX_FRAME_SIZE
import com.nexusriot.rezoagwe.net.readFrame
import com.nexusriot.rezoagwe.net.writeFrame
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.EOFException
import java.io.InputStream
import java.nio.ByteBuffer
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test

/** Mirrors Go's TestReadFrameFromDoesNotTrustTheLengthPrefix. */
class TransportFrameTest {

    @Test
    fun `a length prefix alone does not commit the claimed memory`() {
        val claim = ByteBuffer.allocate(4).putInt(MAX_FRAME_SIZE).array() + "only a little".toByteArray()
        // The old reader allocated the claimed size and handed it to one
        // read(); the buffer a reader asks to fill is what it has committed.
        var largestRead = 0
        val input = object : InputStream() {
            val inner = ByteArrayInputStream(claim)
            override fun read(): Int = inner.read()
            override fun read(b: ByteArray, off: Int, len: Int): Int {
                largestRead = maxOf(largestRead, b.size)
                return inner.read(b, off, len)
            }
        }
        try {
            readFrame(input)
            fail("a truncated frame was returned")
        } catch (_: EOFException) {
        }
        assertTrue("a $MAX_FRAME_SIZE-byte claim used a $largestRead-byte buffer", largestRead <= 64 * 1024)
    }

    @Test
    fun `a large frame still round-trips`() {
        val payload = ByteArray(300_000) { (it % 251).toByte() }
        val out = ByteArrayOutputStream()
        writeFrame(out, payload)
        assertArrayEquals(payload, readFrame(ByteArrayInputStream(out.toByteArray())))
    }
}
