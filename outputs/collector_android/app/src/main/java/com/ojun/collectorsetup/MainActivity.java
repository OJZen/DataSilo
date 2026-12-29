package com.ojun.collectorsetup;

import android.Manifest;
import android.app.AlertDialog;
import android.bluetooth.BluetoothAdapter;
import android.bluetooth.BluetoothDevice;
import android.bluetooth.BluetoothManager;
import android.bluetooth.le.ScanResult;
import android.content.Intent;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.pm.PackageManager;
import android.content.res.ColorStateList;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.graphics.drawable.RippleDrawable;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.os.ParcelUuid;
import android.os.PersistableBundle;
import android.text.InputType;
import android.view.View;
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import androidx.appcompat.app.AppCompatActivity;

import com.espressif.provisioning.ESPConstants;
import com.espressif.provisioning.ESPDevice;
import com.espressif.provisioning.ESPProvisionManager;
import com.espressif.provisioning.WiFiAccessPoint;
import com.espressif.provisioning.listeners.BleScanListener;
import com.espressif.provisioning.listeners.ProvisionListener;
import com.espressif.provisioning.listeners.ResponseListener;
import com.espressif.provisioning.listeners.WiFiScanListener;
import com.journeyapps.barcodescanner.ScanContract;
import com.journeyapps.barcodescanner.ScanOptions;

import org.greenrobot.eventbus.EventBus;
import org.greenrobot.eventbus.Subscribe;
import org.greenrobot.eventbus.ThreadMode;
import org.json.JSONObject;
import org.json.JSONException;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;

public final class MainActivity extends AppCompatActivity {
    static final String RETURN_COLLECTOR_LINK = "return_collector_link";
    static final String COLLECTOR_LINK = "collector_link";
    private static final int BACKGROUND = 0xfff3f6f5;
    private static final int INK = 0xff142d28;
    private static final int MUTED = 0xff506760;
    private static final int TEAL = 0xff105c4c;
    private static final int SECONDARY = 0xffe3f0eb;
    private static final int PERMISSION_BLE = 10;
    private static final int PERMISSION_CAMERA = 11;
    private static final int ENABLE_BLUETOOTH = 12;
    private static final String PREFIX = "PROV_";
    private static final String SETUP_USER = "collector";

    private final Handler handler = new Handler(Looper.getMainLooper());
    private final LinkedHashMap<String, Peer> peers = new LinkedHashMap<>();
    private ESPProvisionManager manager;
    private ESPDevice device;
    private LinearLayout content;
    private String target;
    private String setupCode;
    private Runnable enableAction;
    private Runnable timeout;
    private int operation;
    private boolean scanning;
    private boolean connecting;
    private boolean registering;

    private static final class Peer {
        final BluetoothDevice device;
        final String name;
        final String service;

        Peer(BluetoothDevice device, String name, String service) {
            this.device = device;
            this.name = name;
            this.service = service;
        }
    }

    private final androidx.activity.result.ActivityResultLauncher<ScanOptions> qrScanner =
        registerForActivityResult(new ScanContract(), result -> {
            String payload = result.getContents();
            if (payload == null) return;
            try {
                JSONObject qr = new JSONObject(payload);
                String name = qr.getString("name");
                String code = qr.getString("pop");
                if (!"v1".equals(qr.optString("ver")) || !"ble".equals(qr.optString("transport"))
                        || !SETUP_USER.equals(qr.optString("username")) || qr.optInt("security") != 2
                        || !name.matches("PROV_[0-9A-F]{6}") || !validCode(code)) {
                    throw new JSONException("Unsupported setup QR");
                }
                withBluetooth(() -> beginScan(name, code));
            } catch (JSONException error) {
                home("二维码与这款采集器不匹配。");
            }
        });

    @Override public void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        manager = ESPProvisionManager.getInstance(getApplicationContext());
        EventBus.getDefault().register(this);
        home("");
    }

    @Override protected void onDestroy() {
        EventBus.getDefault().unregister(this);
        cancelConnection();
        super.onDestroy();
    }

    private int dp(int size) {
        return Math.round(size * getResources().getDisplayMetrics().density);
    }

    private void page(String title, String subtitle) {
        ScrollView scroll = new ScrollView(this);
        scroll.setFillViewport(true);
        scroll.setBackgroundColor(BACKGROUND);
        content = new LinearLayout(this);
        content.setOrientation(LinearLayout.VERTICAL);
        content.setPadding(dp(24), dp(36), dp(24), dp(24));
        scroll.addView(content);
        setContentView(scroll);
        TextView heading = label(title, 30, INK);
        heading.setTypeface(Typeface.create("sans-serif-medium", Typeface.NORMAL));
        add(heading, 0);
        if (!subtitle.isEmpty()) add(label(subtitle, 15, MUTED), 12);
    }

    private TextView label(String value, int sp, int color) {
        TextView text = new TextView(this);
        text.setText(value);
        text.setTextSize(sp);
        text.setTextColor(color);
        text.setLineSpacing(dp(3), 1);
        return text;
    }

    private void add(View view, int marginTop) {
        LinearLayout.LayoutParams layout = new LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT);
        layout.topMargin = dp(marginTop);
        content.addView(view, layout);
    }

    private void button(String text, boolean primary, Runnable tap) {
        GradientDrawable bg = new GradientDrawable();
        bg.setCornerRadius(dp(14));
        bg.setColor(primary ? TEAL : SECONDARY);
        Button button = new Button(this);
        button.setAllCaps(false);
        button.setText(text);
        button.setTextSize(16);
        button.setMinHeight(dp(50));
        button.setTextColor(primary ? Color.WHITE : INK);
        button.setBackground(new RippleDrawable(ColorStateList.valueOf(0x220D6B5D), bg, null));
        button.setOnClickListener(view -> tap.run());
        add(button, 12);
    }

    private void home(String status) {
        cancelConnection();
        page("采集器配网", "通过蓝牙让 ESP32-C3 加入 2.4 GHz Wi-Fi。");
        if (!status.isEmpty()) add(label(status, 15, INK), 18);
        button("扫描配网二维码", true, this::askCamera);
        button("搜索附近的采集器", false, () -> withBluetooth(() -> beginScan(null, null)));
        add(label("在电脑端打开本机配网二维码，或用 USB 串口显示的配网码手动添加。", 14, MUTED), 22);
    }

    private void cancelConnection() {
        ++operation;
        connecting = false;
        registering = false;
        clearTimeout();
        if (manager == null) return;
        if (scanning) {
            scanning = false;
            manager.stopBleScan();
        }
        if (device != null) {
            ESPDevice old = device;
            device = null;
            old.disconnectDevice();
        }
        setupCode = null;
    }

    private void clearTimeout() {
        if (timeout != null) handler.removeCallbacks(timeout);
        timeout = null;
    }

    private void expire(int attempt, long millis, String message) {
        clearTimeout();
        timeout = () -> {
            if (operation == attempt) home(message);
        };
        handler.postDelayed(timeout, millis);
    }

    private void askCamera() {
        if (checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.CAMERA}, PERMISSION_CAMERA);
        } else {
            startQr();
        }
    }

    private void startQr() {
        ScanOptions options = new ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE)
            .setPrompt("将采集器的配网二维码放入取景框").setBeepEnabled(false)
            .setOrientationLocked(false);
        qrScanner.launch(options);
    }

    private String[] bluetoothPermissions() {
        if (Build.VERSION.SDK_INT >= 31) {
            return new String[]{Manifest.permission.BLUETOOTH_SCAN, Manifest.permission.BLUETOOTH_CONNECT};
        }
        return new String[]{Manifest.permission.ACCESS_FINE_LOCATION};
    }

    private void withBluetooth(Runnable action) {
        enableAction = action;
        for (String permission : bluetoothPermissions()) {
            if (checkSelfPermission(permission) != PackageManager.PERMISSION_GRANTED) {
                requestPermissions(bluetoothPermissions(), PERMISSION_BLE);
                return;
            }
        }
        checkBluetoothEnabled();
    }

    private void checkBluetoothEnabled() {
        BluetoothManager bt = getSystemService(BluetoothManager.class);
        BluetoothAdapter adapter = bt == null ? null : bt.getAdapter();
        if (adapter == null) {
            home("这台手机没有可用的蓝牙适配器。");
            return;
        }
        if (!adapter.isEnabled()) {
            startActivityForResult(new Intent(BluetoothAdapter.ACTION_REQUEST_ENABLE), ENABLE_BLUETOOTH);
            return;
        }
        Runnable action = enableAction;
        enableAction = null;
        if (action != null) action.run();
    }

    @Override public void onRequestPermissionsResult(int requestCode, String[] permissions, int[] results) {
        super.onRequestPermissionsResult(requestCode, permissions, results);
        if (results.length == 0) return;
        for (int result : results) {
            if (result != PackageManager.PERMISSION_GRANTED) {
                home(requestCode == PERMISSION_CAMERA ? "可以用配网码手动添加设备。" : "搜索采集器需要蓝牙扫描权限。");
                return;
            }
        }
        if (requestCode == PERMISSION_BLE) checkBluetoothEnabled();
        if (requestCode == PERMISSION_CAMERA) startQr();
    }

    @Override protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        super.onActivityResult(requestCode, resultCode, data);
        if (requestCode != ENABLE_BLUETOOTH) return;
        if (resultCode == RESULT_OK) checkBluetoothEnabled();
        else home("请开启蓝牙再搜索采集器。");
    }

    private void beginScan(String name, String code) {
        cancelConnection();
        target = name;
        setupCode = code;
        peers.clear();
        scanning = true;
        int attempt = operation;
        page("正在搜索", name == null ? "请让手机靠近采集器。" : "正在寻找 " + name);
        button("取消", false, () -> home(""));
        expire(attempt, 16000, "搜索超时。请确认 ESP 正在等待配网。");
        manager.searchBleEspDevices(name == null ? PREFIX : name, new BleScanListener() {
            @Override public void scanStartFailed() {
                runOnUiThread(() -> scanFailed(attempt));
            }

            @Override public void onPeripheralFound(BluetoothDevice peripheral, ScanResult result) {
                runOnUiThread(() -> {
                    if (attempt != operation || !scanning || result.getScanRecord() == null) return;
                    String found = result.getScanRecord().getDeviceName();
                    List<ParcelUuid> services = result.getScanRecord().getServiceUuids();
                    if (found == null || !found.startsWith(PREFIX) || services == null || services.isEmpty()) return;
                    Peer peer = new Peer(peripheral, found, services.get(0).getUuid().toString());
                    if (target == null) {
                        peers.put(peripheral.getAddress(), peer);
                    } else if (target.equals(found)) {
                        connect(peer, setupCode);
                    }
                });
            }

            @Override public void scanCompleted() {
                runOnUiThread(() -> {
                    if (attempt != operation || !scanning) return;
                    scanning = false;
                    clearTimeout();
                    if (peers.isEmpty()) {
                        home("附近没有正在配网的采集器。请确认 ESP 已上电并在配网窗口内。");
                        return;
                    }
                    page("选择采集器", "核对 USB 串口显示的设备名。");
                    for (Peer peer : peers.values()) button(peer.name, true, () -> askSetupCode(peer));
                    button("重新搜索", false, () -> beginScan(null, null));
                    button("返回", false, () -> home(""));
                });
            }

            @Override public void onFailure(Exception error) {
                runOnUiThread(() -> scanFailed(attempt));
            }
        });
    }

    private void scanFailed(int attempt) {
        if (operation == attempt && scanning) home("蓝牙搜索失败，请检查权限和蓝牙状态后重试。");
    }

    private static boolean validCode(String code) {
        return code.matches("[0-9a-f]{16}");
    }

    private EditText input(String hint, boolean secret) {
        EditText field = new EditText(this);
        field.setSingleLine(true);
        field.setTextSize(17);
        field.setHint(hint);
        field.setInputType(InputType.TYPE_CLASS_TEXT | (secret
            ? InputType.TYPE_TEXT_VARIATION_PASSWORD : InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS));
        field.setSaveEnabled(false);
        if (Build.VERSION.SDK_INT >= 26) field.setImportantForAutofill(View.IMPORTANT_FOR_AUTOFILL_NO);
        return field;
    }

    private void askSetupCode(Peer peer) {
        page("输入配网码", peer.name + " · 配网码来自设备的 USB 串口");
        EditText field = input("16 位配网码", true);
        add(field, 20);
        button("连接采集器", true, () -> {
            String code = field.getText().toString().trim().toLowerCase(java.util.Locale.ROOT);
            if (!validCode(code)) {
                field.setError("请输入 16 位十六进制配网码");
                return;
            }
            field.setText("");
            connect(peer, code);
        });
        button("返回", false, () -> home(""));
    }

    private void connect(Peer peer, String code) {
        cancelConnection();
        page("正在连接采集器", peer.name);
        button("取消", false, () -> home(""));
        connecting = true;
        device = manager.createESPDevice(ESPConstants.TransportType.TRANSPORT_BLE, ESPConstants.SecurityType.SECURITY_2);
        device.setDeviceName(peer.name);
        device.setUserName(SETUP_USER);
        device.setProofOfPossession(code);
        expire(operation, 22000, "连接超时，请重新搜索设备。");
        device.connectBLEDevice(peer.device, peer.service);
    }

    @Subscribe(threadMode = ThreadMode.MAIN)
    public void connectionChanged(com.espressif.provisioning.DeviceConnectionEvent event) {
        if (device == null) return;
        int type = event.getEventType();
        if (type == ESPConstants.EVENT_DEVICE_CONNECTED && connecting) {
            connecting = false;
            clearTimeout();
            if (device.getSecurityType() != ESPConstants.SecurityType.SECURITY_2) {
                home("设备没有提供所需的加密配网会话。");
                return;
            }
            scanNetworks();
        } else if (type == ESPConstants.EVENT_DEVICE_CONNECTION_FAILED ||
                   (type == ESPConstants.EVENT_DEVICE_DISCONNECTED && !registering)) {
            home("蓝牙连接中断，请重新连接后再试。");
        }
    }

    private void scanNetworks() {
        int attempt = ++operation;
        page("扫描 Wi-Fi", "正在读取 ESP 实际能收到的 2.4 GHz 网络。");
        button("取消", false, () -> home(""));
        expire(attempt, 26000, "Wi-Fi 扫描超时。请检查配网码后重试。");
        device.scanNetworks(new WiFiScanListener() {
            @Override public void onWifiListReceived(ArrayList<WiFiAccessPoint> networks) {
                runOnUiThread(() -> {
                    if (operation != attempt || device == null) return;
                    clearTimeout();
                    page("选择 Wi-Fi", "网络列表由采集器扫描。");
                    button("读取采集器连接码", false, () -> readCollectorLink(false));
                    networks.sort(Comparator.comparingInt(WiFiAccessPoint::getRssi).reversed());
                    LinkedHashMap<String, WiFiAccessPoint> unique = new LinkedHashMap<>();
                    for (WiFiAccessPoint network : networks) {
                        String name = network.getWifiName();
                        if (name != null && !name.isEmpty()) unique.putIfAbsent(name, network);
                    }
                    for (WiFiAccessPoint network : unique.values()) {
                        button(network.getWifiName() + "   " + network.getRssi() + " dBm",
                               false, () -> wifiForm(network.getWifiName(), ""));
                    }
                    button("手动输入网络名", true, () -> wifiForm("", ""));
                    button("重新扫描 Wi-Fi", false, MainActivity.this::scanNetworks);
                    button("取消", false, () -> home(""));
                });
            }

            @Override public void onWiFiScanFailed(Exception error) {
                runOnUiThread(() -> {
                    if (operation == attempt) home("无法读取 Wi-Fi 列表。请核对配网码后重试。");
                });
            }
        });
    }

    private void wifiForm(String currentName, String status) {
        page(supportsWifiStore() ? "添加 Wi-Fi" : "连接 Wi-Fi",
             status.isEmpty() ? "填写此网络在 2.4 GHz 上的连接信息。" : status);
        EditText ssid = input("网络名", false);
        ssid.setText(currentName);
        EditText password = input("Wi-Fi 密码", true);
        add(ssid, 24);
        add(password, 10);
        button("开始配网", true, () -> {
            String name = ssid.getText().toString();
            String secret = password.getText().toString();
            int nameBytes = name.getBytes(StandardCharsets.UTF_8).length;
            int passwordBytes = secret.getBytes(StandardCharsets.UTF_8).length;
            if (nameBytes == 0 || nameBytes > 32) {
                ssid.setError("网络名需要 1–32 个 UTF-8 字节");
                return;
            }
            if (passwordBytes != 0 &&
                    (passwordBytes < 8 || passwordBytes > 63) && !secret.matches("[0-9A-Fa-f]{64}")) {
                password.setError("密码至少 8 字节。开放网络可留空");
                return;
            }
            password.setText("");
            provision(name, secret);
        });
        button("返回网络列表", false, this::scanNetworks);
        button("取消", false, () -> home(""));
    }

    private boolean supportsWifiStore() {
        if (device == null || device.getVersionInfo() == null) return false;
        try {
            JSONObject store = new JSONObject(device.getVersionInfo()).optJSONObject("wifi_store");
            return store != null && "1".equals(store.optString("ver"));
        } catch (JSONException error) {
            return false;
        }
    }

    private void provision(String ssid, String password) {
        int attempt = ++operation;
        boolean multi = supportsWifiStore();
        registering = true;
        page("正在配网", "采集器正在连接 " + ssid + " 并获取地址。");
        button("取消", false, () -> home(""));
        expire(attempt, 60000, "未收到入网结果。可重新搜索，或查看设备 USB 串口确认状态。");

        String now = Long.toString(System.currentTimeMillis() / 1000);
        byte[] request = (multi ? now + "\n" + ssid : now).getBytes(StandardCharsets.UTF_8);
        device.sendDataToCustomEndPoint("clock", request, new ResponseListener() {
            @Override public void onSuccess(byte[] response) {
                runOnUiThread(() -> {
                    if (operation != attempt || device == null) return;
                    if (multi) {
                        String result = response == null ? "" : new String(response, StandardCharsets.US_ASCII);
                        if ("full".equals(result)) {
                            clearTimeout();
                            registering = false;
                            wifiForm(ssid, "已保存 8 个 Wi-Fi。选择已保存的网络可更新密码。");
                            return;
                        }
                        if (!"ok".equals(result)) {
                            home("设备未确认这个 Wi-Fi 可以保存。");
                            return;
                        }
                    }
                    submitWifi(attempt, ssid, password, multi);
                });
            }

            @Override public void onFailure(Exception error) {
                runOnUiThread(() -> {
                    if (operation == attempt) home("未能建立加密配网会话，请重新连接。");
                });
            }
        });
    }

    private void submitWifi(int attempt, String ssid, String password, boolean multi) {
        device.provision(ssid, password, new ProvisionListener() {
            @Override public void createSessionFailed(Exception error) { failed("配网会话已中断。"); }
            @Override public void wifiConfigSent() {}
            @Override public void wifiConfigFailed(Exception error) { failed("发送 Wi-Fi 配置失败。"); }
            @Override public void wifiConfigApplied() {}
            @Override public void wifiConfigApplyFailed(Exception error) { failed("ESP 未能应用 Wi-Fi 配置。"); }

            @Override public void provisioningFailedFromDevice(ESPConstants.ProvisionFailureReason reason) {
                runOnUiThread(() -> {
                    if (operation != attempt || device == null) return;
                    String message = reason == ESPConstants.ProvisionFailureReason.AUTH_FAILED
                        ? "Wi-Fi 认证失败。请核对密码后重试。" : "未能接入该网络。请确认 2.4 GHz Wi-Fi 可用。";
                    device.resetWifiStatus(new ResponseListener() {
                        @Override public void onSuccess(byte[] response) {
                            runOnUiThread(() -> {
                                if (operation != attempt) return;
                                clearTimeout();
                                registering = false;
                                wifiForm(ssid, message);
                            });
                        }
                        @Override public void onFailure(Exception error) { failed(message); }
                    });
                });
            }

            @Override public void deviceProvisioningSuccess() {
                runOnUiThread(() -> {
                    if (operation != attempt || device == null) return;
                    if (multi) {
                        expire(attempt, 10000, "Wi-Fi 已连接，保存状态未确认。可查看设备日志。");
                        handler.postDelayed(() -> confirmSavedWifi(attempt, ssid), 200);
                    } else {
                        showWifiComplete(ssid, null);
                    }
                });
            }

            @Override public void onProvisioningFailed(Exception error) { failed("ESP 未返回成功状态。"); }

            private void failed(String message) {
                runOnUiThread(() -> {
                    if (operation == attempt) home(message + " 请重新连接后重试。");
                });
            }
        });
    }

    private void confirmSavedWifi(int attempt, String ssid) {
        if (operation != attempt || device == null) return;
        device.sendDataToCustomEndPoint("wifi-result", "status".getBytes(StandardCharsets.US_ASCII), new ResponseListener() {
            @Override public void onSuccess(byte[] response) {
                runOnUiThread(() -> {
                    if (operation != attempt || device == null) return;
                    String result = response == null ? "" : new String(response, StandardCharsets.US_ASCII);
                    if (result.matches("saved [1-8]")) {
                        showWifiComplete(ssid, result.substring(6));
                    } else if ("pending".equals(result)) {
                        handler.postDelayed(() -> confirmSavedWifi(attempt, ssid), 300);
                    } else if ("full".equals(result) || "failed".equals(result)) {
                        home("设备未能保存该 Wi-Fi。可查看设备日志。");
                    } else {
                        home("Wi-Fi 已连接，保存状态未确认。可查看设备日志。");
                    }
                });
            }

            @Override public void onFailure(Exception error) {
                runOnUiThread(() -> {
                    if (operation == attempt) home("Wi-Fi 已连接，保存状态未确认。可查看设备日志。");
                });
            }
        });
    }

    private void showWifiComplete(String ssid, String saved) {
        if (saved != null && device != null) {
            final int attempt = ++operation;
            clearTimeout();
            page("Wi-Fi 已保存", "正在读取采集器连接码。");
            handler.postDelayed(() -> {
                if (operation == attempt) finishWifi(ssid, saved, null);
            }, 6500);
            askCollectorLink("info", code -> {
                if (operation == attempt) finishWifi(ssid, saved, code);
            });
            return;
        }
        finishWifi(ssid, saved, null);
    }

    private void finishWifi(String ssid, String saved, JSONObject code) {
        cancelConnection();
        if (saved != null) {
            page("Wi-Fi 已保存", ssid + " · " + saved + "/8");
            if (code != null) showCollectorLink(code);
            button("返回配网", true, () -> home(""));
        } else {
            page("配网完成", "采集器已连上 " + ssid + "。");
            button("添加另一台采集器", true, () -> home(""));
        }
    }

    private void readCollectorLink(boolean reset) {
        if (device == null) return;
        int attempt = ++operation;
        page("读取采集器连接码", "");
        expire(attempt, 8500, "读取连接码超时，请重新打开采集器的 BLE 配网。");
        askCollectorLink(reset ? "reset" : "info", code -> {
            if (operation != attempt) return;
            clearTimeout();
            if (code == null) {
                home("未读取到连接码，请检查采集器是否已更新为 Wi-Fi 采集固件。");
                return;
            }
            page("采集器连接码", getIntent().getBooleanExtra(RETURN_COLLECTOR_LINK, false) ? "" : "在网关设备管理中粘贴此连接码。");
            showCollectorLink(code);
            if (code.optBoolean("bound")) {
                button("解除网关绑定", false, () -> new AlertDialog.Builder(this).setTitle("解除当前网关绑定")
                        .setMessage("确认后会生成新的采集器连接码。")
                        .setPositiveButton("解除绑定", (dialog, which) -> readCollectorLink(true))
                        .setNegativeButton("取消", null).show());
            }
            button("返回", false, () -> home(""));
        });
    }

    private void askCollectorLink(String action, java.util.function.Consumer<JSONObject> received) {
        device.sendDataToCustomEndPoint("collector-link", action.getBytes(StandardCharsets.US_ASCII), new ResponseListener() {
            @Override public void onSuccess(byte[] response) {
                JSONObject code = null;
                if (response != null && response.length <= 1024) {
                    try {
                        JSONObject value = new JSONObject(new String(response, StandardCharsets.UTF_8));
                        if ("esp-collector".equals(value.optString("type")) && value.optInt("v") == 1) code = value;
                    } catch (JSONException ignored) { }
                }
                JSONObject result = code;
                runOnUiThread(() -> received.accept(result));
            }

            @Override public void onFailure(Exception error) {
                runOnUiThread(() -> received.accept(null));
            }
        });
    }

    private void showCollectorLink(JSONObject code) {
        String endpoint = code.optString("endpoint");
        add(label(code.optString("device_id") + (endpoint.isEmpty() ? "" : " · " + endpoint),
                14, MUTED), 14);
        if (getIntent().getBooleanExtra(RETURN_COLLECTOR_LINK, false)) {
            button("继续绑定网关", true, () -> {
                cancelConnection();
                setResult(RESULT_OK, new Intent().putExtra(COLLECTOR_LINK, code.toString()));
                finish();
            });
            return;
        }
        button("复制采集器连接码", true, () -> {
            ClipboardManager clipboard = getSystemService(ClipboardManager.class);
            if (clipboard == null) return;
            ClipData clip = ClipData.newPlainText("采集器连接码", code.toString());
            PersistableBundle extras = new PersistableBundle();
            extras.putBoolean("android.content.extra.IS_SENSITIVE", true);
            clip.getDescription().setExtras(extras);
            clipboard.setPrimaryClip(clip);
            Toast.makeText(this, "采集器连接码已复制", Toast.LENGTH_SHORT).show();
        });
    }
}
