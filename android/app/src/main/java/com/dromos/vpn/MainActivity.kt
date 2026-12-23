package com.dromos.vpn

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.VpnService
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.webkit.JavascriptInterface
import android.webkit.WebSettings
import android.webkit.WebView
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import org.json.JSONArray
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL

class MainActivity : AppCompatActivity() {

    private lateinit var webView: WebView
    private val mainHandler = Handler(Looper.getMainLooper())
    private var pendingClientCode = ""

    private val vpnPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult()
    ) { result ->
        if (result.resultCode == Activity.RESULT_OK) {
            launchClientService(pendingClientCode)
        } else {
            DromosState.addLog("[Cancelled] VPN permission was declined.", "err")
            DromosState.updateState("VPN permission required", false, false, "10.7.0.2", true)
        }
    }

    private val notifPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.RequestPermission()
    ) { }

    private val stateListener: () -> Unit = { pushStateToUI() }
    private val logListener: (LogEntry) -> Unit = { entry -> pushLogToUI(entry) }

    private val uptimeTicker = object : Runnable {
        override fun run() {
            if (DromosState.isConnected && DromosState.connectedSinceMs > 0L) {
                val secs = ((System.currentTimeMillis() - DromosState.connectedSinceMs) / 1000L).coerceAtLeast(0L)
                val obj = JSONObject().put("type", "uptime").put("seconds", secs)
                evalJs("window.onNativeMessage && window.onNativeMessage($obj);")
            }
            mainHandler.postDelayed(this, 1000L)
        }
    }

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        DromosState.ensureLoaded(this)

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            if (ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                notifPermissionLauncher.launch(Manifest.permission.POST_NOTIFICATIONS)
            }
        }

        webView = WebView(this).apply {
            setBackgroundColor(0xFF06060B.toInt())
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            settings.cacheMode = WebSettings.LOAD_NO_CACHE
            settings.allowFileAccess = true
            addJavascriptInterface(DromosJsBridge(), "DromosBridge")
        }
        setContentView(webView)

        DromosState.addListener(stateListener)
        DromosState.addLogListener(logListener)
        mainHandler.post(uptimeTicker)

        webView.loadUrl("file:///android_asset/ui.html?form=${BuildConfig.FORM_FACTOR}")
    }

    override fun onDestroy() {
        mainHandler.removeCallbacks(uptimeTicker)
        DromosState.removeListener(stateListener)
        DromosState.removeLogListener(logListener)
        super.onDestroy()
    }

    private fun evalJs(js: String) {
        mainHandler.post {
            try { webView.evaluateJavascript(js, null) } catch (_: Exception) {}
        }
    }

    private fun pushStateToUI() {
        val obj = JSONObject()
            .put("type", "state")
            .put("role", DromosState.role)
            .put("hostCode", DromosState.hostCode)
            .put("clientCode", DromosState.clientCode)
            .put("status", DromosState.statusText)
            .put("connected", DromosState.isConnected)
            .put("connecting", DromosState.isConnecting)
            .put("isErr", DromosState.isErr)
            .put("vip", DromosState.vip)
            .put("connectedSince", DromosState.connectedSinceMs)
        evalJs("window.onNativeMessage && window.onNativeMessage($obj);")
    }

    private fun pushLogToUI(entry: LogEntry) {
        val obj = JSONObject()
            .put("type", "log")
            .put("line", entry.text)
            .put("kind", entry.kind)
        evalJs("window.onNativeMessage && window.onNativeMessage($obj);")
    }

    private fun launchHostService(code: String) {
        val intent = Intent(this, DromosVpnService::class.java)
            .setAction(DromosVpnService.ACTION_START_HOST)
            .putExtra(DromosVpnService.EXTRA_CODE, code)
        ContextCompat.startForegroundService(this, intent)
    }

    private fun launchClientService(code: String) {
        val intent = Intent(this, DromosVpnService::class.java)
            .setAction(DromosVpnService.ACTION_START_CLIENT)
            .putExtra(DromosVpnService.EXTRA_CODE, code)
        ContextCompat.startForegroundService(this, intent)
    }

    private fun stopServiceTunnel() {
        val intent = Intent(this, DromosVpnService::class.java)
            .setAction(DromosVpnService.ACTION_STOP)
        startService(intent)
    }

    inner class DromosJsBridge {
        @JavascriptInterface
        fun ready() {
            DromosState.ensureLoaded(this@MainActivity)
            val logsArr = JSONArray()
            for (l in DromosState.recentLogs()) {
                logsArr.put(JSONObject().put("line", l.text).put("kind", l.kind))
            }
            val initObj = JSONObject()
                .put("type", "init")
                .put("form", BuildConfig.FORM_FACTOR)
                .put("role", DromosState.role)
                .put("hostCode", DromosState.hostCode)
                .put("clientCode", DromosState.clientCode)
                .put("status", DromosState.statusText)
                .put("connected", DromosState.isConnected)
                .put("connecting", DromosState.isConnecting)
                .put("vip", DromosState.vip)
                .put("logs", logsArr)
            evalJs("window.onNativeMessage && window.onNativeMessage($initObj);")
            if (DromosState.recentLogs().isEmpty()) {
                DromosState.addLog("[Dromos VPN Ready] Static 6-Digit Pairing Code + Outbound Cloud WebSocket Relay active.")
            }
        }

        @JavascriptInterface
        fun setRole(newRole: String) {
            if (DromosState.isConnected || DromosState.isConnecting) return
            DromosState.saveRole(this@MainActivity, newRole)
        }

        @JavascriptInterface
        fun saveClientCode(code: String) {
            DromosState.saveClientCode(this@MainActivity, code)
        }

        @JavascriptInterface
        fun toggleConnect(role: String, code: String) {
            if (DromosState.isConnected || DromosState.isConnecting) {
                stopServiceTunnel()
                return
            }
            if (role == "server") {
                launchHostService(DromosState.hostCode)
            } else {
                val clean = code.filter { it.isDigit() }
                if (clean.length != 6) {
                    DromosState.updateState("Enter your host device's 6-digit code.", false, false, "10.7.0.2", true)
                    return
                }
                DromosState.saveClientCode(this@MainActivity, clean)
                pendingClientCode = clean
                mainHandler.post {
                    val prep = VpnService.prepare(this@MainActivity)
                    if (prep != null) {
                        vpnPermissionLauncher.launch(prep)
                    } else {
                        launchClientService(clean)
                    }
                }
            }
        }

        @JavascriptInterface
        fun copyText(text: String) {
            mainHandler.post {
                val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                cm.setPrimaryClip(ClipData.newPlainText("Dromos VPN", text))
            }
        }

        @JavascriptInterface
        fun pasteText() {
            mainHandler.post {
                val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                val clip = cm.primaryClip
                val txt = if (clip != null && clip.itemCount > 0) clip.getItemAt(0).coerceToText(this@MainActivity).toString() else ""
                val obj = JSONObject().put("type", "clipboard").put("text", txt)
                evalJs("window.onNativeMessage && window.onNativeMessage($obj);")
            }
        }

        @JavascriptInterface
        fun clearLogs() {
            DromosState.clearLogs()
        }

        @JavascriptInterface
        fun pingTunnel() {
            val target = if (DromosState.role == "server") "10.7.0.2" else "10.7.0.1"
            DromosState.addLog("[Ping] Testing tunnel peer $target...")
            Thread {
                try {
                    val p = ProcessBuilder("ping", "-c", "2", "-W", "2", target).redirectErrorStream(true).start()
                    val out = p.inputStream.bufferedReader().readText()
                    val rc = p.waitFor()
                    if (rc == 0) {
                        val line = out.lines().firstOrNull { it.contains("time=") } ?: "Reply received"
                        DromosState.addLog("[Ping] OK ($target): ${line.trim()}", "ok")
                    } else {
                        DromosState.addLog("[Ping] No reply from $target (ensure both devices are connected).", "err")
                    }
                } catch (e: Exception) {
                    DromosState.addLog("[Ping] Failed: ${e.message}", "err")
                }
            }.start()
        }

        @JavascriptInterface
        fun checkPublicIP() {
            DromosState.addLog("[IP Check] Querying external public IPv4...")
            Thread {
                for (u in listOf("https://api.ipify.org", "https://icanhazip.com")) {
                    try {
                        val conn = (URL(u).openConnection() as HttpURLConnection).apply {
                            connectTimeout = 4500
                            readTimeout = 4500
                            useCaches = false
                        }
                        if (conn.responseCode == 200) {
                            val ip = conn.inputStream.bufferedReader().readText().trim()
                            if (ip.isNotEmpty()) {
                                DromosState.addLog("[IP Check] Current Public Internet IP: $ip", "ok")
                                val obj = JSONObject().put("type", "publicIP").put("ip", ip)
                                evalJs("window.onNativeMessage && window.onNativeMessage($obj);")
                                return@Thread
                            }
                        }
                    } catch (_: Exception) {}
                }
                DromosState.addLog("[IP Check] Could not reach IP verification service.", "err")
            }.start()
        }
    }
}
