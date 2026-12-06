package com.example.litedrop_android

import android.Manifest
import android.app.Activity
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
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
    }

    override fun cleanUpFlutterEngine(flutterEngine: FlutterEngine) {
        TransferStore.sink = null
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
                    val source = selected ?: throw AppFailure("chooseSourceFirst")
                    start(Work.Send(source, call.argument<String>("relay")?.trim().orEmpty()))
                    result.success(null)
                }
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
    }
}
