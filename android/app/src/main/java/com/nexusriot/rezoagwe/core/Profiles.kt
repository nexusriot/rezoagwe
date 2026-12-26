package com.nexusriot.rezoagwe.core

import java.io.File
import java.security.MessageDigest

object Profiles {
    fun directory(root: File, cluster: String): File = File(root, "profiles/" +
        MessageDigest.getInstance("SHA-256").digest(cluster.toByteArray(Charsets.UTF_8)).joinToString("") { "%02x".format(it) })

    @Synchronized fun initialize(root: File, cluster: String): File {
        root.mkdirs()
        val owner = File(root, "legacy-profile.txt")
        if (!owner.exists()) owner.writeText(cluster)
        val dir = directory(root, cluster)
        check(dir.mkdirs() || dir.isDirectory) { "Cannot create cluster profile" }
        val migrated = File(dir, "legacy-migrated")
        if (owner.readText() == cluster && !migrated.exists()) {
            for (name in listOf("node.json", "node.json.wal", "bootstrap.json")) {
                val old = File(root, name); val target = File(dir, name)
                if (old.exists() && !target.exists()) old.copyTo(target, overwrite = false)
            }
        }
        migrated.writeText("done")
        return dir
    }

    /** Whether [vault] has the key of every file in a profile. Reads only. */
    fun opens(dir: File, vault: Vault): Boolean {
        fun read(name: String) = File(dir, name).let { if (it.exists()) it.readBytes() else ByteArray(0) }
        return vault.hasKeyFor(read("node.json")) && vault.hasKeyFor(read("bootstrap.json")) &&
            vault.hasKeyFor(read("node.json.members")) &&
            listOf("node.json.wal", "node.json.chat").all { name ->
                String(read(name), Charsets.ISO_8859_1).split('\n').filter { it.isNotEmpty() && it[0] != '{' }.all {
                    try { vault.hasKeyFor(java.util.Base64.getDecoder().decode(it)) } catch (_: IllegalArgumentException) { true }
                }
            }
    }

    /** Renames what could not be opened out of the way, and returns the new names. */
    fun setAsideLocked(dir: File, stamp: Long): List<File> =
        listOf("node.json", "node.json.wal", "node.json.writer", "node.json.members", "node.json.chat", "bootstrap.json").map { File(dir, it) }.filter { it.exists() }.map {
            val to = File("${it.path}.locked-$stamp")
            check(it.renameTo(to)) { "${it.name} could not be renamed" }
            to
        }

    /** Files nothing uses any more that anybody can still read: see Go's PlainLeftovers. */
    fun plainLeftovers(stateFile: File): List<String> {
        val dir = stateFile.absoluteFile.parentFile ?: return emptyList()
        val found = dir.listFiles { f ->
            f.name.startsWith("${stateFile.name}.corrupt-") || f.name.startsWith("${stateFile.name}.members.corrupt-") ||
                f.name.startsWith("${stateFile.name}.chat.corrupt-")
        }.orEmpty().toMutableList()
        if (dir.parentFile?.name == "profiles") {
            listOf("node.json", "node.json.wal", "bootstrap.json").forEach { found += File(dir.parentFile!!.parentFile, it) }
        }
        return found.filter(::isPlain).map { it.path }.sorted()
    }

    private fun isPlain(file: File): Boolean = try {
        val head = ByteArray(12)
        val n = if (file.isFile) file.inputStream().use { it.read(head) } else 0
        n > 0 && !Vault.isSealed(head) && !String(head, Charsets.ISO_8859_1).startsWith("UlpHV0VOQz") // magic, in base64
    } catch (_: java.io.IOException) {
        false
    }
}
