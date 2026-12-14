package com.example.litedrop_android

import android.Manifest
import android.app.Activity
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.provider.Settings
import android.util.Log
import android.widget.Toast
import com.example.litedrop_android.mobile.Mobile
import com.journeyapps.barcodescanner.ScanOptions
import io.flutter.embedding.android.FlutterActivity
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel

class MainActivity : FlutterActivity() {
    private var pending: MethodChannel.Result? = null
    private var selected: SelectedDocument? = null
    private var uiChannel: MethodChannel? = null
    private var waitingFiles: List<Uri>? = null
    private var notified = false
    private val documents by lazy { Documents(this) }

    override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
        super.configureFlutterEngine(flutterEngine)
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        MethodChannel(messenger, "litedrop/actions").setMethodCallHandler(::handle)
        EventChannel(messenger, "litedrop/state").setStreamHandler(object : EventChannel.StreamHandler {
            override fun onListen(arguments: Any?, events: EventChannel.EventSink) {
                TransferStore.sink = events
                events.success(TransferStore.current())
            }

            override fun onCancel(arguments: Any?) {
                TransferStore.sink = null
            }
        })
        uiChannel = MethodChannel(messenger, "litedrop/ui")
        sharedIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        sharedIntent(intent)
    }

    override fun cleanUpFlutterEngine(flutterEngine: FlutterEngine) {
        TransferStore.sink = null
        uiChannel = null
        super.cleanUpFlutterEngine(flutterEngine)
    }

    private fun handle(call: MethodCall, result: MethodChannel.Result) {
        try {
            when (call.method) {
                "scan" -> launchForResult(result, scanCode, ScanOptions()
                    .setDesiredBarcodeFormats(ScanOptions.QR_CODE)
                    .setPrompt(getString(R.string.scan_prompt))
                    .setBeepEnabled(false)
                    .setOrientationLocked(false)
                    .addExtra("SCAN_TYPE", 2)
                    .createScanIntent(this))
                "pickFile" -> launchForResult(result, fileCode, documentPicker(Intent.ACTION_OPEN_DOCUMENT))
                "pickDirectory" -> launchForResult(result, directoryCode, treePicker())
                "inspect" -> inspect(call.required("token"), result)
                "receive" -> {
                    val work = Work.Receive(call.required("token"), call.required("name"), call.argument<Boolean>("directory") == true,
                        call.argument<Number>("size")?.toLong() ?: 0L, call.argument<String>("mode") ?: "auto")
                    start(work)
                    result.success(null)
                }
                "send" -> {
                    val files = TransferStore.shared?.files ?: selected?.let { listOf(it) } ?: throw AppFailure("chooseSourceFirst")
                    start(Work.Send(files, call.argument<String>("relay")?.trim().orEmpty()))
                    result.success(null)
                }
                "getShared" -> result.success(TransferStore.shared?.info)
                "save" -> {
                    val file = TransferStore.received ?: throw AppFailure("receiveFirst")
                    val picker = if (file.directory) treePicker() else documentPicker(Intent.ACTION_CREATE_DOCUMENT).apply {
                        type = fileType(file.name)
                        putExtra(Intent.EXTRA_TITLE, file.name)
                    }
                    launchForResult(result, saveCode, picker)
                }
                "openSaved" -> {
                    val uri = TransferStore.savedUri ?: throw AppFailure("fileNotSaved")
                    val mime = contentResolver.getType(uri)
                    startActivity(Intent(Intent.ACTION_VIEW).setDataAndType(uri, mime).addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION))
                    result.success(null)
                }
                "openWeb" -> {
                    val uri = Uri.parse(call.required("url"))
                    if (uri.scheme !in setOf("http", "https") || uri.host.isNullOrBlank() || uri.userInfo != null) {
                        throw AppFailure("invalidWebLink")
                    }
                    startActivity(Intent(Intent.ACTION_VIEW, uri).addCategory(Intent.CATEGORY_BROWSABLE))
                    result.success(null)
                }
                "share" -> {
                    val intent = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, call.required("text"))
                    startActivity(Intent.createChooser(intent, getString(R.string.share_prompt)))
                    result.success(null)
                }
                "cancel" -> {
                    TransferStore.requestStop()
                    result.success(null)
                }
                "clear" -> {
                    TransferStore.clear()
                    result.success(null)
                }
                else -> result.notImplemented()
            }
        } catch (error: Exception) {
            if (pending == result) pending = null
            result.fail(error)
        }
    }

    // Files shared from other apps, like Total Commander's "Send" menu.
    private fun sharedIntent(intent: Intent?) {
        val uris = sharedUris(intent)
        if (uris.isEmpty()) return
        if (uris.any { it.scheme == "file" } && !canReadLocalFiles()) {
            waitingFiles = uris
            if (Build.VERSION.SDK_INT >= 30) {
                val settings = Intent(Settings.ACTION_MANAGE_APP_ALL_FILES_ACCESS_PERMISSION, Uri.parse("package:$packageName"))
                try {
                    startActivityForResult(settings, fileAccessCode)
                } catch (_: Exception) {
                    waitingFiles = null
                }
            } else {
                requestPermissions(arrayOf(Manifest.permission.READ_EXTERNAL_STORAGE), fileAccessCode)
            }
            return
        }
        publishShared(uris)
    }

    private fun sharedUris(intent: Intent?): List<Uri> {
        val action = intent?.action
        if (action != Intent.ACTION_SEND && action != Intent.ACTION_SEND_MULTIPLE) return emptyList()
        val extra = intent?.extras?.get(Intent.EXTRA_STREAM)
        val direct = when (extra) {
            is Uri -> listOf(extra)
            is ArrayList<*> -> extra.filterIsInstance<Uri>()
            is Array<*> -> extra.filterIsInstance<Uri>()
            else -> emptyList()
        }
        if (direct.isNotEmpty()) return direct
        val clip = intent?.clipData
        if (clip != null) return (0 until clip.itemCount).mapNotNull { clip.getItemAt(it).uri }
        return listOfNotNull(intent?.data)
    }

    private fun canReadLocalFiles(): Boolean =
        if (Build.VERSION.SDK_INT >= 30) Environment.isExternalStorageManager()
        else checkSelfPermission(Manifest.permission.READ_EXTERNAL_STORAGE) == PackageManager.PERMISSION_GRANTED

    private fun publishShared(uris: List<Uri>) {
        try {
            val files = uris.map { documents.describe(it, false) }
            val total = if (files.any { it.size < 0 }) -1L else files.sumOf { it.size }
            val info = mapOf<String, Any>(
                "name" to if (files.size == 1) files.first().name else "LiteDrop (${files.size})",
                "size" to total,
                "directory" to (files.size > 1),
                "files" to files.map { it.name },
            )
            TransferStore.dismissForShare()
            TransferStore.shared = SharedSelection(files, info)
            uiChannel?.invokeMethod("share", info)
        } catch (error: Exception) {
            // A share from another app must never break the activity start.
            Log.w("LiteDrop", "share", error)
        }
    }

    private fun shareAfterAccess() {
        val waiting = waitingFiles ?: return
        waitingFiles = null
        if (canReadLocalFiles()) {
            publishShared(waiting)
        } else {
            Toast.makeText(this, R.string.file_access_needed, Toast.LENGTH_LONG).show()
        }
    }

    private fun inspect(token: String, result: MethodChannel.Result) {
        Thread({
            val operation = Mobile.newOperation()
            try {
                val metadata = event(operation.inspect(token))
                runOnUiThread { result.success(metadata) }
            } catch (error: Exception) {
                runOnUiThread { result.fail(error, "invalidToken") }
            } finally {
                operation.cancel()
            }
        }, "LiteDrop token").start()
    }

    private fun documentPicker(action: String): Intent = Intent(action).addCategory(Intent.CATEGORY_OPENABLE).setType("*/*")

    private fun treePicker(): Intent = Intent(Intent.ACTION_OPEN_DOCUMENT_TREE)
        .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION)

    @Suppress("DEPRECATION")
    private fun launchForResult(result: MethodChannel.Result, code: Int, intent: Intent) {
        if (pending != null) throw AppFailure("dialogAlreadyOpen")
        pending = result
        startActivityForResult(intent, code)
    }

    @Deprecated("FlutterActivity receives picker results through Activity.onActivityResult")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == fileAccessCode) {
            shareAfterAccess()
            return
        }
        if (requestCode !in scanCode..saveCode) return
        val result = pending ?: return
        pending = null
        if (resultCode != Activity.RESULT_OK) {
            if (requestCode == scanCode && checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
                result.error("cameraDenied", null, null)
            } else {
                result.success(null)
            }
            return
        }
        try {
            when (requestCode) {
                scanCode -> result.success(data?.getStringExtra("SCAN_RESULT"))
                fileCode, directoryCode -> {
                    val uri = data?.data ?: throw AppFailure("documentNotSelected")
                    Thread({
                        try {
                            val info = documents.describe(uri, requestCode == directoryCode)
                            runOnUiThread {
                                selected = info
                                TransferStore.shared = null
                                result.success(mapOf("name" to info.name, "directory" to info.directory, "size" to info.size))
                            }
                        } catch (error: Exception) {
                            runOnUiThread { result.fail(error, "documentReadFailed") }
                        }
                    }, "LiteDrop document").start()
                }
                saveCode -> {
                    val file = TransferStore.received ?: throw AppFailure("receivedFileUnavailable")
                    val target = data?.data ?: throw AppFailure("saveLocationNotSelected")
                    start(Work.Save(file, target))
                    result.success(null)
                }
            }
        } catch (error: Exception) {
            result.fail(error)
        }
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode == fileAccessCode) shareAfterAccess()
    }

    private fun start(work: Work) {
        TransferStore.start(this, work)
        if (Build.VERSION.SDK_INT >= 33 && !notified &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            notified = true
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 505)
        }
    }

    private fun MethodCall.required(name: String): String = argument<String>(name) ?: throw AppFailure("operationUnavailable")

    companion object {
        private const val scanCode = 501
        private const val fileCode = 502
        private const val directoryCode = 503
        private const val saveCode = 504
        private const val fileAccessCode = 505
    }
}
