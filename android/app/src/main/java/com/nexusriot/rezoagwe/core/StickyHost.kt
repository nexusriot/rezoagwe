package com.nexusriot.rezoagwe.core

/**
 * The auto-detected advertise host, which does not fall back to loopback once
 * a real address has been seen.
 *
 * Detection runs on every read and answers 127.0.0.1 whenever no interface has
 * an IPv4 address — which on a phone is every Wi-Fi drop. The node's address
 * then *became* 127.0.0.1 for the length of the outage: the status bar said
 * so, and every chat line written meanwhile was stamped with sender
 * 127.0.0.1:3137 and kept that sender in every peer's log after it was
 * delivered, so a gap pull for that author went to the asker's own loopback.
 * Measured on a tablet with `svc wifi disable`.
 *
 * A real change of address (a new DHCP lease, another network) is still
 * followed; only the fall to loopback is refused.
 */
class StickyHost(private val detect: () -> String) {
    @Volatile
    private var lastReal: String = ""

    fun current(): String {
        val found = detect()
        if (!isLoopbackHost(found)) {
            lastReal = found
            return found
        }
        return lastReal.ifEmpty { found }
    }

    companion object {
        fun isLoopbackHost(host: String): Boolean =
            host.isEmpty() || host == "localhost" || host.startsWith("127.") || host == "::1"
    }
}
