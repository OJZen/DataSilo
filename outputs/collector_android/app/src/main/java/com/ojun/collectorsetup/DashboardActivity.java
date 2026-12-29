package com.ojun.collectorsetup;

import android.content.Intent;
import android.content.res.ColorStateList;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.graphics.drawable.RippleDrawable;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.text.InputFilter;
import android.text.InputType;
import android.text.TextUtils;
import android.util.Log;
import android.view.Gravity;
import android.view.View;
import android.widget.Button;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.HorizontalScrollView;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

import androidx.activity.OnBackPressedCallback;
import androidx.activity.result.ActivityResultLauncher;
import androidx.activity.result.contract.ActivityResultContracts;
import androidx.appcompat.app.AlertDialog;
import androidx.appcompat.app.AppCompatActivity;

import com.journeyapps.barcodescanner.ScanContract;
import com.journeyapps.barcodescanner.ScanOptions;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.text.SimpleDateFormat;
import java.util.ArrayList;
import java.util.Date;
import java.util.EnumMap;
import java.util.HashSet;
import java.util.Locale;
import java.util.Set;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

public final class DashboardActivity extends AppCompatActivity {
    private static final int BG = 0xfff3f6f5, INK = 0xff142d28, MUTED = 0xff506760;
    private static final int ACCENT = 0xff105c4c, SOFT = 0xffe3f0eb, BORDER = 0xffdce7e3;
    private static final int HERO = 0xff123d34, ON_HERO = 0xffcbe4d9, LIVE_HERO = 0xffb0edce;
    private static final int WARNING_BG = 0xfffff3e2;
    private static final String[] WINDOWS = {"15m", "1h", "24h"};
    private static final String[] WINDOW_NAMES = {"15 分钟", "1 小时", "24 小时"};
    private static final int POLL_MS = 5000;
    private static final int HISTORY_MS = 15000;
    private static final int COLLECTION_MS = 30000;
    private static final int ALERTS_MS = 12000;

    private enum Screen { MONITOR, DEVICES, ALERTS }

    private static final class NavigationTab {
        final LinearLayout target;
        final ImageView icon;
        final TextView title;

        NavigationTab(LinearLayout target, ImageView icon, TextView title) {
            this.target = target;
            this.icon = icon;
            this.title = title;
        }
    }

    private final Handler ui = new Handler(Looper.getMainLooper());
    private final ExecutorService network = Executors.newSingleThreadExecutor();
    private final ExecutorService historyNetwork = Executors.newSingleThreadExecutor();
    private final Runnable poll = this::refresh;
    private final OnBackPressedCallback backToMonitor = new OnBackPressedCallback(false) {
        @Override public void handleOnBackPressed() {
            if (screen == Screen.DEVICES && adding) finishSetup();
            else selectScreen(Screen.MONITOR);
        }
    };
    private final SimpleDateFormat clock = new SimpleDateFormat("HH:mm:ss", Locale.getDefault());
    private final SimpleDateFormat fullClock = new SimpleDateFormat("MM-dd HH:mm:ss", Locale.getDefault());
    private final ActivityResultLauncher<ScanOptions> scanner = registerForActivityResult(
            new ScanContract(), result -> {
                if (result.getContents() != null) pair(result.getContents());
            });
    private final ActivityResultLauncher<Intent> provisioning = registerForActivityResult(
            new ActivityResultContracts.StartActivityForResult(), result -> {
                if (result.getResultCode() == RESULT_OK && result.getData() != null) {
                    pendingCollector = result.getData().getStringExtra(MainActivity.COLLECTOR_LINK);
                    openPendingCollector();
                }
            });

    private GatewaySession session;
    private GatewayClient gateway;
    private ScrollView scroll;
    private LinearLayout body;
    private LinearLayout navigation;
    private final EnumMap<Screen, NavigationTab> tabs = new EnumMap<>(Screen.class);
    private Button gatewayButton;
    private View trendPanel;
    private Screen screen = Screen.MONITOR;
    private JSONObject overview, references, history, collection;
    private JSONArray alerts;
    private String alertsError = "";
    private long alertsReadAt;
    private boolean loadingAlerts;
    private String deviceId = "", sensorId = "", error = "", historyError = "";
    private AirMetric metric = AirMetric.PM25;
    private int window, selectionVersion;
    private boolean active, fetching, loadingHistory, pairing;
    private boolean adding;
    private final Set<String> previouslyAdded = new HashSet<>();
    private String setupDevice = "";
    private String pendingCollector;
    private String historyPath = "";
    private long historyReadAt;
    private long collectionReadAt;
    private long overviewReceivedAt;

    @Override protected void onCreate(Bundle state) {
        super.onCreate(state);
        session = new GatewaySession(this);
        if (state != null) {
            deviceId = state.getString("device", "");
            sensorId = state.getString("sensor", "");
            metric = AirMetric.valueOf(state.getString("metric", AirMetric.PM25.name()));
            window = state.getInt("range");
            adding = state.getBoolean("adding");
            screen = Screen.valueOf(state.getString("screen", Screen.MONITOR.name()));
            setupDevice = state.getString("setupDevice", "");
            ArrayList<String> previous = state.getStringArrayList("previouslyAdded");
            if (previous != null) previouslyAdded.addAll(previous);
        }
        getOnBackPressedDispatcher().addCallback(this, backToMonitor);
        createScreen();
        pairing = true;
        render();
        network.execute(() -> {
            GatewayClient stored = null;
            try {
                String code = session.read();
                if (code != null) stored = GatewayClient.fromPairing(code);
            } catch (Exception ignored) {
                onUi(() -> error = "已保存的连接无法打开，请重新扫码");
            }
            GatewayClient restored = stored;
            onUi(() -> {
                if (isDestroyed()) return;
                pairing = false;
                gateway = restored;
                render();
                refresh();
                openPendingCollector();
            });
        });
    }

    @Override protected void onSaveInstanceState(Bundle state) {
        state.putString("device", deviceId);
        state.putString("sensor", sensorId);
        state.putString("metric", metric.name());
        state.putInt("range", window);
        state.putBoolean("adding", adding);
        state.putString("screen", screen.name());
        state.putString("setupDevice", setupDevice);
        state.putStringArrayList("previouslyAdded", new ArrayList<>(previouslyAdded));
        super.onSaveInstanceState(state);
    }

    @Override protected void onResume() {
        super.onResume();
        active = true;
        refresh();
        openPendingCollector();
    }

    @Override protected void onPause() {
        active = false;
        ui.removeCallbacks(poll);
        super.onPause();
    }

    @Override protected void onDestroy() {
        network.shutdownNow();
        historyNetwork.shutdownNow();
        super.onDestroy();
    }

    private void onUi(Runnable action) {
        ui.post(() -> { if (!isDestroyed()) action.run(); });
    }

    private void refresh() {
        ui.removeCallbacks(poll);
        if (!active || gateway == null || pairing || fetching) return;
        fetching = true;
        GatewayClient client = gateway;
        network.execute(() -> {
            JSONObject data = null;
            String failure = "";
            try {
                String previous = client.pairingCode();
                data = client.overview();
                String verified = client.pairingCode();
                if (!verified.equals(previous)) rememberGatewayAddress(previous, verified);
            } catch (Exception e) {
                failure = connectionMessage(e);
            }
            JSONObject result = data;
            String issue = failure;
            onUi(() -> {
                fetching = false;
                if (gateway != client || pairing) return;
                if (!error.isEmpty() && result != null) historyReadAt = collectionReadAt = alertsReadAt = 0;
                error = issue;
                if (result != null) {
                    overview = result;
                    overviewReceivedAt = SystemClock.elapsedRealtime();
                }
                render();
                refreshVisible();
                if (active) ui.postDelayed(poll, POLL_MS);
            });
        });
    }

    private void rememberGatewayAddress(String previous, String verified) {
        try {
            session.replaceIfCurrent(previous, verified);
        } catch (Exception error) {
            Log.w("CollectorGateway", "Could not save the verified gateway address", error);
        }
    }

    private void refreshVisible() {
        if (screen == Screen.ALERTS) refreshAlerts(false);
        else refreshHistory();
    }

    private void refreshHistory() {
        if (!active || gateway == null || overview == null || pairing || loadingHistory || !error.isEmpty() || screen == Screen.ALERTS) return;
        GatewayClient client = gateway;
        JSONArray devices = overview.optJSONArray("devices");
        boolean setup = screen == Screen.DEVICES && adding;
        JSONObject current = setup ? setupTarget(devices, previouslyAdded, setupDevice) : pick(devices, deviceId);
        String device = id(current);
        String sensor = id(pick(arrayIn(current, "sensors"), setup ? "" : sensorId));
        boolean hasSensor = !device.isEmpty() && !sensor.isEmpty();
        String devicePath = "/devices/" + Uri.encode(device);
        String path = hasSensor && screen == Screen.MONITOR ? devicePath + "/samples?range=" + WINDOWS[window] +
                "&metric=" + metric.id + "&sensor=" + Uri.encode(sensor) : "";
        long now = SystemClock.elapsedRealtime();
        boolean plotDue = !path.isEmpty() && (!path.equals(historyPath) || historyReadAt == 0 || now - historyReadAt >= HISTORY_MS);
        boolean reportDue = hasSensor && (!isReportFor(collection, device, sensor) ||
                collectionReadAt == 0 || now - collectionReadAt >= COLLECTION_MS);
        boolean needReferences = references == null;
        if (!plotDue && !reportDue && !needReferences) return;

        loadingHistory = true;
        int revision = selectionVersion;
        historyNetwork.execute(() -> {
            JSONObject refs = null, plot = null, report = null;
            if (needReferences) {
                try { refs = client.get("/references").optJSONObject("metrics"); }
                catch (Exception ignored) { /* Retry on a later refresh. */ }
            }
            if (plotDue) {
                try { plot = client.get(path); }
                catch (Exception ignored) { /* Keep the previous chart during a retry. */ }
            }
            if (reportDue) {
                try { report = client.get(devicePath + "/collection?sensor=" + Uri.encode(sensor)); }
                catch (Exception ignored) { /* Keep the previous report during a retry. */ }
            }
            JSONObject criteria = refs, chart = plot, observedReport = report;
            onUi(() -> {
                loadingHistory = false;
                if (gateway != client || pairing) {
                    refreshVisible();
                    return;
                }
                if (criteria != null) references = criteria;
                if (revision != selectionVersion || !setup && (!device.equals(deviceId) || !sensor.equals(sensorId))) {
                    refreshVisible();
                    return;
                }
                if (plotDue) {
                    if (chart != null || !path.equals(historyPath)) history = chart;
                    historyPath = path;
                    historyReadAt = SystemClock.elapsedRealtime();
                    historyError = chart == null && history == null ? "趋势暂时无法读取" : "";
                }
                if (observedReport != null) {
                    collection = observedReport;
                    collectionReadAt = SystemClock.elapsedRealtime();
                }
                render();
            });
        });
    }

    private void pair(String raw) {
        if (pairing) return;
        pairing = true;
        error = "";
        ui.removeCallbacks(poll);
        render();
        network.execute(() -> {
            GatewayClient client = null;
            JSONObject first = null;
            String failure = "";
            try {
                client = GatewayClient.fromPairing(raw.trim());
                first = client.overview();
                session.save(client.pairingCode());
            } catch (Exception e) {
                failure = client == null ? "连接码无效或已过期，请从网关重新获取" : connectionMessage(e);
            }
            GatewayClient candidate = client;
            JSONObject data = first;
            String issue = failure;
            onUi(() -> {
                pairing = false;
                error = issue;
                if (issue.isEmpty()) {
                    gateway = candidate;
                    overview = data;
                    overviewReceivedAt = SystemClock.elapsedRealtime();
                    history = references = collection = null;
                    alerts = null;
                    alertsError = "";
                    historyPath = historyError = "";
                    historyReadAt = collectionReadAt = alertsReadAt = 0;
                    deviceId = sensorId = "";
                    adding = false;
                    JSONArray devices = data.optJSONArray("devices");
                    screen = devices == null || devices.length() == 0 ? Screen.DEVICES : Screen.MONITOR;
                    setupDevice = "";
                    previouslyAdded.clear();
                }
                render();
                if (issue.isEmpty() || gateway == null) refresh();
                else if (active) ui.postDelayed(poll, POLL_MS);
            });
        });
    }

    private static String connectionMessage(Exception error) {
        String message = error.getMessage();
        if (message != null && (message.startsWith("网关") || message.startsWith("保存连接"))) return message;
        return "暂时连不上网关，请检查手机与网关是否在同一局域网";
    }

    private void scan() {
        if (!pairing) scanner.launch(new ScanOptions().setDesiredBarcodeFormats(ScanOptions.QR_CODE)
                .setPrompt("扫描网关网页上的连接二维码").setBeepEnabled(false).setOrientationLocked(false));
    }

    private void paste() {
        if (pairing) return;
        EditText input = new EditText(this);
        input.setHint("粘贴网关生成的连接码");
        input.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_MULTI_LINE |
                InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS);
        input.setMaxLines(4);
        input.setImportantForAutofill(View.IMPORTANT_FOR_AUTOFILL_NO);
        FrameLayout field = new FrameLayout(this);
        field.setPadding(dp(22), dp(8), dp(22), 0);
        field.addView(input, new FrameLayout.LayoutParams(-1, -2));
        new AlertDialog.Builder(this).setTitle("粘贴连接码").setView(field)
                .setPositiveButton("连接", (dialog, which) -> pair(input.getText().toString()))
                .setNegativeButton("取消", null).show();
    }

    private void settings() {
        if (pairing) return;
        if (gateway == null) {
            scan();
            return;
        }
        new AlertDialog.Builder(this).setTitle("当前网关").setMessage(gateway.address())
                .setPositiveButton("重新扫码", (dialog, which) -> scan())
                .setNeutralButton("粘贴连接码", (dialog, which) -> paste())
                .setNegativeButton("断开连接", (dialog, which) -> {
                    session.clear();
                    gateway = null;
                    overview = references = history = collection = null;
                    alerts = null;
                    alertsReadAt = 0;
                    alertsError = "";
                    screen = Screen.MONITOR;
                    historyPath = "";
                    historyReadAt = collectionReadAt = 0;
                    deviceId = sensorId = error = historyError = "";
                    ui.removeCallbacks(poll);
                    render();
                }).show();
    }

    private void createScreen() {
        LinearLayout root = column();
        root.setBackgroundColor(BG);
        LinearLayout header = row();
        header.setGravity(Gravity.CENTER_VERTICAL);
        header.setPadding(dp(18), dp(10), dp(18), dp(8));
        TextView title = label("环境监测", 27, INK, true);
        header.addView(title, new LinearLayout.LayoutParams(0, -2, 1));
        gatewayButton = button("网关", false, this::settings);
        header.addView(gatewayButton);
        root.addView(header);
        scroll = new ScrollView(this);
        scroll.setFillViewport(true);
        scroll.setClipToPadding(false);
        scroll.setVerticalScrollBarEnabled(false);
        body = column();
        body.setPadding(dp(18), dp(6), dp(18), dp(24));
        scroll.addView(body);
        root.addView(scroll, new LinearLayout.LayoutParams(-1, 0, 1));
        navigation = row();
        navigation.setGravity(Gravity.CENTER_VERTICAL);
        navigation.setPadding(dp(13), dp(5), dp(13), dp(6));
        GradientDrawable edge = surface(Color.WHITE, 0);
        edge.setStroke(dp(1), BORDER);
        navigation.setBackground(edge);
        addNavigationTab(Screen.MONITOR, "监测", R.drawable.ic_monitor_tab);
        addNavigationTab(Screen.DEVICES, "采集器", R.drawable.ic_station_tab);
        addNavigationTab(Screen.ALERTS, "异常记录", R.drawable.ic_alert_tab);
        root.addView(navigation, new LinearLayout.LayoutParams(-1, -2));
        setContentView(root);
    }

    private void addNavigationTab(Screen target, String name, int iconRes) {
        LinearLayout cell = column();
        cell.setGravity(Gravity.CENTER);
        cell.setMinimumHeight(dp(57));
        cell.setFocusable(true);
        cell.setOnClickListener(v -> selectScreen(target));
        cell.setContentDescription(name);
        ImageView icon = new ImageView(this);
        icon.setImageResource(iconRes);
        icon.setScaleType(ImageView.ScaleType.CENTER_INSIDE);
        icon.setPadding(dp(22), dp(4), dp(22), dp(4));
        icon.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO);
        cell.addView(icon, new LinearLayout.LayoutParams(dp(68), dp(30)));
        TextView title = label(name, 11, MUTED, true);
        title.setGravity(Gravity.CENTER);
        title.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO);
        cell.addView(title);
        tabs.put(target, new NavigationTab(cell, icon, title));
        navigation.addView(cell, new LinearLayout.LayoutParams(0, -2, 1));
    }

    private void selectScreen(Screen target) {
        if (screen == target) return;
        screen = target;
        ++selectionVersion;
        scroll.scrollTo(0, 0);
        render();
        refreshVisible();
    }

    private void renderNavigation() {
        navigation.setVisibility(gateway == null ? View.GONE : View.VISIBLE);
        backToMonitor.setEnabled(gateway != null && screen != Screen.MONITOR);
        for (Screen item : Screen.values()) {
            NavigationTab tab = tabs.get(item);
            boolean selected = screen == item;
            tab.target.setSelected(selected);
            tab.title.setTextColor(selected ? ACCENT : MUTED);
            tab.icon.setColorFilter(selected ? ACCENT : MUTED);
            tab.icon.setBackground(selected ? surface(SOFT, 16) : null);
        }
        int alertCount = overview == null ? 0 : overview.optInt("active_alerts");
        String alertName = alertCount == 0 ? "异常记录" : "异常记录 · " + alertCount;
        tabs.get(Screen.ALERTS).title.setText(alertName);
        tabs.get(Screen.ALERTS).target.setContentDescription(alertName);
    }

    private void render() {
        int scrollY = scroll.getScrollY();
        body.removeAllViews();
        trendPanel = null;
        renderNavigation();
        gatewayButton.setVisibility(gateway == null ? View.GONE : View.VISIBLE);
        gatewayButton.setEnabled(!pairing);
        if (gateway == null) {
            LinearLayout welcome = card(Color.WHITE);
            add(welcome, label(pairing ? "正在连接网关" : "连接网关", 23, INK, true), 0);
            if (!pairing) add(welcome, label("在电脑的「App 接入」创建连接，再用手机扫码。", 14, MUTED, false), 8);
            if (!error.isEmpty()) add(welcome, label(error, 14, AirMetric.HIGH, false), 12);
            if (!pairing) {
                add(welcome, button("扫描网关二维码", true, this::scan), 16);
                add(welcome, button("粘贴连接码", false, this::paste), 8);
                add(welcome, button("仅给采集器配网", false, this::launchProvisioning), 8);
            }
            add(body, welcome, 15);
            return;
        }
        if (pairing) add(body, label("正在验证新连接", 13, ACCENT, true), 4);
        if (!error.isEmpty()) {
            LinearLayout notice = card(WARNING_BG);
            add(notice, label(error, 13, AirMetric.WARNING, true), 0);
            add(body, notice, 3);
        }
        if (screen == Screen.ALERTS) {
            showAlertList();
            scroll.post(() -> scroll.scrollTo(0, scrollY));
            return;
        }
        if (overview == null) {
            if (error.isEmpty()) add(body, label("正在读取设备", 14, MUTED, false), 12);
            if (!error.isEmpty()) add(body, button("重试", false, this::refresh), 12);
            return;
        }
        JSONArray devices = overview.optJSONArray("devices");
        if (screen == Screen.DEVICES && adding) {
            showSetup(devices);
            scroll.post(() -> scroll.scrollTo(0, scrollY));
            return;
        }
        JSONObject device = pick(devices, deviceId);
        if (device == null) {
            deviceId = sensorId = "";
            LinearLayout empty = card(Color.WHITE);
            add(empty, label("暂无采集器", 19, INK, true), 0);
            add(empty, button("添加采集器", true, this::startSetup), 12);
            add(body, empty, 12);
            return;
        }
        if (!id(device).equals(deviceId)) sensorId = "";
        deviceId = id(device);
        JSONArray sensors = device.optJSONArray("sensors");
        JSONObject sensor = pick(sensors, sensorId);
        sensorId = id(sensor);
        if (screen == Screen.DEVICES) {
            showDeviceHeader(devices);
            showDevice(device, sensor);
        } else {
            showMonitorHeader(devices, device, sensor);
        }
        if (sensors != null && sensors.length() > 1) {
            add(body, choices(sensors, sensorId, "model", false), 8);
        }
        if (sensor != null) {
            JSONObject latest = sensor.optJSONObject("latest");
            JSONObject values = latest == null ? null : latest.optJSONObject("values");
            boolean live = error.isEmpty() && sensor.optBoolean("live",
                    "online".equals(device.optString("status")) && "online".equals(sensor.optString("status")));
            JSONObject report = isReportFor(collection, deviceId, sensorId) ? collection : null;
            if (live && report != null && report.optLong("zero_duration_ms") > 0) {
                LinearLayout notice = card(0xfffff1df);
                add(notice, label("三项颗粒物读数已连续为零 " + ageLabel(report.optLong("zero_duration_ms")),
                        14, AirMetric.WARNING, true), 0);
                add(notice, button("检查采集", false, this::showCollectionDetails), 6);
                add(body, notice, 12);
            }
            if (screen == Screen.DEVICES) showCollection(report);
            else {
                showMetrics(values, live);
                showHistory();
            }
        }
        scroll.post(() -> scroll.scrollTo(0, scrollY));
    }

    private void launchProvisioning() {
        Intent intent = new Intent(this, MainActivity.class);
        if (gateway == null) startActivity(intent);
        else provisioning.launch(intent.putExtra(MainActivity.RETURN_COLLECTOR_LINK, true));
    }

    private void openPendingCollector() {
        if (!active || gateway == null || pairing || pendingCollector == null) return;
        String raw = pendingCollector;
        pendingCollector = null;
        try { enrollCollector(new JSONObject(raw)); }
        catch (JSONException ignored) { /* The BLE activity only returns validated v1 links. */ }
    }

    private void enrollCollector(JSONObject link) {
        GatewayClient client = gateway;
        LinearLayout form = column();
        form.setPadding(dp(22), dp(8), dp(22), 0);
        add(form, label("在网关「App 接入」找到令牌 " + client.tokenPrefix() + "，点「授权添加」。", 14, MUTED, false), 0);
        EditText code = enrollmentField("一次性授权码", 20);
        EditText name = enrollmentField("采集器名称", 40);
        name.setText("采集器");
        EditText area = enrollmentField("位置（可选）", 40);
        add(form, code, 8);
        add(form, name, 4);
        add(form, area, 4);
        TextView message = label("", 13, AirMetric.WARNING, false);
        message.setVisibility(View.GONE);
        add(form, message, 6);
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle("绑定采集器").setView(form)
                .setNegativeButton("取消", null).setPositiveButton("绑定", null).create();
        dialog.show();
        Button submit = dialog.getButton(AlertDialog.BUTTON_POSITIVE);
        submit.setOnClickListener(view -> {
            String grant = code.getText().toString().trim();
            String deviceName = name.getText().toString().trim();
            String location = area.getText().toString().trim();
            if (grant.isEmpty() || deviceName.isEmpty()) {
                message.setText("请输入授权码和采集器名称");
                message.setVisibility(View.VISIBLE);
                return;
            }
            submit.setEnabled(false);
            submit.setText("正在绑定…");
            message.setVisibility(View.GONE);
            historyNetwork.execute(() -> {
                String device = "", failure = "";
                try {
                    JSONObject input = new JSONObject().put("code", grant).put("name", deviceName)
                            .put("area", location).put("link", link);
                    device = client.enroll(input).getString("id");
                } catch (Exception e) {
                    failure = e instanceof GatewayClient.GatewayResponse ? e.getMessage() : connectionMessage(e);
                }
                String registered = device, issue = failure;
                onUi(() -> {
                    if (gateway != client) return;
                    if (!registered.isEmpty()) {
                        dialog.dismiss();
                        adding = true;
                        screen = Screen.DEVICES;
                        setupDevice = registered;
                        changeSelection();
                        refresh();
                    } else if (dialog.isShowing()) {
                        submit.setEnabled(true);
                        submit.setText("绑定");
                        message.setText(issue.isEmpty() ? "未获取到绑定结果，请重新尝试" : issue);
                        message.setVisibility(View.VISIBLE);
                    }
                });
            });
        });
    }

    private EditText enrollmentField(String hint, int length) {
        EditText field = new EditText(this);
        field.setHint(hint);
        field.setSingleLine(true);
        field.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS);
        field.setFilters(new InputFilter[]{new InputFilter.LengthFilter(length)});
        field.setImportantForAutofill(View.IMPORTANT_FOR_AUTOFILL_NO);
        return field;
    }

    private void refreshAlerts(boolean force) {
        GatewayClient client = gateway;
        if (!active || client == null || pairing || loadingAlerts || screen != Screen.ALERTS) return;
        long now = SystemClock.elapsedRealtime();
        if (!force && alertsReadAt != 0 && now - alertsReadAt < ALERTS_MS) return;
        loadingAlerts = true;
        historyNetwork.execute(() -> {
            JSONArray loaded = null;
            try { loaded = client.get("/alerts").getJSONArray("alerts"); }
            catch (Exception ignored) { /* Keep the last result when the gateway is unavailable. */ }
            JSONArray result = loaded;
            onUi(() -> {
                loadingAlerts = false;
                if (gateway != client || pairing) return;
                alertsReadAt = SystemClock.elapsedRealtime();
                alertsError = result == null ? "暂时无法读取异常记录" : "";
                if (result != null) alerts = result;
                if (screen == Screen.ALERTS) render();
            });
        });
    }

    private void showAlertList() {
        add(body, label("异常记录", 22, INK, true), 6);
        if (!alertsError.isEmpty()) {
            LinearLayout notice = card(WARNING_BG);
            add(notice, label(alertsError, 14, AirMetric.WARNING, false), 0);
            add(notice, button("重试", false, () -> refreshAlerts(true)), 8);
            add(body, notice, 8);
        }
        if (alerts == null || alerts.length() == 0) {
            if (alertsError.isEmpty()) {
                LinearLayout status = card(Color.WHITE);
                add(status, label(alerts == null ? "正在读取异常记录" : "暂无异常记录", 15, MUTED, false), 0);
                add(body, status, 10);
            }
            return;
        }
        for (int i = 0; i < alerts.length(); i++) {
            JSONObject row = alerts.optJSONObject(i);
            if (row == null) continue;
            String kind;
            switch (row.optString("kind")) {
                case "device_offline": kind = "采集器离线"; break;
                case "sensor_stale": kind = "传感器停更"; break;
                case "particles_zero": kind = "颗粒物持续报零"; break;
                default: kind = "采集异常";
            }
            String sensor = row.optString("sensor_id");
            long end = row.optLong("ended_at_ms");
            boolean ongoing = end == 0;
            boolean paused = "paused".equals(row.optString("end_reason"));
            LinearLayout entry = card(Color.WHITE);
            LinearLayout heading = row();
            heading.setGravity(Gravity.CENTER_VERTICAL);
            heading.addView(label(kind, 16, INK, true), new LinearLayout.LayoutParams(0, -2, 1));
            heading.addView(badge(ongoing ? "仍在发生" : paused ? "设备已停用" : "已恢复",
                    ongoing ? AirMetric.WARNING : ACCENT, ongoing ? WARNING_BG : SOFT));
            add(entry, heading, 0);
            add(entry, label(row.optString("name") + (sensor.isEmpty() ? "" : " · " + sensor), 13, MUTED, true), 6);
            String when = "开始 " + fullClock.format(new Date(row.optLong("started_at_ms")));
            if (!ongoing && !paused) when += " · 恢复 " + fullClock.format(new Date(end));
            add(entry, label(when, 13, MUTED, false), 7);
            add(body, entry, 9);
        }
    }

    private void startSetup() {
        if (pairing || adding && gateway != null) return;
        screen = Screen.DEVICES;
        scroll.scrollTo(0, 0);
        adding = true;
        setupDevice = "";
        previouslyAdded.clear();
        JSONArray existing = arrayIn(overview, "devices");
        for (int i = 0; existing != null && i < existing.length(); i++) {
            previouslyAdded.add(id(existing.optJSONObject(i)));
        }
        changeSelection();
    }

    private static JSONObject setupTarget(JSONArray list, Set<String> previous, String selected) {
        for (int i = 0; list != null && i < list.length(); i++) {
            JSONObject device = list.optJSONObject(i);
            if (device != null && (selected.isEmpty() ? !previous.contains(id(device)) : selected.equals(id(device)))) {
                return device;
            }
        }
        return null;
    }

    private void showSetup(JSONArray available) {
        JSONObject device = setupTarget(available, previouslyAdded, setupDevice);
        JSONObject sensor = pick(arrayIn(device, "sensors"), "");
        LinearLayout panel = card(Color.WHITE);
        add(panel, label("添加采集器", 22, INK, true), 0);
        if (device == null) {
            if (setupDevice.isEmpty()) {
                add(panel, label("打开采集器的蓝牙配网，在手机上配置 Wi-Fi 后继续绑定。", 14, MUTED, false), 8);
                add(panel, button("打开 BLE 配网", true, this::launchProvisioning), 13);
                if (available != null && available.length() > 0) {
                    add(panel, button("检查已有采集器", false, () -> chooseSetupDevice(available)), 8);
                }
            } else {
                add(panel, label("等待网关确认接入", 14, MUTED, false), 10);
            }
        } else {
            add(panel, label(device.optString("name", id(device)), 16, INK, true), 10);
            String ip = device.optString("ip");
            if (!ip.isEmpty()) add(panel, label("Wi-Fi 已连接 · " + ip, 13, ACCENT, false), 5);
        }
        boolean live = sensor != null && sensor.optBoolean("live") && error.isEmpty();
        JSONObject sample = sensor == null ? null : sensor.optJSONObject("latest");
        if (live && sample != null) {
            JSONObject values = sample.optJSONObject("values");
            double pm25 = values == null ? Double.NaN : values.optDouble("pm25");
            String value = Double.isFinite(pm25) ? " · PM2.5 " + AirMetric.PM25.amount(pm25) + " µg/m³" : "";
            add(panel, label("收到有效采样 " + clock.format(new Date(sample.optLong("at_ms"))) + value, 14, ACCENT, true), 6);
            add(panel, button("查看读数", true, () -> {
                deviceId = id(device);
                sensorId = id(sensor);
                screen = Screen.MONITOR;
                finishSetup();
            }), 10);
        } else if (sensor != null && "warming_up".equals(sensor.optString("status"))) {
            long warmUntil = isReportFor(collection, id(device), id(sensor)) ? collection.optLong("warm_until_ms") : 0;
            long left = warmUntil - gatewayTime();
            add(panel, label(left > 0 ? "传感器预热中，预计还有 " + ((left+999)/1000) + " 秒" :
                    "传感器正在预热，通常约 30 秒", 14, MUTED, false), 6);
        } else if (device != null) {
            add(panel, label(sensor == null ? "等待设备上报传感器" : "等待有效采样 · " + stateName(sensor.optString("status")),
                    14, MUTED, false), 8);
        }
        add(panel, button("返回设备列表", false, this::finishSetup), 8);
        add(body, panel, 10);
    }

    private void chooseSetupDevice(JSONArray choices) {
        String[] labels = new String[choices.length()];
        for (int i = 0; i < labels.length; ++i) {
            JSONObject device = choices.optJSONObject(i);
            labels[i] = device == null ? "" : device.optString("name", id(device));
        }
        new AlertDialog.Builder(this).setTitle("检查哪个采集器").setItems(labels, (dialog, item) -> {
            setupDevice = id(choices.optJSONObject(item));
            collection = null;
            changeSelection();
        }).show();
    }

    private void finishSetup() {
        adding = false;
        setupDevice = "";
        previouslyAdded.clear();
        scroll.scrollTo(0, 0);
        changeSelection();
    }

    private static boolean isReportFor(JSONObject report, String device, String sensor) {
        return report != null && device.equals(report.optString("device_id")) && sensor.equals(report.optString("sensor_id"));
    }

    private static String ageLabel(long millis) {
        long seconds = Math.max(0, millis / 1000);
        if (seconds < 60) return seconds + " 秒";
        long minutes = seconds / 60;
        if (minutes < 60) return minutes + " 分钟";
        return (minutes / 60) + " 小时" + (minutes % 60 == 0 ? "" : " " + minutes % 60 + " 分钟");
    }

    private long gatewayTime() {
        return overview == null ? System.currentTimeMillis()
                : overview.optLong("now_ms", System.currentTimeMillis()) +
                Math.max(0, SystemClock.elapsedRealtime() - overviewReceivedAt);
    }

    private void showMonitorHeader(JSONArray devices, JSONObject device, JSONObject sensor) {
        LinearLayout station = card(Color.WHITE);
        LinearLayout top = row();
        top.setGravity(Gravity.CENTER_VERTICAL);
        TextView name = label(device.optString("name", "采集器"), 17, INK, true);
        name.setMaxLines(2);
        name.setEllipsize(TextUtils.TruncateAt.END);
        top.addView(name, new LinearLayout.LayoutParams(0, -2, 1));
        boolean connected = error.isEmpty() && "online".equals(device.optString("status"));
        boolean live = connected && sensor != null && sensor.optBoolean("live");
        String status = live ? "实时" : connected ? "等待采样" : error.isEmpty() ? stateName(device.optString("status")) : "上次读数";
        top.addView(badge(status, live ? ACCENT : AirMetric.WARNING, live ? SOFT : WARNING_BG));
        add(station, top, 0);

        JSONObject sample = sensor == null ? null : sensor.optJSONObject("latest");
        long at = sample == null ? 0 : sample.optLong("at_ms");
        String timing = at == 0 ? "等待有效采样" : (live ? "采样 " : "上次有效采样 ") + clock.format(new Date(at)) +
                " · " + ageLabel(gatewayTime() - at) + "前";
        LinearLayout details = row();
        details.setGravity(Gravity.CENTER_VERTICAL);
        details.addView(label(timing, 12, MUTED, false), new LinearLayout.LayoutParams(0, -2, 1));
        if (devices.length() > 1) details.addView(button("切换", false, () -> chooseMonitorDevice(devices)));
        add(station, details, 4);
        add(body, station, 5);
    }

    private void chooseMonitorDevice(JSONArray devices) {
        String[] names = new String[devices.length()];
        int selected = -1;
        for (int i = 0; i < devices.length(); i++) {
            JSONObject item = devices.optJSONObject(i);
            names[i] = item == null ? "采集器" : item.optString("name", "采集器");
            if (item != null && !item.optString("area").isEmpty()) names[i] = item.optString("area") + " · " + names[i];
            if (id(item).equals(deviceId)) selected = i;
        }
        new AlertDialog.Builder(this).setTitle("切换采集器").setSingleChoiceItems(names, selected, (dialog, index) -> {
            String next = id(devices.optJSONObject(index));
            if (!next.isEmpty() && !next.equals(deviceId)) {
                deviceId = next;
                sensorId = "";
                changeSelection();
            }
            dialog.dismiss();
        }).show();
    }

    private void showDeviceHeader(JSONArray devices) {
        LinearLayout head = row();
        head.setGravity(Gravity.CENTER_VERTICAL);
        LinearLayout names = column();
        add(names, label("采集器", 22, INK, true), 0);
        String count = overview.optInt("online") + " 台在线 / 共 " + devices.length() + " 台";
        add(names, label(error.isEmpty() ? count : "上次状态 · " + count, 12, MUTED, false), 3);
        head.addView(names, new LinearLayout.LayoutParams(0, -2, 1));
        head.addView(button("添加采集器", true, this::startSetup));
        add(body, head, 5);
        if (devices.length() > 1) add(body, choices(devices, deviceId, "name", true), 8);
    }

    private void showDevice(JSONObject device, JSONObject sensor) {
        LinearLayout panel = card(Color.WHITE);
        LinearLayout top = row();
        top.setGravity(Gravity.CENTER_VERTICAL);
        top.addView(label(device.optString("name", "采集器"), 18, INK, true), new LinearLayout.LayoutParams(0, -2, 1));
        String status = device.optString("status");
        boolean online = error.isEmpty() && "online".equals(status);
        top.addView(badge(stateName(status), online ? ACCENT : AirMetric.WARNING, online ? SOFT : WARNING_BG));
        add(panel, top, 0);
        String area = device.optString("area");
        if (!area.isEmpty()) add(panel, label(area, 13, MUTED, false), 4);
        String ip = device.optString("ip");
        String signal = device.isNull("rssi_dbm") ? "—" : device.optInt("rssi_dbm") + " dBm";
        String model = device.optString("model", "ESP");
        String sensorName = sensor == null ? "等待上报" : sensor.optString("model", "传感器");
        if (sensor != null && !"online".equals(sensor.optString("status"))) sensorName += " · " + stateName(sensor.optString("status"));
        add(panel, facts("设备型号", model, "传感器", sensorName), 13);
        add(panel, facts("Wi-Fi 信号", signal, "局域网 IP", ip.isEmpty() ? "—" : ip), 8);
        String firmware = device.optString("firmware");
        String endpoint = "serial".equals(device.optString("transport")) ? device.optString("endpoint", "USB") : "局域网 HTTPS";
        add(panel, facts("接入方式", endpoint, "固件", firmware.isEmpty() ? "—" : firmware), 8);
        add(body, panel, 11);
    }

    private LinearLayout facts(String firstName, String firstValue, String secondName, String secondValue) {
        LinearLayout pair = row();
        LinearLayout.LayoutParams first = new LinearLayout.LayoutParams(0, -1, 1);
        first.setMarginEnd(dp(8));
        pair.addView(fact(firstName, firstValue), first);
        pair.addView(fact(secondName, secondValue), new LinearLayout.LayoutParams(0, -1, 1));
        return pair;
    }

    private LinearLayout fact(String name, String value) {
        LinearLayout field = column();
        field.setBackground(surface(0xfff3f7f5, 12));
        field.setPadding(dp(10), dp(8), dp(10), dp(8));
        add(field, label(name, 11, MUTED, false), 0);
        add(field, label(value, 14, INK, true), 3);
        return field;
    }

    private void showMetrics(JSONObject values, boolean live) {
        AirMetric[] secondary = {AirMetric.PM1, AirMetric.PM10, AirMetric.TEMP, AirMetric.HUMIDITY};
        add(body, label(live ? "实时读数" : "最近读数", 19, INK, true), 15);
        add(body, metricTile(AirMetric.PM25, values, live, true), 8);
        for (int i = 0; i < secondary.length; i += 2) {
            LinearLayout cells = row();
            for (int j = i; j < i + 2; ++j) {
                LinearLayout.LayoutParams cell = new LinearLayout.LayoutParams(0, -1, 1);
                if (j > i) cell.setMarginStart(dp(8));
                cells.addView(metricTile(secondary[j], values, live, false), cell);
            }
            add(body, cells, 8);
        }
    }

    private LinearLayout metricTile(AirMetric metric, JSONObject values, boolean live, boolean featured) {
        double value = values == null ? Double.NaN : values.optDouble(metric.id);
        AirMetric.Grade grade = live ? metric.grade(references, value) : null;
        LinearLayout tile = card(featured ? HERO : Color.WHITE);
        if (featured) {
            GradientDrawable tone = new GradientDrawable(GradientDrawable.Orientation.TL_BR, new int[]{0xff113a32, 0xff175246});
            tone.setCornerRadius(dp(19));
            tile.setBackground(tone);
            tile.setPadding(dp(17), dp(15), dp(17), dp(13));
            tile.setMinimumHeight(dp(140));
        } else {
            GradientDrawable edge = surface(Color.WHITE, 16);
            edge.setStroke(dp(1), this.metric == metric ? 0xff80b19f : BORDER);
            tile.setBackground(edge);
            tile.setMinimumHeight(dp(87));
        }
        tile.setFocusable(true);
        tile.setSelected(this.metric == metric);
        tile.setForeground(new RippleDrawable(ColorStateList.valueOf(featured ? 0x339cbab0 : 0x23105c4c),
                null, surface(Color.WHITE, featured ? 19 : 16)));
        tile.setOnClickListener(v -> {
            if (this.metric != metric) {
                this.metric = metric;
                changeSelection();
            }
            View trend = trendPanel;
            if (trend != null) scroll.post(() -> scroll.smoothScrollTo(0, trend.getTop()));
        });
        LinearLayout labelRow = row();
        labelRow.setGravity(Gravity.CENTER_VERTICAL);
        labelRow.addView(label(metric.label, featured ? 16 : 13, featured ? Color.WHITE : INK, true),
                new LinearLayout.LayoutParams(0, -2, 1));
        if (grade != null) labelRow.addView(badge(grade.label, grade.color, gradeBackground(grade.color)));
        tile.addView(labelRow);
        LinearLayout reading = row();
        reading.setBaselineAligned(true);
        int readingColor = featured ? (live ? heroReadingColor(grade) : ON_HERO) : live && grade != null ? grade.color : live ? INK : MUTED;
        TextView number = label(metric.amount(value), featured ? 52 : 27, readingColor, true);
        number.setIncludeFontPadding(false);
        reading.addView(number);
        TextView unit = label(metric.unit, featured ? 14 : 11, featured ? ON_HERO : MUTED, false);
        unit.setPadding(dp(6), 0, 0, 0);
        reading.addView(unit);
        add(tile, reading, featured ? 9 : 8);
        if (featured) add(tile, label("查看趋势 →", 12, ON_HERO, true), 8);
        return tile;
    }

    private int gradeBackground(int color) {
        if (color == AirMetric.HIGH) return 0xfffae7ea;
        if (color == AirMetric.WARNING) return WARNING_BG;
        return SOFT;
    }

    private int heroReadingColor(AirMetric.Grade grade) {
        if (grade == null) return Color.WHITE;
        if (grade.color == AirMetric.HIGH) return 0xffffc0ca;
        if (grade.color == AirMetric.WARNING) return 0xffffdc9d;
        return LIVE_HERO;
    }

    private TextView badge(String value, int color, int background) {
        TextView text = label(value, 11, color, true);
        text.setPadding(dp(8), dp(4), dp(8), dp(4));
        text.setBackground(surface(background, 15));
        return text;
    }

    private void showHistory() {
        LinearLayout panel = card(Color.WHITE);
        trendPanel = panel;
        LinearLayout heading = row();
        heading.setGravity(Gravity.CENTER_VERTICAL);
        heading.addView(label("历史趋势", 18, INK, true), new LinearLayout.LayoutParams(0, -2, 1));
        heading.addView(button("参考范围", false, this::showReferences));
        add(panel, heading, 0);
        LinearLayout options = row();
        AirMetric[] chartMetrics = {AirMetric.PM25, AirMetric.PM1, AirMetric.PM10, AirMetric.TEMP, AirMetric.HUMIDITY};
        for (AirMetric item : chartMetrics) {
            Button option = button(item.label, item == metric, () -> {
                metric = item;
                changeSelection();
            });
            option.setSelected(item == metric);
            option.setSingleLine(true);
            option.setTextSize(11);
            option.setPadding(dp(3), 0, dp(3), 0);
            LinearLayout.LayoutParams slot = new LinearLayout.LayoutParams(0, -2, 1);
            if (options.getChildCount() > 0) slot.setMarginStart(dp(4));
            options.addView(option, slot);
        }
        add(panel, options, 8);
        LinearLayout windows = row();
        windows.setBackground(surface(0xffeff5f2, 12));
        windows.setPadding(dp(3), dp(3), dp(3), dp(3));
        for (int i = 0; i < WINDOWS.length; ++i) {
            int selected = i;
            Button option = button(WINDOW_NAMES[i], i == window, () -> {
                window = selected;
                changeSelection();
            });
            option.setSelected(i == window);
            LinearLayout.LayoutParams slot = new LinearLayout.LayoutParams(0, -2, 1);
            if (i > 0) slot.setMarginStart(dp(5));
            windows.addView(option, slot);
        }
        add(panel, windows, 7);
        TrendChart chart = new TrendChart(this);
        JSONObject source = history;
        if (source != null && (!deviceId.equals(source.optString("device_id")) ||
                !sensorId.equals(source.optString("sensor_id")) || !metric.id.equals(source.optString("metric")))) {
            source = null;
        }
        JSONObject report = isReportFor(collection, deviceId, sensorId) ? collection : null;
        chart.update(metric, source, report == null ? null : report.optJSONArray("gaps"));
        if (chart.hasData()) {
            LinearLayout.LayoutParams layout = new LinearLayout.LayoutParams(-1, dp(202));
            layout.topMargin = dp(9);
            panel.addView(chart, layout);
        } else {
            String message = historyError.isEmpty()
                    ? (source == null && error.isEmpty() ? "正在读取历史记录" : "这个时段暂无读数")
                    : historyError;
            TextView empty = label(message, 14, MUTED, false);
            empty.setGravity(Gravity.CENTER);
            panel.addView(empty, new LinearLayout.LayoutParams(-1, dp(92)));
        }
        add(body, panel, 16);
    }

    private void showCollection(JSONObject report) {
        LinearLayout panel = card(Color.WHITE);
        add(panel, label("采集记录", 18, INK, true), 0);
        if (report == null) {
            add(panel, label("等待网关上报采集记录", 13, MUTED, false), 6);
        } else {
            double coverage = report.optDouble("coverage_pct");
            double mean = report.optDouble("pm25_mean");
            String percent = Double.isFinite(coverage) ? String.format(Locale.getDefault(), "%.1f%%", coverage) : "—";
            String pm = Double.isFinite(mean) ? String.format(Locale.getDefault(), "%.1f µg/m³", mean) : "—";
            String state = error.isEmpty() ? replayState(report.optString("replay")) : "上次记录";
            add(panel, label("近 24 小时 · " + state, 13, MUTED, false), 5);
            add(panel, facts("时段覆盖率", percent, "PM2.5 有效时段均值", pm), 11);
            add(panel, facts("采样缺口", report.optInt("gap_count") + " 段", "已补传", report.optInt("recovered_count") + " 条"), 8);
            add(panel, button("检查采集和缺口", false, this::showCollectionDetails), 9);
        }
        add(body, panel, 12);
    }

    private static String replayState(String status) {
        switch (status) {
            case "recovering": return "正在补传";
            case "retry": return "等待重试补传";
            case "caught_up": return "补传已追平";
            case "checking": return "正在检查补传";
            case "disconnected": return "采集器连接中断";
            default: return "采集记录";
        }
    }

    private void showCollectionDetails() {
        if (!isReportFor(collection, deviceId, sensorId)) return;
        StringBuilder notes = new StringBuilder();
        long at = collection.optLong("sample_at_ms");
        if (at > 0) notes.append("最近有效样本 ").append(fullClock.format(new Date(at))).append("\n");
        long from = collection.optLong("from_ms");
        if (from > 0) notes.append("统计起点 ").append(fullClock.format(new Date(from)))
                .append("\n每 10 秒内有至少一条有效样本计入覆盖。\n");
        JSONObject frame = collection.optJSONObject("uart_frame");
        if (frame != null) {
            notes.append("\nUART 检查 ").append(fullClock.format(new Date(frame.optLong("checked_at_ms"))))
                    .append(frame.optBoolean("valid") ? " · 收到校验有效帧" : " · 暂未收到有效帧");
            int fault = frame.optInt("sensor_error");
            if (fault != 0) notes.append(" · 传感器错误 ").append(fault);
            JSONArray counts = frame.optJSONArray("counts_per_0_1l");
            if (counts != null && counts.length() == 4) {
                notes.append("\n每 0.1 L 颗粒计数（≥0.3 / 0.5 / 1.0 / 2.5 µm）\n");
                for (int i = 0; i < counts.length(); i++) {
                    if (i > 0) notes.append(" / ");
                    notes.append(counts.optInt(i));
                }
            }
            notes.append("\n");
        }
        appendSpans(notes, "最近的采样缺口", collection.optJSONArray("gaps"));
        appendSpans(notes, "最近补传的时段", collection.optJSONArray("recovered"));
        new AlertDialog.Builder(this).setTitle("采集自检").setMessage(notes.length() == 0 ?
                "等待首条有效样本和 UART 自检。" : notes).setPositiveButton("关闭", null).show();
    }

    private void appendSpans(StringBuilder notes, String title, JSONArray spans) {
        if (spans == null || spans.length() == 0) return;
        notes.append("\n").append(title).append("\n");
        for (int i = spans.length() - 1; i >= 0; --i) {
            JSONObject span = spans.optJSONObject(i);
            if (span == null) continue;
            long from = span.optLong("from_ms"), to = span.optLong("to_ms");
            notes.append(fullClock.format(new Date(from)));
            if (from != to) notes.append(" ～ ").append(fullClock.format(new Date(to)));
            if (span.optInt("samples") != 0) notes.append(" · ").append(span.optInt("samples")).append(" 条");
            notes.append("\n");
        }
    }

    private void showReferences() {
        StringBuilder message = new StringBuilder();
        for (AirMetric item : AirMetric.values()) {
            JSONObject ref = references == null ? null : references.optJSONObject(item.id);
            if (ref == null) continue;
            if (message.length() > 0) message.append("\n");
            message.append(item.label).append("  ");
            if ("upper".equals(ref.optString("kind"))) {
                message.append("≤ ").append(ref.optString("good_max"));
            } else {
                message.append(ref.optString("good_min")).append("–").append(ref.optString("good_max"));
            }
            message.append(" ").append(item.unit);
        }
        if (message.length() > 0) {
            message.append("\n\n颗粒物即时读数对照 24 小时均值阈值。温湿度参考舒适范围。");
        } else {
            message.append("暂未取得网关的参考范围。");
        }
        new AlertDialog.Builder(this).setTitle("绿色参考范围").setMessage(message)
                .setPositiveButton("关闭", null).show();
    }

    private View choices(JSONArray choices, String current, String field, boolean devices) {
        LinearLayout options = row();
        for (int i = 0; i < choices.length(); i++) {
            JSONObject item = choices.optJSONObject(i);
            if (item == null) continue;
            String id = id(item);
            options.addView(chip(item.optString(field, id), current.equals(id), () -> {
                if (devices) {
                    deviceId = id;
                    sensorId = "";
                } else {
                    sensorId = id;
                }
                changeSelection();
            }));
        }
        return horizontal(options);
    }

    private void changeSelection() {
        ++selectionVersion;
        history = null;
        historyPath = historyError = "";
        historyReadAt = 0;
        render();
        refreshVisible();
    }

    private static JSONObject pick(JSONArray list, String selected) {
        JSONObject first = null;
        for (int i = 0; list != null && i < list.length(); ++i) {
            JSONObject item = list.optJSONObject(i);
            if (item == null) continue;
            if (first == null) first = item;
            if (id(item).equals(selected)) return item;
        }
        return first;
    }

    private static String id(JSONObject value) { return value == null ? "" : value.optString("id"); }
    private static JSONArray arrayIn(JSONObject value, String key) {
        return value == null ? null : value.optJSONArray(key);
    }

    private static String stateName(String state) {
        switch (state) {
            case "online": return "在线";
            case "offline": return "离线";
            case "paused": return "已停用";
            case "stale": return "历史读数";
            case "warming_up": return "预热中";
            case "waiting": return "等待采样";
            case "error": return "故障";
            default: return "未确认";
        }
    }

    private int dp(int value) { return Math.round(value * getResources().getDisplayMetrics().density); }
    private LinearLayout column() {
        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.VERTICAL);
        return layout;
    }
    private LinearLayout row() {
        LinearLayout layout = new LinearLayout(this);
        layout.setOrientation(LinearLayout.HORIZONTAL);
        return layout;
    }
    private GradientDrawable surface(int color, int radius) {
        GradientDrawable drawable = new GradientDrawable();
        drawable.setColor(color);
        drawable.setCornerRadius(dp(radius));
        return drawable;
    }
    private LinearLayout card(int color) {
        LinearLayout layout = column();
        GradientDrawable corner = surface(color, 17);
        if (color == Color.WHITE) corner.setStroke(dp(1), BORDER);
        layout.setBackground(corner);
        layout.setPadding(dp(13), dp(13), dp(13), dp(13));
        return layout;
    }
    private TextView label(CharSequence value, int size, int color, boolean strong) {
        TextView text = new TextView(this);
        text.setText(value);
        text.setTextColor(color);
        text.setTextSize(size);
        text.setLineSpacing(dp(2), 1);
        if (strong) text.setTypeface(Typeface.create("sans-serif-medium", Typeface.NORMAL));
        return text;
    }
    private Button button(String text, boolean primary, Runnable tap) {
        Button button = new Button(this);
        button.setText(text);
        button.setTextSize(13);
        button.setAllCaps(false);
        button.setMinWidth(0);
        button.setMinimumWidth(0);
        button.setMinimumHeight(dp(44));
        button.setStateListAnimator(null);
        button.setElevation(0);
        button.setPadding(dp(12), 0, dp(12), 0);
        button.setTextColor(primary ? Color.WHITE : INK);
        button.setBackground(new RippleDrawable(ColorStateList.valueOf(0x22146b50),
                surface(primary ? ACCENT : SOFT, 10), null));
        button.setOnClickListener(v -> tap.run());
        return button;
    }
    private Button chip(String text, boolean selected, Runnable tap) {
        Button chip = button(text, selected, tap);
        chip.setSelected(selected);
        LinearLayout.LayoutParams space = new LinearLayout.LayoutParams(-2, -2);
        space.setMarginEnd(dp(6));
        chip.setLayoutParams(space);
        return chip;
    }
    private View horizontal(LinearLayout row) {
        HorizontalScrollView cards = new HorizontalScrollView(this);
        cards.setHorizontalScrollBarEnabled(false);
        cards.addView(row);
        return cards;
    }
    private void add(LinearLayout parent, View view, int margin) {
        LinearLayout.LayoutParams layout = new LinearLayout.LayoutParams(-1, -2);
        layout.topMargin = dp(margin);
        parent.addView(view, layout);
    }
}
