package com.nexusriot.rezoagwe.core

import com.nexusriot.rezoagwe.proto.compareWireStrings

/**
 * Every key of the store in order, tombstones included; Go's model/keyindex.go.
 * Changes are noted as they come and folded in when somebody next reads it, so a
 * burst of writes costs one pass over the keys and a page of a listing no sort.
 */
internal class KeyIndex(keys: Collection<String>) {
    private var sorted: List<String> = keys.sortedWith(::compareWireStrings) // never changed in place: readers keep it
    private val added = HashSet<String>()
    private val gone = HashSet<String>()

    /** A key that was not there before. */
    fun put(key: String) {
        if (!gone.remove(key)) added.add(key)
    }

    fun drop(key: String) {
        if (!added.remove(key)) gone.add(key)
    }

    fun keys(): List<String> {
        if (added.isEmpty() && gone.isEmpty()) return sorted
        val more = added.sortedWith(::compareWireStrings)
        val out = ArrayList<String>(sorted.size + more.size)
        var i = 0
        for (k in sorted) {
            while (i < more.size && compareWireStrings(more[i], k) < 0) out.add(more[i++])
            if (k !in gone) out.add(k)
        }
        while (i < more.size) out.add(more[i++])
        added.clear()
        gone.clear()
        sorted = out
        return out
    }
}
