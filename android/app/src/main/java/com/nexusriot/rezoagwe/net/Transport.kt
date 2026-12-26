package com.nexusriot.rezoagwe.net

import com.nexusriot.rezoagwe.core.NodeEngine
import java.io.ByteArrayOutputStream
import java.io.DataInputStream
import java.io.DataOutputStream
import java.io.EOFException
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.util.concurrent.Semaphore
import kotlin.concurrent.thread

/** One received datagram. [from] is the source the socket saw, which need not be what the sender advertises. */
data class Packet(val from: String, val data: ByteArray) {
    override fun equals(other: Any?): Boolean =
        other is Packet && from == other.from && data.contentEquals(other.data)

    override fun hashCode(): Int = 31 * from.hashCode() + data.contentHashCode()
}

/** Largest datagram we are prepared to read; anything bigger cannot travel over UDP anyway. */
private const val MAX_DATAGRAM = 65535

/**
 * The largest payload a datagram can carry: 65535 less the 8-byte UDP and
 * 20-byte IPv4 headers.
 *
 * [UdpTransport.send] checks this itself rather than letting the OS reject the
 * write, because the OS refusal arrives as a generic IOException the caller
 * cannot tell from a real network failure — and the caller has to tell them
 * apart, since the right answer here is to put the same frame on a stream, not
 * to count a send error and drop the update.
 */
const val MAX_DATAGRAM_PAYLOAD = 65507

/** A payload no datagram can carry: "use a stream", not "the network failed". */
class PacketTooLargeException(size: Int) :
    IOException("packet of $size bytes exceeds the $MAX_DATAGRAM_PAYLOAD-byte datagram payload")

/** Caps a stream frame so a corrupt length prefix cannot make the app allocate wildly. */
const val MAX_FRAME_SIZE = 64 shl 20

private const val DIAL_TIMEOUT_MS = 5_000
private const val STREAM_TIMEOUT_MS = 10_000
private const val RETRY_DELAY_MS = 50L
private const val CLOSE_WAIT_MS = 500L

/** Connects to another node's stream port, or null when that fails. */
fun dialStream(addr: String): Socket? {
    val target = UdpTransport.parseAddr(addr) ?: return null
    return try {
        Socket().apply {
            connect(target, DIAL_TIMEOUT_MS)
            soTimeout = STREAM_TIMEOUT_MS
        }
    } catch (e: IOException) {
        null
    }
}

/**
 * Datagrams and streams on one port.
 *
 * Datagrams carry the protocol; streams carry payloads that do not fit one — a
 * full state sync or a large bootstrap roster. Both are framed identically, the
 * stream form simply adding a length prefix.
 */
class UdpTransport(
    bindPort: Int,
    private val onPacket: (Packet) -> Unit,
    private val onStream: (Socket) -> Unit,
    private val onError: (String, Throwable) -> Unit = { _, _ -> },
) {
    // Declared before init starts the threads that use it.
    private val inboundStreams = Semaphore(MAX_INBOUND_STREAMS)

    // No reuseAddress: with it a second bind of the same port succeeds — the
    // node and the rendezvous service set to one port, say — and one of the
    // two silently gets no datagrams. UDP has no TIME_WAIT to wait out.
    private val socket = DatagramSocket(null).apply {
        bind(InetSocketAddress(bindPort))
    }
    private val server: ServerSocket? = try {
        ServerSocket().apply {
            reuseAddress = true
            bind(InetSocketAddress(bindPort))
        }
    } catch (e: IOException) {
        // Not fatal: without a stream listener the node still works, falling back
        // to datagram state sync.
        onError("stream listener unavailable", e)
        null
    }

    @Volatile
    private var running = true

    val port: Int get() = socket.localPort

    /** False when the TCP port was taken, which drops state sync back to datagrams. */
    val streamsAvailable: Boolean get() = server != null

    private val loops = listOfNotNull(
        thread(name = "rezoagwe-udp", isDaemon = true) { readLoop() },
        server?.let { thread(name = "rezoagwe-tcp", isDaemon = true) { acceptLoop(it) } },
    )

    fun send(addr: String, data: ByteArray) {
        if (data.size > MAX_DATAGRAM_PAYLOAD) throw PacketTooLargeException(data.size)
        val target = parseAddr(addr) ?: return
        socket.send(DatagramPacket(data, data.size, target))
    }

    fun dial(addr: String): Socket? = dialStream(addr)

    fun close() {
        running = false
        socket.close()
        try {
            server?.close()
        } catch (_: IOException) {
        }
        // The system frees the port once the threads blocked on it have let go,
        // and a restart binds it again at once. Bounded: one may be busy with a
        // packet, and it may be the one closing.
        loops.forEach { if (it !== Thread.currentThread()) it.join(CLOSE_WAIT_MS) }
    }

    private fun readLoop() {
        val buf = ByteArray(MAX_DATAGRAM)
        while (running) {
            val packet = DatagramPacket(buf, buf.size)
            try {
                socket.receive(packet)
            } catch (e: IOException) {
                // Only a closed socket ends the loop. Android raises
                // SocketException for a network that went away too, and
                // returning on that left a running node deaf for good.
                if (!running || socket.isClosed) return
                onError("read datagram", e)
                pause()
                continue
            }
            val data = packet.data.copyOfRange(packet.offset, packet.offset + packet.length)
            val from = NodeEngine.joinHostPort(packet.address.hostAddress ?: "", packet.port)
            try {
                onPacket(Packet(from, data))
            } catch (e: Exception) {
                onError("handle datagram", e)
            }
        }
    }

    /** Paces a loop whose socket keeps failing, so it does not spin. */
    private fun pause() = Thread.sleep(RETRY_DELAY_MS)

    private fun acceptLoop(server: ServerSocket) {
        while (running) {
            val conn = try {
                server.accept()
            } catch (e: IOException) {
                if (!running || server.isClosed) return
                onError("accept stream", e)
                pause()
                continue
            }
            // Refused outright rather than queued, so a flood cannot also delay
            // legitimate streams by a full timeout each.
            if (!inboundStreams.tryAcquire()) {
                try {
                    conn.close()
                } catch (_: IOException) {
                }
                continue
            }
            conn.soTimeout = STREAM_TIMEOUT_MS
            thread(isDaemon = true) {
                try {
                    onStream(conn)
                } catch (e: Exception) {
                    onError("handle stream", e)
                } finally {
                    inboundStreams.release()
                    try {
                        conn.close()
                    } catch (_: IOException) {
                    }
                }
            }
        }
    }

    companion object {
        /** Parses "host:port", treating a missing host as the loopback interface. */
        fun parseAddr(addr: String): InetSocketAddress? {
            val i = addr.lastIndexOf(':')
            if (i < 0) return null
            val host = addr.substring(0, i).ifEmpty { "127.0.0.1" }.trim('[', ']')
            val port = addr.substring(i + 1).toIntOrNull() ?: return null
            if (port !in 1..65535) return null
            return try {
                InetSocketAddress(host, port)
            } catch (e: IllegalArgumentException) {
                null
            }
        }
    }
}

/** Writes a length-prefixed frame. */
fun writeFrame(out: OutputStream, data: ByteArray) {
    require(data.size <= MAX_FRAME_SIZE) { "frame exceeds maximum size" }
    DataOutputStream(out).apply {
        writeInt(data.size)
        write(data)
        flush()
    }
}

/** Reads a length-prefixed frame. */
fun readFrame(input: InputStream): ByteArray {
    val stream = DataInputStream(input)
    val size = stream.readInt()
    if (size < 0 || size > MAX_FRAME_SIZE) throw IOException("frame exceeds maximum size")
    // The length prefix is unauthenticated — the MAC is checked once the whole
    // frame is in — so it must not decide how much memory is committed.
    // Allocating it up front let anyone on the LAN send four bytes claiming
    // 64 MiB per connection and run the service out of heap. Growing with the
    // bytes that actually arrive makes a claim cost the bandwidth to back it.
    // Go's transport.ReadFrameFrom does the same.
    val out = ByteArrayOutputStream(minOf(size, INITIAL_FRAME_BUFFER))
    val chunk = ByteArray(minOf(size, INITIAL_FRAME_BUFFER).coerceAtLeast(1))
    var left = size
    while (left > 0) {
        val n = stream.read(chunk, 0, minOf(left, chunk.size))
        if (n < 0) throw EOFException("stream closed after ${size - left} of $size bytes")
        out.write(chunk, 0, n)
        left -= n
    }
    return out.toByteArray()
}

/** What [readFrame] reserves before any payload has arrived. */
private const val INITIAL_FRAME_BUFFER = 64 * 1024

/**
 * Concurrent inbound streams one transport serves. Each holds a thread, a
 * socket and a growing buffer before anything in it is authenticated; Go's
 * transport.MaxInboundStreams.
 */
const val MAX_INBOUND_STREAMS = 64
