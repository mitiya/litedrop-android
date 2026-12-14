package com.example.litedrop_android

import android.content.Context
import android.net.Uri
import android.provider.DocumentsContract
import android.provider.DocumentsContract.Document
import android.provider.OpenableColumns
import java.io.File
import java.io.InputStream
import java.io.OutputStream

internal data class SelectedDocument(val uri: Uri, val name: String, val directory: Boolean, val size: Long)

internal class Documents(private val context: Context) {
    private val resolver = context.contentResolver
    fun describe(uri: Uri, directory: Boolean): SelectedDocument {
        if (!directory && uri.scheme == "file") {
            val local = File(uri.path ?: throw AppFailure("documentReadFailed"))
            if (!local.isFile) throw AppFailure("documentReadFailed")
            return SelectedDocument(uri, local.name, false, local.length())
        }
        val document = if (directory) root(uri) else uri
        val columns = arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE)
        resolver.query(document, columns, null, null, null)?.use { cursor ->
            if (cursor.moveToFirst()) {
                val name = cursor.getString(0)?.takeIf { it.isNotBlank() } ?: context.getString(R.string.unnamed_file)
                return SelectedDocument(uri, name, directory, if (cursor.isNull(1)) -1 else cursor.getLong(1))
            }
        }
        throw AppFailure("documentReadFailed")
    }

    fun stage(selection: SelectedDocument, target: File, check: () -> Unit, progress: (Long) -> Unit) {
        if (selection.directory) {
            if (!target.mkdir()) throw AppFailure("prepareSendFailed")
            stageTree(selection.uri, root(selection.uri), target, check, progress)
        } else {
            copyToFile(selection.uri, target, check, progress)
        }
    }

    // stage copies a share of several files into one payload folder, like a directory.
    fun share(files: List<SelectedDocument>, target: File, check: () -> Unit, progress: (Long) -> Unit) {
        if (!target.mkdir()) throw AppFailure("prepareSendFailed")
        for (file in files) copyToFile(file.uri, unique(target, file.name), check, progress)
    }

    private fun unique(dir: File, name: String): File {
        val stem = name.substringBeforeLast('.', name)
        val extension = if (name.contains('.')) ".${name.substringAfterLast('.')}" else ""
        var target = File(dir, name)
        var index = 1
        while (target.exists()) {
            target = File(dir, "$stem (${index++})$extension")
        }
        return target
    }

    private fun stageTree(tree: Uri, parent: Uri, local: File, check: () -> Unit, progress: (Long) -> Unit) {
        val rows = DocumentsContract.buildChildDocumentsUriUsingTree(tree, DocumentsContract.getDocumentId(parent))
        val columns = arrayOf(Document.COLUMN_DOCUMENT_ID, Document.COLUMN_DISPLAY_NAME, Document.COLUMN_MIME_TYPE)
        val cursor = resolver.query(rows, columns, null, null, null) ?: throw AppFailure("documentReadFailed")
        cursor.use {
            while (cursor.moveToNext()) {
                check()
                val name = cursor.getString(1)
                if (!isFileName(name)) throw AppFailure("unsupportedFileName")
                val child = DocumentsContract.buildDocumentUriUsingTree(tree, cursor.getString(0))
                val target = File(local, name)
                if (target.exists()) throw AppFailure("duplicateNames")
                if (cursor.getString(2) == Document.MIME_TYPE_DIR) {
                    if (!target.mkdir()) throw AppFailure("prepareSendFailed")
                    stageTree(tree, child, target, check, progress)
                } else {
                    copyToFile(child, target, check, progress)
                }
            }
        }
    }

    private fun copyToFile(uri: Uri, target: File, check: () -> Unit, progress: (Long) -> Unit) {
        val input = resolver.openInputStream(uri) ?: throw AppFailure("documentReadFailed")
        input.use { source -> target.outputStream().use { output -> copy(source, output, check, progress) } }
    }

    fun export(source: File, name: String, selected: Uri, check: () -> Unit, progress: (Long) -> Unit): Uri {
        val target = if (source.isDirectory) {
            create(root(selected), Document.MIME_TYPE_DIR, name)
        } else {
            selected
        }
        try {
            if (source.isDirectory) {
                exportTree(source, target, check, progress)
            } else {
                exportFile(source, target, check, progress)
            }
            return target
        } catch (failure: Exception) {
            runCatching { DocumentsContract.deleteDocument(resolver, target) }
            throw failure
        }
    }

    private fun exportTree(source: File, parent: Uri, check: () -> Unit, progress: (Long) -> Unit) {
        val children = source.listFiles() ?: throw AppFailure("receivedFileUnavailable")
        for (child in children.sortedBy { it.name }) {
            check()
            val directory = child.isDirectory
            val mime = if (directory) Document.MIME_TYPE_DIR else fileType(child.name)
            val target = create(parent, mime, child.name)
            if (directory) exportTree(child, target, check, progress) else exportFile(child, target, check, progress)
        }
    }

    private fun exportFile(source: File, target: Uri, check: () -> Unit, progress: (Long) -> Unit) {
        val output = resolver.openOutputStream(target, "wt") ?: throw AppFailure("documentSaveFailed")
        output.use { dest -> source.inputStream().use { input -> copy(input, dest, check, progress) } }
    }

    private fun create(parent: Uri, type: String, name: String): Uri =
        DocumentsContract.createDocument(resolver, parent, type, name) ?: throw AppFailure("documentSaveFailed")

    private fun root(tree: Uri): Uri =
        DocumentsContract.buildDocumentUriUsingTree(tree, DocumentsContract.getTreeDocumentId(tree))
}

internal fun fileType(name: String): String = android.webkit.MimeTypeMap.getSingleton()
    .getMimeTypeFromExtension(name.substringAfterLast('.', "").lowercase()) ?: "application/octet-stream"

private fun isFileName(name: String): Boolean = name.isNotEmpty() && name != "." && name != ".." &&
    name.toByteArray(Charsets.UTF_8).size <= 255 && name.none { it in "/\\:\u0000\r\n" }

private fun copy(input: InputStream, output: OutputStream, check: () -> Unit, progress: (Long) -> Unit) {
    val buffer = ByteArray(256 * 1024)
    while (true) {
        check()
        val count = input.read(buffer)
        if (count < 0) return
        output.write(buffer, 0, count)
        progress(count.toLong())
    }
}
