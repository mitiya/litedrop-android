package com.example.litedrop_android

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.os.SystemClock
import android.system.Os
import android.system.OsConstants
import com.example.litedrop_android.mobile.Mobile
import com.example.litedrop_android.mobile.Operation
import io.flutter.plugin.common.EventChannel
import org.json.JSONObject
import java.io.File
import java.io.FileNotFoundException
import java.util.UUID
import java.util.concurrent.CancellationException

internal data class ReceivedDocument(val path: String, val name: String, val directory: Boolean, val size: Long)

internal sealed class Work(val kind: String, val name: String, val size: Long) {
    class Receive(val token: String, name: String, val directory: Boolean, size: Long, val mode: String) : Work("receive", name, size)
    class Send(val selection: SelectedDocument, val relay: String) : Work("send", selection.name, selection.size)
    class Save(val document: ReceivedDocument, val target: Uri) : Work("save", document.name, document.size)

    @Volatile var canceled = false
        private set
    @Volatile private var operation: Operation? = null

    fun cancel() {
        canceled = true
        operation?.cancel()
    }

    fun check() {
        if (canceled) throw CancellationException()
    }

    fun native(): Operation {
        val result = Mobile.newOperation()
        operation = result
        if (canceled) result.cancel()
        return result
    }
}

internal object TransferStore {
    @Volatile var work: Work? = null
        private set
    var received: ReceivedDocument? = null
    var savedUri: Uri? = null
    var sink: EventChannel.EventSink? = null
    private var state: Map<String, Any> = mapOf("phase" to "idle")

    fun current(): Map<String, Any> = state

    fun start(context: Context, next: Work) {
        if (work != null) throw AppFailure("transferInProgress")
        work = next
        savedUri = null
        if (next !is Work.Save) received = null
        state = mapOf("phase" to "preparing", "kind" to next.kind, "name" to next.name, "total" to next.size)
        sink?.success(state)
        val intent = Intent(context, TransferService::class.java)
        try {
            if (Build.VERSION.SDK_INT >= 26) context.startForegroundService(intent) else context.startService(intent)
        } catch (error: Exception) {
            work = null
            update(mapOf("phase" to "error", "messageCode" to "systemStartDenied"))
            throw AppFailure("systemStartDenied", error)
        }
    }

    fun update(delta: Map<String, Any>) {
        state = state + delta
        sink?.success(state)
    }

    fun requestStop(): Boolean {
        val item = work ?: return false
        if (!item.canceled) {
            state = (state - setOf("longCode", "shortCode", "qr", "messageCode")) + ("phase" to "stopping")
            try {
                sink?.success(state)
            } finally {
                item.cancel()
            }
        }
        return true
    }

    fun finish(item: Work, result: Map<String, Any>) {
        if (work == item) {
            work = null
            update(result)
        }
    }

    fun clear() {
        if (work != null) return
        received = null
        savedUri = null
        state = mapOf("phase" to "idle")
        sink?.success(state)
    }
}

class TransferService : Service() {
    private val main = Handler(Looper.getMainLooper())
    private var active: Work? = null
    private var lastNotification = 0L
    private val documents by lazy { Documents(this) }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == cancelAction) {
            if (TransferStore.requestStop()) {
                getSystemService(NotificationManager::class.java).notify(notificationId, notification(R.string.stopping_transfer, stopping = true))
            } else {
                stopSelf(startId)
            }
            return START_NOT_STICKY
        }
        val item = TransferStore.work
        if (item == null) {
            stopSelf(startId)
            return START_NOT_STICKY
        }
        if (active == null) {
            active = item
            createNotificationChannel()
            startForeground(notificationId, notification(R.string.preparing_transfer))
            Thread({ perform(item) }, "LiteDrop transfer").start()
        }
        return START_NOT_STICKY
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        TransferStore.requestStop()
        stopForeground(STOP_FOREGROUND_REMOVE)
        stopSelf(startId)
    }

    override fun onDestroy() {
        active?.cancel()
        super.onDestroy()
    }

    private fun perform(item: Work) {
        var received: ReceivedDocument? = null
        var saved: Uri? = null
        val result = try {
            when (item) {
                is Work.Receive -> {
                    val root = File(filesDir, "incoming")
                    val path = item.native().receive(item.token, root.absolutePath, localHosts(), item.mode) { message ->
                        report(item, event(message))
                    }
                    received = ReceivedDocument(path, item.name, item.directory, item.size)
                    mapOf("phase" to "ready", "done" to item.size, "total" to item.size, "directory" to item.directory)
                }
                is Work.Send -> {
                    send(item)
                    mapOf("phase" to "canceled")
                }
                is Work.Save -> {
                    val document = item.document
                    val path = File(document.path)
                    saved = documents.export(path, document.name, item.target, item::check, progress(item, "saving"))
                    path.parentFile?.deleteRecursively()
                    mapOf("phase" to "saved", "done" to item.size, "total" to item.size, "directory" to document.directory)
                }
            }
        } catch (error: Exception) {
            when {
                item is Work.Save -> mapOf(
                    "phase" to "ready",
                    "directory" to item.document.directory,
                    "messageCode" to if (item.canceled) "saveCanceled" else error.failureCode("documentSaveFailed"),
                )
                item.canceled -> mapOf("phase" to "canceled")
                else -> mapOf("phase" to "error", "messageCode" to error.failureCode("operationUnavailable"))
            }
        }
        main.post {
            if (TransferStore.work == item) {
                if (received != null) TransferStore.received = received
                if (saved != null) {
                    TransferStore.received = null
                    TransferStore.savedUri = saved
                }
                active = null
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
                TransferStore.finish(item, result)
            }
        }
    }

    private fun send(item: Work.Send) {
        val selection = item.selection
        if (!selection.directory) {
            val readDescriptor = try {
                contentResolver.openFileDescriptor(selection.uri, "r")
            } catch (_: FileNotFoundException) {
                null
            }
            readDescriptor?.use { descriptor ->
                val seekable = runCatching {
                    val stat = Os.fstat(descriptor.fileDescriptor)
                    OsConstants.S_ISREG(stat.st_mode) && (selection.size < 0 || stat.st_size == selection.size) &&
                        Os.lseek(descriptor.fileDescriptor, 0, OsConstants.SEEK_CUR) >= 0
                }.getOrDefault(false)
                if (seekable) {
                    item.check()
                    val operation = item.native()
                    val hosts = localHosts()
                    operation.sendDescriptor(descriptor.detachFd().toLong(), selection.name, hosts, item.relay) { message ->
                        report(item, event(message))
                    }
                    return
                }
            }
        }
        val home = File(cacheDir, "outgoing").apply { mkdirs() }
        val stage = File(home, UUID.randomUUID().toString())
        if (!stage.mkdir()) throw AppFailure("prepareSendFailed")
        try {
            val payload = File(stage, "payload")
            documents.stage(selection, payload, item::check, progress(item, "preparing"))
            item.check()
            item.native().send(payload.absolutePath, selection.name, localHosts(), item.relay) { message ->
                report(item, event(message))
            }
        } finally {
            stage.deleteRecursively()
        }
    }

    private fun progress(item: Work, phase: String): (Long) -> Unit {
        var done = 0L
        var lastUpdate = 0L
        return { count ->
            done += count
            val now = SystemClock.elapsedRealtime()
            if (now - lastUpdate >= 200 || done == item.size) {
                lastUpdate = now
                report(item, mapOf("phase" to phase, "done" to done, "total" to item.size))
            }
        }
    }

    private fun report(item: Work, update: Map<String, Any>) {
        main.post {
            if (TransferStore.work != item || item.canceled) return@post
            TransferStore.update(update)
            val now = SystemClock.elapsedRealtime()
            if (now - lastNotification >= 1000) {
                lastNotification = now
                val state = TransferStore.current()
                val title = when (state["phase"]) {
                    "sharing" -> R.string.waiting_recipient
                    "receiving", "sending" -> R.string.transferring_file
                    "verifying", "waitingHash" -> R.string.verifying_data
                    "saving" -> R.string.saving_file
                    else -> R.string.preparing_transfer
                }
                val done = state["done"] as? Number
                val total = state["total"] as? Number
                getSystemService(NotificationManager::class.java).notify(notificationId, notification(title, done, total))
            }
        }
    }

    private fun localHosts(): String {
        val networkManager = getSystemService(ConnectivityManager::class.java)
        return networkManager.allNetworks.flatMap { network ->
            networkManager.getLinkProperties(network)?.linkAddresses.orEmpty()
        }.mapNotNull { link ->
            link.address.takeUnless { it.isLoopbackAddress || it.isLinkLocalAddress }?.hostAddress
        }.distinct().joinToString(" ")
    }

    private fun createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= 26) {
            val channel = NotificationChannel(channelId, getString(R.string.transfer_channel), NotificationManager.IMPORTANCE_LOW)
            getSystemService(NotificationManager::class.java).createNotificationChannel(channel)
        }
    }

    @Suppress("DEPRECATION")
    private fun notification(title: Int, done: Number? = null, total: Number? = null, stopping: Boolean = false): Notification {
        val open = Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP)
        val cancel = Intent(this, TransferService::class.java).setAction(cancelAction)
        val flags = PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        val builder = if (Build.VERSION.SDK_INT >= 26) Notification.Builder(this, channelId) else Notification.Builder(this)
        builder.setSmallIcon(android.R.drawable.stat_sys_upload)
            .setContentTitle("LiteDrop").setContentText(getString(title))
            .setContentIntent(PendingIntent.getActivity(this, 0, open, flags)).setOngoing(true)
        if (!stopping) {
            builder.addAction(Notification.Action.Builder(null, getString(R.string.stop_transfer), PendingIntent.getService(this, 1, cancel, flags)).build())
        }
        if (done != null && total != null && total.toLong() > 0) {
            val percent = (100 * done.toDouble() / total.toDouble()).toInt().coerceIn(0, 100)
            builder.setProgress(100, percent, false)
        }
        return builder.build()
    }

    companion object {
        private const val notificationId = 401
        private const val channelId = "transfers"
        private const val cancelAction = "com.example.litedrop_android.CANCEL_TRANSFER"
    }
}

internal fun event(message: String): Map<String, Any> {
    val json = JSONObject(message)
    return json.keys().asSequence().filterNot(json::isNull).associateWith(json::get)
}
