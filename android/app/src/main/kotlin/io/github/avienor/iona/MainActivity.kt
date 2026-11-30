package io.github.avienor.iona

import android.Manifest
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Button
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import androidx.lifecycle.viewmodel.compose.viewModel

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            IonaTheme {
                // From Android 17, an app reaches the local network, where
                // Iona's computer is, only with this permission.
                if (Build.VERSION.SDK_INT < 37) {
                    Chat()
                } else {
                    WithLocalNetwork { Chat() }
                }
            }
        }
    }

    @Composable
    private fun WithLocalNetwork(content: @Composable () -> Unit) {
        val permission = Manifest.permission.ACCESS_LOCAL_NETWORK
        var allowed by remember { mutableStateOf(checkSelfPermission(permission) == PackageManager.PERMISSION_GRANTED) }
        val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { allowed = it }
        if (allowed) {
            content()
            return
        }
        LaunchedEffect(Unit) { ask.launch(permission) }
        Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
            Column(
                Modifier.padding(32.dp),
                verticalArrangement = Arrangement.Center,
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                Text("Iona runs on your computer. To reach it, the app needs access to your local network.")
                Button(onClick = { ask.launch(permission) }, Modifier.padding(top = 16.dp)) { Text("Allow") }
            }
        }
    }
}

@Composable
private fun Chat() {
    val iona: Iona = viewModel()
    val screen by iona.screen.collectAsState()
    ChatScreen(screen, onSend = iona::send, onAbort = iona::abort)
}
