package com.nexusriot.rezoagwe.service

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import androidx.core.app.NotificationCompat
import com.nexusriot.rezoagwe.MainActivity
import com.nexusriot.rezoagwe.R
import com.nexusriot.rezoagwe.core.NoticeChoice
import com.nexusriot.rezoagwe.core.Notices
import com.nexusriot.rezoagwe.core.Runtime
import com.nexusriot.rezoagwe.core.ShownNotice
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.filterNotNull
import kotlinx.coroutines.launch

/** Puts up what [Notices] decides to show. Each kind has a channel, so that Android's settings can silence one. */
internal class NoticePoster(private val context: Context, private val scope: CoroutineScope) {
    private val notices = Notices(
        show = ::show,
        choice = { Runtime.settings.value.run { NoticeChoice(notifyMessages, notifyJoins, NoticeChoice.parseKeys(notifyKeys)) } },
        watching = { Runtime.watched },
        now = System::currentTimeMillis,
        later = { ms, run ->
            val job = scope.launch {
                delay(ms)
                run()
            }
            job::cancel
        },
    )

    fun start() {
        for ((id, name) in CHANNELS) {
            manager(context).createNotificationChannel(
                NotificationChannel(id, context.getString(name), NotificationManager.IMPORTANCE_DEFAULT),
            )
        }
        scope.launch {
            Runtime.engineFlow.filterNotNull().collectLatest {
                notices.reset() // what waits is about another profile
                it.notices.collect(notices::take)
            }
        }
    }

    private fun show(n: ShownNotice) {
        val open = Intent(context, MainActivity::class.java)
            .setAction("$ACTION_SHOW${n.screen}") // or the intents of two screens would be one
            .putExtra(EXTRA_SCREEN, n.screen)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
        manager(context).notify(
            n.group, NOTICE_ID,
            NotificationCompat.Builder(context, n.screen)
                .setContentTitle(n.title)
                .setContentText(n.body)
                .setStyle(NotificationCompat.BigTextStyle().bigText(n.body))
                .setSmallIcon(android.R.drawable.stat_notify_chat)
                .setAutoCancel(true)
                .setContentIntent(PendingIntent.getActivity(context, 0, open, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT))
                .build(),
        )
    }

    companion object {
        const val EXTRA_SCREEN = "com.nexusriot.rezoagwe.SCREEN"
        private const val ACTION_SHOW = "com.nexusriot.rezoagwe.SHOW."
        private const val NOTICE_ID = 2

        /** By the screen that a notice opens. */
        private val CHANNELS = listOf("chat" to R.string.channel_messages, "peers" to R.string.channel_joins, "keys" to R.string.channel_keys)

        private fun manager(context: Context) = context.getSystemService(NotificationManager::class.java)

        /** Takes away the notices that are up, as when the app is opened. */
        fun clear(context: Context) {
            val manager = manager(context)
            manager.activeNotifications.filter { it.id == NOTICE_ID }.forEach { manager.cancel(it.tag, it.id) }
        }
    }
}
