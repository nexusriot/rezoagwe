package com.nexusriot.rezoagwe.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import com.nexusriot.rezoagwe.core.Runtime

/** Brings back what was running when the phone was turned off, if that was asked for. */
class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        // Anybody can send this to a receiver; it only does what the user set.
        if (intent.action == Intent.ACTION_BOOT_COMPLETED && Runtime.startsAtBoot(context)) NodeService.ensureRunning(context)
    }
}
