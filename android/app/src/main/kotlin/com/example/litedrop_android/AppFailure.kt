package com.example.litedrop_android

import android.util.Log
import io.flutter.plugin.common.MethodChannel

internal class AppFailure(val code: String, cause: Throwable? = null) : Exception(code, cause)

internal fun Exception.failureCode(fallback: String): String {
    if (this is AppFailure) return code
    if (this is SecurityException) return "documentAccessLost"

    // gomobile exposes the Go error as a Java exception message.
    val detail = message.orEmpty()
    if (detail.startsWith("litedrop:")) {
        return detail.removePrefix("litedrop:").substringBefore(':')
    }

    Log.w("LiteDrop", fallback, this)
    return fallback
}

internal fun MethodChannel.Result.fail(error: Exception, fallback: String = "operationUnavailable") {
    this.error(error.failureCode(fallback), null, null)
}
