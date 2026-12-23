package com.dromos.vpn

import android.content.Context
import java.io.File
import java.util.concurrent.CopyOnWriteArrayList
import kotlin.random.Random

data class LogEntry(val text: String, val kind: String)

object DromosState {
    @Volatile var role: String = "client"
    @Volatile var hostCode: String = ""
    @Volatile var clientCode: String = ""
    @Volatile var statusText: String = "Ready"
    @Volatile var isConnected: Boolean = false
    @Volatile var isConnecting: Boolean = false
    @Volatile var isErr: Boolean = false
    @Volatile var vip: String = "10.7.0.2"
    @Volatile var connectedSinceMs: Long = 0L

    private val logs = CopyOnWriteArrayList<LogEntry>()
    private val listeners = CopyOnWriteArrayList<() -> Unit>()
    private val logListeners = CopyOnWriteArrayList<(LogEntry) -> Unit>()

    fun ensureLoaded(ctx: Context) {
        val prefs = ctx.getSharedPreferences("dromos_prefs", Context.MODE_PRIVATE)
        if (role.isEmpty()) role = prefs.getString("role", if (BuildConfig.FORM_FACTOR == "chromebook") "client" else "client") ?: "client"
        else role = prefs.getString("role", role) ?: role
        clientCode = prefs.getString("clientCode", clientCode) ?: ""

        val codeFile = File(ctx.filesDir, "host_code.txt")
        if (codeFile.exists()) {
            val saved = codeFile.readText().trim()
            if (saved.length == 6 && saved.all { it.isDigit() }) {
                hostCode = saved
            }
        }
        if (hostCode.length != 6) {
            hostCode = String.format("%06d", Random.nextInt(100000, 1000000))
            try { codeFile.writeText(hostCode) } catch (_: Exception) {}
        }
        if (!isConnected && !isConnecting) {
            vip = if (role == "server") "10.7.0.1" else "10.7.0.2"
            statusText = if (role == "server") {
                "Ready to host • [$hostCode]"
            } else if (clientCode.length == 6) {
                "Client Ready • [$clientCode]"
            } else {
                "Client Ready • Tap Connect"
            }
        }
    }

    fun saveRole(ctx: Context, newRole: String) {
        role = newRole
        ctx.getSharedPreferences("dromos_prefs", Context.MODE_PRIVATE).edit().putString("role", newRole).apply()
        if (!isConnected && !isConnecting) {
            vip = if (role == "server") "10.7.0.1" else "10.7.0.2"
            statusText = if (role == "server") "Ready to host • [$hostCode]" else if (clientCode.length == 6) "Client Ready • [$clientCode]" else "Client Ready • Tap Connect"
            isErr = false
            notifyState()
        }
    }

    fun saveClientCode(ctx: Context, code: String) {
        clientCode = code
        ctx.getSharedPreferences("dromos_prefs", Context.MODE_PRIVATE).edit().putString("clientCode", code).apply()
    }

    fun updateState(status: String, connected: Boolean, connecting: Boolean, vipAddr: String, err: Boolean = false) {
        statusText = status
        isConnected = connected
        isConnecting = connecting
        vip = vipAddr
        isErr = err
        if (connected && connectedSinceMs == 0L) {
            connectedSinceMs = System.currentTimeMillis()
        } else if (!connected) {
            connectedSinceMs = 0L
        }
        notifyState()
    }

    fun addLog(text: String, kind: String = "") {
        val entry = LogEntry(text, kind)
        logs.add(entry)
        while (logs.size > 250) {
            logs.removeAt(0)
        }
        for (l in logListeners) l(entry)
    }

    fun clearLogs() {
        logs.clear()
    }

    fun recentLogs(): List<LogEntry> = logs.toList()

    fun addListener(fn: () -> Unit) { listeners.add(fn) }
    fun removeListener(fn: () -> Unit) { listeners.remove(fn) }
    fun addLogListener(fn: (LogEntry) -> Unit) { logListeners.add(fn) }
    fun removeLogListener(fn: (LogEntry) -> Unit) { logListeners.remove(fn) }

    fun notifyState() {
        for (l in listeners) l()
    }
}
