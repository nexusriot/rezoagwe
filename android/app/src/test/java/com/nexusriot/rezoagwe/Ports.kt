package com.nexusriot.rezoagwe

import java.io.IOException
import java.net.DatagramSocket
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.util.concurrent.ConcurrentHashMap

/** Ports already handed out, so one is never issued twice. */
private val issuedPorts = ConcurrentHashMap.newKeySet<Int>()

/**
 * A port free for both sockets the engine binds, and not one already handed
 * out.
 *
 * Checking only TCP left the suite able to pick a number whose UDP half was
 * taken, which failed as a BindException in an unrelated test. Handing the
 * same number out twice does the same thing for the same reason: nothing
 * holds the port between this call and the `start()` that binds it, so two
 * engines in one test could be given one port, the second would fail to
 * bind, and the test that depended on it failed looking like a protocol
 * bug. Remembering what has been issued is what makes the answer true by
 * the time it is used.
 */
internal fun freePort(): Int {
    repeat(40) {
        val candidate = ServerSocket(0).use { it.localPort }
        if (!issuedPorts.add(candidate)) return@repeat
        val usable = try {
            DatagramSocket(null).use { udp ->
                udp.reuseAddress = true
                udp.bind(InetSocketAddress(candidate))
                true
            }
        } catch (e: IOException) {
            false
        }
        if (usable) return candidate
    }
    throw AssertionError("no free port for both TCP and UDP")
}
