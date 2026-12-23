package com.dromos.vpn

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import java.io.BufferedReader
import java.io.DataInputStream
import java.io.DataOutputStream
import java.io.File
import java.io.FileInputStream
import java.io.FileOutputStream
import java.io.InputStreamReader
import java.net.Inet4Address
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.util.concurrent.atomic.AtomicBoolean

class DromosVpnService : VpnService() {

    companion object {
        const val ACTION_START_HOST = "com.dromos.vpn.START_HOST"
        const val ACTION_START_CLIENT = "com.dromos.vpn.START_CLIENT"
        const val ACTION_STOP = "com.dromos.vpn.STOP"
        const val EXTRA_CODE = "code"
        private const val CHANNEL_ID = "dromos_vpn_channel"
        private const val NOTIF_ID = 1070
    }

    private var vpnInterface: ParcelFileDescriptor? = null
    private var engineProcess: Process? = null
    private var bridgeServer: ServerSocket? = null
    private var bridgeSocket: Socket? = null
    private var wakeLock: PowerManager.WakeLock? = null
    private val running = AtomicBoolean(false)
    private var activeRole = "client"
    private var activeCode = ""

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        DromosState.ensureLoaded(this)
        when (intent?.action) {
            ACTION_START_HOST -> {
                val code = intent.getStringExtra(EXTRA_CODE) ?: DromosState.hostCode
                stopEverything()
                startHostMode(code)
            }
            ACTION_START_CLIENT -> {
                val code = intent.getStringExtra(EXTRA_CODE) ?: DromosState.clientCode
                stopEverything()
                startClientMode(code)
            }
            ACTION_STOP -> {
                stopEverything()
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
        }
        return START_STICKY
    }

    override fun onRevoke() {
        stopEverything()
        super.onRevoke()
    }

    override fun onDestroy() {
        stopEverything()
        super.onDestroy()
    }

    private fun acquireWakeLock() {
        try {
            val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
            wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "DromosVPN::TunnelLock").apply {
                setReferenceCounted(false)
                acquire(24 * 60 * 60 * 1000L)
            }
        } catch (_: Exception) {}
    }

    private fun releaseWakeLock() {
        try {
            wakeLock?.let { if (it.isHeld) it.release() }
        } catch (_: Exception) {}
        wakeLock = null
    }

    private fun buildNotification(subtitle: String): Notification {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val ch = NotificationChannel(CHANNEL_ID, "Dromos VPN Tunnel", NotificationManager.IMPORTANCE_LOW)
            nm.createNotificationChannel(ch)
        }
        val openIntent = PendingIntent.getActivity(
            this, 0,
            Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val stopIntent = PendingIntent.getService(
            this, 1,
            Intent(this, DromosVpnService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setContentTitle("Dromos VPN")
            .setContentText(subtitle)
            .setSmallIcon(R.mipmap.ic_launcher)
            .setOngoing(true)
            .setContentIntent(openIntent)
            .addAction(0, "Disconnect", stopIntent)
            .build()
    }

    private fun beginForeground(subtitle: String) {
        val notif = buildNotification(subtitle)
        val fgType = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
        } else 0
        ServiceCompat.startForeground(this, NOTIF_ID, notif, fgType)
    }

    private fun updateNotification(subtitle: String) {
        try {
            val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            nm.notify(NOTIF_ID, buildNotification(subtitle))
        } catch (_: Exception) {}
    }

    private fun nativeBinary(name: String): File {
        return File(applicationInfo.nativeLibraryDir, name)
    }

    // =========================================================================
    // ZERO-ROOT ANDROID / CHROMEBOOK HOST MODE (Userspace TCP/IP NAT + WSS)
    // =========================================================================
    private fun startHostMode(code: String) {
        activeRole = "server"
        activeCode = code
        running.set(true)
        acquireWakeLock()
        beginForeground("Starting Host [$code]...")

        val homevpn = nativeBinary("libhomevpn.so")
        val cf = nativeBinary("libcloudflared.so")
        if (!homevpn.exists()) {
            DromosState.addLog("[Error] libhomevpn.so missing in ${applicationInfo.nativeLibraryDir}", "err")
            DromosState.updateState("Engine missing", false, false, "10.7.0.1", true)
            stopSelf()
            return
        }

        DromosState.updateState("Starting Host [$code]...", false, true, "10.7.0.1")
        DromosState.addLog("[Starting] Host Mode (Userspace NAT + Cloud WSS Relay) [$code]")

        Thread {
            try {
                val cmd = mutableListOf(
                    homevpn.absolutePath,
                    "-mode", "server",
                    "-notun",
                    "-code", code,
                    "-cloudbridge=true",
                    "-datadir", filesDir.absolutePath
                )
                if (cf.exists()) {
                    cmd.add("-cloudflared")
                    cmd.add(cf.absolutePath)
                }
                val pb = ProcessBuilder(cmd).redirectErrorStream(true)
                val proc = pb.start()
                engineProcess = proc
                streamEngineOutput(proc, "server")
            } catch (e: Exception) {
                DromosState.addLog("[Error] Host failed: ${e.message}", "err")
                DromosState.updateState("Host failed", false, false, "10.7.0.1", true)
            } finally {
                if (running.getAndSet(false)) {
                    DromosState.addLog("[Stopped] Host tunnel closed.")
                    DromosState.updateState("Ready to host • [$activeCode]", false, false, "10.7.0.1")
                }
                releaseWakeLock()
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
        }.start()
    }

    // =========================================================================
    // ZERO-ROOT ANDROID / CHROMEBOOK CLIENT MODE (VpnService + TUN Bridge)
    // =========================================================================
    private fun startClientMode(code: String) {
        activeRole = "client"
        activeCode = code
        running.set(true)
        acquireWakeLock()
        beginForeground("Connecting to host [$code]...")

        val homevpn = nativeBinary("libhomevpn.so")
        if (!homevpn.exists()) {
            DromosState.addLog("[Error] libhomevpn.so missing in ${applicationInfo.nativeLibraryDir}", "err")
            DromosState.updateState("Engine missing", false, false, "10.7.0.2", true)
            stopSelf()
            return
        }

        DromosState.updateState("Connecting to host [$code]...", false, true, "10.7.0.2")
        DromosState.addLog("[Starting] Client Mode (Android VpnService + WSS Relay) [$code]")

        Thread {
            try {
                // 1. Detect active Wi-Fi/cellular DHCP DNS so Automatic DNS is preserved cleanly
                val dnsList = detectActiveIPv4Dns()

                // 2. Establish Android/ChromeOS TUN interface (bypassing our own app's WSS sockets)
                val builder = Builder()
                    .setSession("Dromos VPN")
                    .setMtu(1280)
                    .addAddress("10.7.0.2", 24)
                    .addRoute("0.0.0.0", 0)
                try {
                    builder.addDisallowedApplication(packageName)
                } catch (_: Exception) {}

                if (dnsList.isNotEmpty()) {
                    for (dns in dnsList) {
                        try { builder.addDnsServer(dns) } catch (_: Exception) {}
                    }
                    DromosState.addLog("[DNS] Automatic Wi-Fi DNS preserved (${dnsList.joinToString(", ")}); Port 53 tunneled transparently.")
                } else {
                    builder.addDnsServer("1.1.1.1")
                    builder.addDnsServer("8.8.8.8")
                }

                val pfd = builder.establish()
                if (pfd == null) {
                    DromosState.addLog("[Error] VPN permission revoked or unavailable.", "err")
                    DromosState.updateState("VPN permission denied", false, false, "10.7.0.2", true)
                    return@Thread
                }
                vpnInterface = pfd

                // 3. Open local loopback TCP packet bridge for libhomevpn.so
                val srv = ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"))
                bridgeServer = srv
                val bridgePort = srv.localPort

                // 4. Launch libhomevpn.so in client -tunbridge mode
                val pb = ProcessBuilder(
                    homevpn.absolutePath,
                    "-mode", "client",
                    "-code", code,
                    "-tunbridge", "127.0.0.1:$bridgePort",
                    "-datadir", filesDir.absolutePath
                ).redirectErrorStream(true)
                val proc = pb.start()
                engineProcess = proc

                // Accept bridge connection and pump IPv4 packets bidirectionally
                Thread {
                    try {
                        srv.soTimeout = 10000
                        val sock = srv.accept()
                        sock.tcpNoDelay = true
                        bridgeSocket = sock
                        pumpTunBridge(pfd, sock)
                    } catch (e: Exception) {
                        if (running.get()) {
                            DromosState.addLog("[Bridge] Packet bridge ended: ${e.message}")
                        }
                    }
                }.start()

                streamEngineOutput(proc, "client")
            } catch (e: Exception) {
                DromosState.addLog("[Error] Client failed: ${e.message}", "err")
                DromosState.updateState("Connection failed", false, false, "10.7.0.2", true)
            } finally {
                val wasRunning = running.getAndSet(false)
                closeTunnelSockets()
                if (wasRunning) {
                    DromosState.addLog("[Stopped] Client tunnel closed.")
                    DromosState.updateState("Client Ready • [$activeCode]", false, false, "10.7.0.2")
                }
                releaseWakeLock()
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
        }.start()
    }

    private fun detectActiveIPv4Dns(): List<String> {
        val out = mutableListOf<String>()
        try {
            val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
            val net = cm.activeNetwork ?: return out
            val lp = cm.getLinkProperties(net) ?: return out
            for (addr in lp.dnsServers) {
                if (addr is Inet4Address) {
                    val ip = addr.hostAddress ?: continue
                    if (!ip.startsWith("10.7.0.") && !out.contains(ip)) {
                        out.add(ip)
                    }
                }
            }
        } catch (_: Exception) {}
        return out
    }

    private fun pumpTunBridge(pfd: ParcelFileDescriptor, sock: Socket) {
        val tunIn = FileInputStream(pfd.fileDescriptor)
        val tunOut = FileOutputStream(pfd.fileDescriptor)
        val sockIn = DataInputStream(sock.getInputStream())
        val sockOut = DataOutputStream(sock.getOutputStream())

        // Thread 1: TUN -> Go engine (framed with 2-byte big-endian length)
        val tOut = Thread {
            val buf = ByteArray(2048)
            try {
                while (running.get()) {
                    val n = tunIn.read(buf)
                    if (n <= 0) {
                        if (n < 0) break
                        continue
                    }
                    if ((buf[0].toInt() ushr 4) != 4) continue
                    sockOut.writeShort(n)
                    sockOut.write(buf, 0, n)
                    sockOut.flush()
                }
            } catch (_: Exception) {}
        }
        tOut.start()

        // Thread 2: Go engine -> TUN
        val inBuf = ByteArray(2048)
        try {
            while (running.get()) {
                val pktLen = sockIn.readUnsignedShort()
                if (pktLen <= 0 || pktLen > inBuf.size) {
                    if (pktLen > inBuf.size) sockIn.skipBytes(pktLen)
                    continue
                }
                sockIn.readFully(inBuf, 0, pktLen)
                tunOut.write(inBuf, 0, pktLen)
            }
        } catch (_: Exception) {}
        try { tOut.interrupt() } catch (_: Exception) {}
    }

    private fun streamEngineOutput(proc: Process, role: String) {
        val reader = BufferedReader(InputStreamReader(proc.inputStream))
        var line: String?
        while (reader.readLine().also { line = it } != null) {
            val trimmed = line?.trim() ?: continue
            if (trimmed.isEmpty()) continue
            if (trimmed.startsWith("PAIRING_CODE=")) {
                val c = trimmed.removePrefix("PAIRING_CODE=").trim()
                if (c.length == 6) {
                    activeCode = c
                    DromosState.hostCode = c
                    DromosState.notifyState()
                }
                continue
            }
            if (trimmed.startsWith("CLOUD_PAIRING_TOKEN=") || trimmed.startsWith("VLESS_UUID=")) continue
            if (trimmed.startsWith("TUNNEL_RECONNECTING=")) {
                val msg = trimmed.removePrefix("TUNNEL_RECONNECTING=")
                DromosState.updateState(msg, false, true, "10.7.0.2")
                updateNotification(msg)
                continue
            }

            val isOk = trimmed.contains("READY!") || trimmed.contains("ESTABLISHED") || trimmed.contains("Client connected") || trimmed.contains("iPhone connected")
            val isErr = trimmed.contains("ERROR") || trimmed.contains("failed") || trimmed.contains("Failed")
            DromosState.addLog(trimmed, if (isErr) "err" else if (isOk) "ok" else "")

            if (role == "server") {
                if (trimmed.contains("6-Digit Access Code") && trimmed.contains("active")) {
                    val s = "Host Online • Waiting for client [$activeCode]"
                    DromosState.updateState(s, true, false, "10.7.0.1")
                    updateNotification(s)
                } else if (trimmed.contains("Client connected") || trimmed.contains("iPhone connected")) {
                    val s = "Host Active • Client Connected [$activeCode]"
                    DromosState.updateState(s, true, false, "10.7.0.1")
                    updateNotification(s)
                } else if (trimmed.contains("session ended") || trimmed.contains("disconnected")) {
                    val s = "Host Online • Waiting for client [$activeCode]"
                    DromosState.updateState(s, true, false, "10.7.0.1")
                    updateNotification(s)
                }
            } else {
                if (trimmed.contains("TUNNEL ESTABLISHED")) {
                    val s = "Connected • [$activeCode]"
                    DromosState.updateState(s, true, false, "10.7.0.2")
                    updateNotification(s)
                }
            }
        }
        proc.waitFor()
    }

    private fun closeTunnelSockets() {
        try { bridgeSocket?.close() } catch (_: Exception) {}
        bridgeSocket = null
        try { bridgeServer?.close() } catch (_: Exception) {}
        bridgeServer = null
        try { vpnInterface?.close() } catch (_: Exception) {}
        vpnInterface = null
    }

    private fun stopEverything() {
        running.set(false)
        try {
            engineProcess?.outputStream?.write("STOP\n".toByteArray())
            engineProcess?.outputStream?.flush()
        } catch (_: Exception) {}
        try { engineProcess?.destroy() } catch (_: Exception) {}
        engineProcess = null
        closeTunnelSockets()
        releaseWakeLock()
        val vip = if (DromosState.role == "server") "10.7.0.1" else "10.7.0.2"
        val idle = if (DromosState.role == "server") "Ready to host • [${DromosState.hostCode}]" else if (DromosState.clientCode.length == 6) "Client Ready • [${DromosState.clientCode}]" else "Client Ready • Tap Connect"
        DromosState.updateState(idle, false, false, vip)
    }
}
