"use strict";

const $ = (id) => document.getElementById(id);
const mode = document.body.dataset.page;
const METRICS = {
    pm25: { name:"PM2.5", unit:"µg/m³", digits:0, color:"#0b795b", axis:[0,50,10] },
    pm10: { name:"PM10", unit:"µg/m³", digits:0, color:"#5e815e", axis:[0,100,20] },
    pm1: { name:"PM1.0", unit:"µg/m³", digits:0, color:"#608084", axis:[0,50,10] },
    temperature: { name:"温度", unit:"°C", digits:1, color:"#ae642d", axis:[15,30,5] },
    humidity: { name:"湿度", unit:"%RH", digits:1, color:"#366c9b", axis:[0,100,20] },
};
const statusNames = { online:"在线", waiting:"等待采样", offline:"离线", paused:"已停用", stale:"历史读数", warming_up:"预热中", error:"故障", unknown:"未确认" };
const alertNames = { device_offline:"采集器离线", sensor_stale:"传感器停更", particles_zero:"颗粒物持续报零" };
const dateFull = new Intl.DateTimeFormat("zh-CN", {month:"2-digit",day:"2-digit",hour:"2-digit",minute:"2-digit",second:"2-digit",hourCycle:"h23"});
const dateShort = new Intl.DateTimeFormat("zh-CN", {hour:"2-digit",minute:"2-digit",hourCycle:"h23"});
const dateSeconds = new Intl.DateTimeFormat("zh-CN", {minute:"2-digit",second:"2-digit"});
let toastTimer;

function text(tag, value, cls) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    node.textContent = value;
    return node;
}
function button(label, classes, cb) {
    const node = text("button", label, classes);
    node.type = "button";
    node.addEventListener("click", cb);
    return node;
}
function formatTime(value) {
    if (!value) return "—";
    const date = new Date(value);
    return Number.isNaN(date.valueOf()) ? "—" : dateFull.format(date);
}
function amount(value, metric) {
    return Number.isFinite(value) ? value.toFixed(METRICS[metric].digits) : "—";
}
function tag(status, name = statusNames[status] || "未确认") {
    return text("span", name, "tag " + (Object.hasOwn(statusNames,status) ? status : ""));
}
function connectionTag(device) {
    return text("span", device.transport === "serial" ? "USB 串口" : "HTTPS", "tag " + (device.transport === "serial" ? "usb" : "lan"));
}
function message(id, content) {
    const element = $(id);
    element.textContent = content || "";
    element.hidden = !content;
}
function toast(content) {
    message("toast", content);
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => message("toast", ""), 2800);
}
function emptyTable(container, count, message) {
    const row = document.createElement("tr");
    const cell = text("td", message, "empty-row");
    cell.colSpan = count;
    row.append(cell);
    container.replaceChildren(row);
}
function option(value, label) {
    const el = text("option", label);
    el.value = value;
    return el;
}
function api(path, options = {}) {
    const headers = { Accept:"application/json", ...options.headers };
    if (options.body !== undefined) {
        headers["Content-Type"] = "application/json";
        options = { ...options, body:JSON.stringify(options.body) };
    }
    if (options.method && options.method !== "GET") headers["X-Gateway-Web"] = "1";
    const token = sessionStorage.getItem("collector-read-token");
    if (token && !path.startsWith("/admin/")) headers.Authorization = "Bearer " + token;
    return fetch("/api/v1" + path, {...options, headers, cache:"no-store"}).then(async res => {
        if (res.status === 204) return null;
        const value = await res.json();
        if (!res.ok) {
            const error = new Error(value.error || "请求失败");
            error.status = res.status;
            throw error;
        }
        return value;
    });
}
async function statusCheck() {
    try {
        const status = await api("/status");
        document.body.toggleAttribute("data-local-admin", status.local_access === true);
        $("serverState").textContent = "网关运行中";
        $("serverVersion").textContent = "v" + status.version;
        return status;
    } catch {
        $("serverState").textContent = "网关未连接";
        return null;
    }
}

const dash = {
    devices:[], id:"", sensor:"", metric:"pm25", range:"15m", chart:null,
    overviewBusy:false, chartAbort:null, key:"", choices:"", plotted:[], pointer:null, references:{},
    connected:false, serverOffset:0, collection:null, collectionKey:"", collectionAbort:null, collectionAt:0,
};
const cardFields = ["pm25","pm1","pm10","temperature","humidity"];
const metricCards = new Map();

function assess(metric, value) {
    const ref = dash.references[metric];
    if (!ref || !Number.isFinite(value) || (metric.startsWith("pm") && value < 0) || (metric === "humidity" && (value < 0 || value > 100))) return null;
    if (ref.kind === "upper") {
        if (value <= ref.good_max) return {level:"good", label:"较低"};
        return value <= ref.warning_max ? {level:"warn", label:"偏高"} : {level:"high", label:"明显偏高"};
    }
    if (value < ref.warning_min) return {level:"high", label:"明显偏低"};
    if (value > ref.warning_max) return {level:"high", label:"明显偏高"};
    if (value < ref.good_min) return {level:"warn", label:"偏低"};
    if (value > ref.good_max) return {level:"warn", label:"偏高"};
    return {level:"good", label:"舒适"};
}

function referenceRanges(ref) {
    if (ref.kind === "upper") return ["≤ " + ref.good_max, "> " + ref.good_max + " 至 " + ref.warning_max, "> " + ref.warning_max];
    return [ref.good_min + "–" + ref.good_max,
        ref.warning_min + " 至 < " + ref.good_min + "、> " + ref.good_max + " 至 " + ref.warning_max,
        "< " + ref.warning_min + " 或 > " + ref.warning_max];
}

async function loadReferences() {
    let data;
    try { data = await api("/references"); } catch { return; }
    dash.references = data.metrics;
    $("referenceNote").textContent = data.note;
    $("referenceRows").replaceChildren(...cardFields.filter(metric=>dash.references[metric]).map(metric=>{
        const ref = dash.references[metric];
        const row = document.createElement("tr");
        row.append(text("th", METRICS[metric].name + " (" + ref.unit + ")"));
        for (const range of referenceRanges(ref)) row.append(text("td", range));
        return row;
    }));
    $("referenceSources").replaceChildren(...data.sources.map(source=>{
        const link = text("a", source.label, "text-link");
        link.href = source.url;
        link.target = "_blank";
        link.rel = "noopener noreferrer";
        return link;
    }));
    $("referenceOpen").hidden = false;
    renderMetrics(selected());
    if (dash.chart) renderRecent(dash.chart.latest || []);
}

function selected() {
    return dash.devices.find(row => row.id === dash.id);
}
function sensorOf(device) {
    return device?.sensors?.find(item => item.id === dash.sensor);
}
function live(label, online) {
    const indicator = $("liveFlag");
    if (indicator.textContent !== label) indicator.replaceChildren(document.createElement("span"), document.createTextNode(label));
    indicator.classList.toggle("down", !online);
}

function createMetricCards() {
    for (const metric of cardFields) {
        const meta = METRICS[metric];
        const featured = metric === "pm25";
        const card = button("", "card metric" + (featured ? " metric-feature" : ""), () => chooseMetric(metric, true));
        card.dataset.metric = metric;
        const heading = text("span", "", "metric-label");
        const badge = text("span", "", "reading-status");
        badge.hidden = true;
        heading.append(text("span", meta.name), badge);
        const reading = text("span", "", "metric-reading");
        const value = text("strong", "—", "metric-value");
        reading.append(value, text("span", meta.unit, "metric-unit"));
        card.append(heading, reading);
        if (featured) card.append(text("span", "查看趋势 →", "metric-shortcut"));
        metricCards.set(metric, {card, badge, value});
        $("metrics").append(card);
    }
}

function renderMetrics(device) {
    if (!metricCards.size) createMetricCards();
    const current = sensorOf(device);
    const latest = current?.latest;
    const fresh = dash.connected && current?.live === true;
    for (const [metric, {card, badge, value}] of metricCards) {
        const raw = latest?.values?.[metric];
        const state = fresh ? assess(metric, raw) : null;
        card.classList.toggle("cached", !!latest && !fresh);
        card.setAttribute("aria-pressed", String(dash.metric === metric));
        value.textContent = amount(raw, metric);
        badge.hidden = !state;
        if (state) {
            badge.dataset.level = card.dataset.level = state.level;
            badge.textContent = state.label;
        } else {
            delete card.dataset.level;
        }
    }
    $("readingsHeading").textContent = fresh ? "实时读数" : "最近读数";
    if (dash.connected && device) {
        live(fresh ? "实时更新" : device.status === "online" ? "等待有效读数" : statusNames[device.status] || "等待设备在线", fresh);
    }
    const age = latest ? Math.max(0, Date.now() + dash.serverOffset - latest.at_ms) : 0;
    $("lastUpdate").textContent = latest ? (fresh ? "采样 " : "上次有效采样 ") + formatTime(latest.at_ms) + " · " + durationLabel(age) + "前" :
        statusNames[current?.status] || "等待首条有效采样";
    const zero = dash.collectionKey === collectionKey() && dash.collection?.zero_duration_ms;
    $("zeroNotice").hidden = !(fresh && zero);
    $("zeroText").textContent = zero ? "PM1.0、PM2.5 和 PM10 已连续报零 " + durationLabel(zero) : "";
}

function signalReading(dbm) {
    if (!Number.isFinite(dbm)) return text("span", "未上报");
    const display = text("span", "", "signal-reading");
    const bars = text("span", "", "signal-bars");
    bars.setAttribute("aria-hidden", "true");
    for (const cut of [-90,-77,-66,-55]) bars.append(text("i", "", dbm >= cut ? "filled" : ""));
    display.append(bars, text("span", dbm + " dBm"));
    return display;
}

function renderDeviceView() {
    const choice = selected();
    const listKey = JSON.stringify([dash.id,dash.sensor,dash.devices.map(d => [d.id,d.name,d.area,d.status,d.sensors?.map(s=>[s.id,s.model])])]);
    if (listKey !== dash.choices) {
        dash.choices = listKey;
        $("deviceSelect").replaceChildren(...dash.devices.map(d=>option(d.id,d.area ? d.area + " · " + d.name : d.name)));
        $("deviceSelect").value = dash.id;
        const sensors = choice?.sensors || [];
        $("sensorSelect").replaceChildren(...sensors.map(s=>option(s.id,s.model || s.id)));
        $("sensorSelect").value = dash.sensor;
        $("sensorSelect").hidden = sensors.length < 2;
        $("sensorLabel").hidden = sensors.length < 2;
        const alternatives = dash.devices.filter(d=>d.id !== dash.id);
        $("deviceList").replaceChildren(...alternatives.map(d=>{
            const item = button("", "device-pick", () => chooseDevice(d.id));
            item.append(text("span", d.area ? d.area + " · " + d.name : d.name, "device-name"), tag(d.status));
            return item;
        }));
        $("deviceList").hidden = alternatives.length === 0;
    }
    const liveCount = dash.devices.filter(d => d.status === "online").length;
    $("deviceCount").hidden = dash.devices.length < 2;
    $("deviceCount").textContent = liveCount + "/" + dash.devices.length + " 在线";
    const current = sensorOf(choice);
    const items = [
        ["设备型号",choice?.model || "待上报"],
        ["传感器",current?.model || "等待上报"],
        ["接入方式",choice?.transport === "serial" ? "USB · " + (choice.reported_endpoint || choice.endpoint) : "局域网 HTTPS"],
        ["局域网 IP",choice?.ip || "未上报"],
        ["Wi-Fi 信号",signalReading(choice?.rssi_dbm)],
    ];
    if (choice?.last_seen) items.push(["最后通讯",formatTime(choice.last_seen)]);
    if (choice?.firmware) items.push(["固件",choice.firmware]);
    const detail = document.createElement("dl");
    for (const [key,value] of items) {
        const field = text("dd", "");
        field.append(value);
        detail.append(text("dt",key), field);
    }
    const lead = text("div", "", "device-lead");
    lead.append(text("strong", choice?.name || "等待设备"), tag(choice?.status));
    $("deviceDetail").replaceChildren(lead, detail);
    renderMetrics(choice);
}
function chooseDevice(id) {
    if (dash.id !== id) dash.sensor = "";
    dash.id = id;
    const device = selected();
    if (!sensorOf(device)) dash.sensor = device?.sensors?.[0]?.id || "";
    renderDeviceView();
    refreshHistory();
    refreshCollection();
}
async function refreshOverview() {
    if (dash.overviewBusy) return;
    dash.overviewBusy = true;
    try {
        const response = await api("/overview");
        $("readerLogin").hidden = true;
        message("overviewError","");
        dash.connected = true;
        dash.serverOffset = Number.isFinite(response.now_ms) ? response.now_ms - Date.now() : 0;
        dash.devices = response.devices || [];
        const count = response.active_alerts || 0;
        const alerts = $("openAlerts");
        const alertLabel = count ? `异常记录 · ${count}` : "异常记录";
        if (alerts.textContent !== alertLabel) alerts.textContent = alertLabel;
        alerts.classList.toggle("button-alert", count > 0);
        $("emptyOverview").hidden = dash.devices.length !== 0;
        $("overviewContent").hidden = dash.devices.length === 0;
        $("collectorFilter").hidden = dash.devices.length === 0;
        $("deviceSelect").disabled = dash.devices.length === 0;
        if (!dash.devices.length) {
            live("等待采集器", false);
            return;
        }
        if (!selected()) dash.id = dash.devices[0].id;
        if (!sensorOf(selected())) dash.sensor = selected()?.sensors?.[0]?.id || "";
        renderDeviceView();
        refreshHistory();
        refreshCollection();
    } catch (e) {
        live("连接中断",false);
        dash.connected = false;
        if (e.status === 401) {
            $("readerLogin").hidden = false;
            $("overviewContent").hidden = true;
            $("emptyOverview").hidden = true;
            $("collectorFilter").hidden = true;
        }
        message("overviewError", e.message || "暂时无法读取网关");
        renderMetrics(selected());
        renderCollection();
    } finally {
        dash.overviewBusy = false;
    }
}

function durationLabel(ms) {
    const seconds = Math.floor(ms / 1000);
    if (seconds < 60) return seconds + " 秒";
    const minutes = Math.floor(seconds / 60);
    if (minutes < 60) return minutes + " 分钟";
    const hours = Math.floor(minutes / 60), rest = minutes % 60;
    return hours + " 小时" + (rest ? " " + rest + " 分钟" : "");
}

function collectionKey() { return dash.id + "/" + dash.sensor; }

async function refreshCollection(force=false) {
    if (!dash.id) return;
    const key = collectionKey();
    if (key === dash.collectionKey && (dash.collectionAbort || !force && Date.now()-dash.collectionAt < 12000)) return;
    if (dash.collectionAbort) dash.collectionAbort.abort();
    const changed = key !== dash.collectionKey;
    if (changed) dash.collection = null;
    dash.collectionKey = key;
    if (changed) renderCollection();
    dash.collectionAt = Date.now();
    const request = new AbortController();
    dash.collectionAbort = request;
    const suffix = dash.sensor ? "?sensor=" + encodeURIComponent(dash.sensor) : "";
    try {
        const result = await api("/devices/" + encodeURIComponent(dash.id) + "/collection" + suffix, {signal:request.signal});
        if (request.signal.aborted) return;
        dash.collection = result;
        renderCollection();
        renderMetrics(selected());
        drawChart();
    } catch(e) {
        if (e.name !== "AbortError") renderCollection("暂时无法读取采集记录");
    } finally {
        if (dash.collectionAbort === request) dash.collectionAbort = null;
    }
}

function renderCollection(problem="") {
    const data = dash.collectionKey === collectionKey() ? dash.collection : null;
    const stats = $("collectionStats"), detail = $("collectionBody");
    const replay = {checking:"正在检查补传", recovering:"正在补传", caught_up:"补传已追平",
        retry:"等待重试补传", disconnected:"采集器连接中断", unavailable:"等待采集数据"};
    $("collectionState").textContent = problem || (!dash.connected ? "上次记录" : replay[data?.replay] || "正在读取");
    stats.replaceChildren();
    detail.replaceChildren();
    if (!data) return;
    const add = (value, unit) => {
        const line = document.createElement("div");
        line.append(text("strong",value),text("span",unit));
        stats.append(line);
    };
    if (Number.isFinite(data.coverage_pct)) add(data.coverage_pct.toFixed(1) + "%", "近 24 小时内有效时段");
    if (Number.isFinite(data.pm25_mean)) add(data.pm25_mean.toFixed(1), "有数据时段 PM2.5 均值 µg/m³");
    add(String(data.gap_count), "段缺口");
    add(String(data.recovered_count), "条已补传");
    if (data.from_ms) detail.append(text("p","统计起点 " + formatTime(data.from_ms) + "。每 10 秒有至少一条有效样本计入覆盖。"));
    if (data.sample_at_ms) detail.append(text("p","最近有效样本 " + formatTime(data.sample_at_ms)));
    if (data.warm_until_ms && dash.connected && data.warm_until_ms > Date.now() + dash.serverOffset) {
        detail.append(text("p","预热预计还有 " + Math.ceil((data.warm_until_ms-Date.now()-dash.serverOffset)/1000) + " 秒"));
    }
    if (data.uart_frame) {
        const frame = data.uart_frame;
        detail.append(text("p","UART 检查 " + formatTime(frame.checked_at_ms) + " · " +
            (frame.valid ? "收到校验有效帧" + (frame.sensor_error ? " · 传感器错误 " + frame.sensor_error : "") : "暂未收到有效帧")));
        if (frame.valid && frame.counts_per_0_1l?.length === 4) {
            detail.append(text("p","每 0.1 L 颗粒计数（≥0.3 / 0.5 / 1.0 / 2.5 µm）" + frame.counts_per_0_1l.join(" / ")));
        }
    }
    for (const [label,spans] of [["最近的采样缺口",data.gaps],["最近补传的时段",data.recovered]]) {
        if (!spans?.length) continue;
        detail.append(text("p",label));
        const list = document.createElement("ul");
        for (const span of [...spans].reverse()) {
            const when = formatTime(span.from_ms) + (span.to_ms === span.from_ms ? "" : " ～ " + formatTime(span.to_ms));
            list.append(text("li",when + (span.samples ? " · " + span.samples + " 条" : "")));
        }
        detail.append(list);
    }
}

function chooseMetric(metric, reveal=false) {
    if (dash.metric !== metric) {
        dash.metric = metric;
        renderMetricTabs();
        renderMetrics(selected());
        refreshHistory();
    }
    if (reveal) {
        $("trendPanel").scrollIntoView({block:"nearest"});
        $("chartHeading").focus({preventScroll:true});
    }
}

function renderMetricTabs() {
    const tabs = $("metricTabs");
    if (!tabs.childElementCount) {
        for (const id of cardFields) {
            const control = button(METRICS[id].name, "", () => chooseMetric(id));
            control.dataset.metric = id;
            tabs.append(control);
        }
    }
    for (const control of tabs.children) control.setAttribute("aria-pressed", String(control.dataset.metric === dash.metric));
}

function renderRecent(samples) {
    const table = $("samples");
    if (!samples.length) { emptyTable(table,6,"暂无采样记录");return; }
    const rows = samples.map(item=>{
        const tr = document.createElement("tr");
        tr.append(text("td",formatTime(item.at_ms)));
        for (const id of ["pm1","pm25","pm10","temperature","humidity"]) {
            const raw = item.values?.[id];
            const state = assess(id, raw);
            const td = document.createElement("td");
            const reading = text("span", amount(raw, id), "sample-value");
            if (state) {
                reading.dataset.level = state.level;
                reading.title = state.label;
                td.setAttribute("aria-label", reading.textContent + " " + state.label);
            }
            td.append(reading);
            tr.append(td);
        }
        return tr;
    });
    table.replaceChildren(...rows);
}

async function refreshHistory() {
    if (!dash.id) return;
    const params = new URLSearchParams({range:dash.range,metric:dash.metric});
    if (dash.sensor) params.set("sensor",dash.sensor);
    const key = dash.id + "?" + params.toString();
    if (dash.chartAbort && dash.key === key) return;
    if (dash.chartAbort) dash.chartAbort.abort();
    if (dash.key !== key) {
        dash.chart = null;
        dash.pointer = null;
        renderRecent([]);
        drawChart();
    }
    const request = new AbortController();
    dash.chartAbort = request;
    dash.key = key;
    try {
        const window = await api("/devices/" + encodeURIComponent(dash.id) + "/samples?" + params,{signal:request.signal});
        if (request.signal.aborted) return;
        dash.chart = window;
        renderRecent(window.latest || []);
        drawChart();
    } catch(e) {
        if (e.name !== "AbortError") {
            dash.chart = null;
            drawChart("暂时无法获取历史数据");
        }
    } finally {
        if (dash.chartAbort === request) dash.chartAbort = null;
    }
}

function chartAxis(metric, points) {
    const [defaultMin, defaultMax, defaultStep] = metric.axis;
    const values = points.map(p=>p.value);
    const low = Math.min(defaultMin, ...values), high = Math.max(defaultMax, ...values);
    if (low === defaultMin && high === defaultMax) return [defaultMin, defaultMax, defaultStep];
    const targetStep = (high-low)/5;
    const base = 10 ** Math.floor(Math.log10(targetStep));
    const step = [1,2,2.5,5,10].map(n=>n*base).find(n=>n>=targetStep) || 10*base;
    return [low < defaultMin ? Math.floor(low/step)*step : defaultMin,
        high > defaultMax ? Math.ceil(high/step)*step : defaultMax, step];
}

function drawChart(error) {
    const canvas = $("trendCanvas");
    const bar = $("chartEmpty");
    const tip = $("chartTooltip");
    const data = dash.chart;
    const metric = METRICS[dash.metric];
    const points = (data?.series || []).filter(p=>Number.isFinite(p.value) && Number.isFinite(p.at_ms));
    const rect = canvas.getBoundingClientRect();
    const width = rect.width;
    const height = rect.height;
    if (width < 60 || height < 60) return;
    const scale = Math.min(window.devicePixelRatio || 1, 2);
    const scaledWidth = Math.round(width * scale), scaledHeight = Math.round(height * scale);
    if (canvas.width !== scaledWidth) canvas.width = scaledWidth;
    if (canvas.height !== scaledHeight) canvas.height = scaledHeight;
    const ctx = canvas.getContext("2d");
    ctx.setTransform(scale,0,0,scale,0,0);
    ctx.clearRect(0,0,width,height);
    tip.hidden = true;
    dash.plotted = [];
    bar.hidden = points.length > 0;
    const unit = metric.unit;
    $("chartSubtitle").textContent = unit;
    if (!points.length) {
        canvas.setAttribute("aria-label", metric.name + " 历史折线图");
        bar.textContent = error || "选定时段内暂无数据";
        return;
    }
    const bucket = data.bucket_ms % 60000 === 0 ? data.bucket_ms / 60000 + " 分钟" : data.bucket_ms / 1000 + " 秒";
    $("chartSubtitle").textContent += " · " + bucket + "均值";
    const left = 45, right = width - 17, top = 17, bottom = height - 31;
    const [minY,maxY,step] = chartAxis(metric, points);
    canvas.setAttribute("aria-label", metric.name + " 历史折线图，纵轴 " + minY + " 至 " + maxY + " " + unit);
    const minX = data.from_ms;
    const maxX = Math.max(data.to_ms,points.at(-1).at_ms+data.bucket_ms);
    const x = v=>left+(v-minX)/(maxX-minX)*(right-left);
    const y = v=>bottom-(v-minY)/(maxY-minY)*(bottom-top);
    const gaps = dash.collectionKey === collectionKey() && dash.collection?.gaps || [];
    ctx.fillStyle = "#e5e8e4";
    let gapVisible = false;
    for (const gap of gaps) {
        const begin = Math.max(gap.from_ms, minX), end = Math.min(gap.to_ms,maxX);
        if (begin < end) {
            ctx.fillRect(x(begin),top,Math.max(1,x(end)-x(begin)),bottom-top);
            gapVisible = true;
        }
    }
    if (gapVisible) $("chartSubtitle").textContent += " · 灰带为采样缺口";
    ctx.textBaseline="middle";
    ctx.font="11px Inter, system-ui, sans-serif";
    ctx.strokeStyle="#e2ebe6";
    ctx.fillStyle="#587264";
    ctx.textAlign="right";
    const decimals = step >= 1 ? (step % 1 ? 1 : 0) : Math.min(4, -Math.floor(Math.log10(step)));
    const ticks = [minY];
    for (let value = (Math.floor(minY/step)+1)*step; value < maxY; value += step) {
        if (value-minY >= step/2 && maxY-value >= step/2) ticks.push(value);
    }
    ticks.push(maxY);
    for (const value of ticks) {
        const row = y(value);
        ctx.beginPath();
        ctx.moveTo(left,row);
        ctx.lineTo(right,row);
        ctx.stroke();
        ctx.fillText(Math.abs(value)<step/100?"0":parseFloat(value.toFixed(decimals)).toString(),left-9,row);
    }
    const tickCount = width < 470 ? 4 : 6;
    ctx.textAlign="center";
    for (let tick=0; tick<tickCount; tick++) {
        const at = minX + (maxX-minX)*tick/(tickCount-1);
        ctx.fillText((maxX-minX<300_000 ? dateSeconds : dateShort).format(at),x(at),bottom+16);
    }
    const coords=points.map(p=>({x:x(Math.max(p.at_ms,minX)),y:y(p.value),point:p}));
    dash.plotted=coords;
    const segments=[];
    let prev=null;
    for (const coord of coords) {
        if (!prev || coord.point.at_ms-prev.point.at_ms>data.bucket_ms*1.5 ||
            gaps.some(gap=>prev.point.at_ms<gap.to_ms && coord.point.at_ms>gap.from_ms)) segments.push([]);
        segments.at(-1).push(coord);
        prev=coord;
    }
    ctx.lineJoin="round";
    ctx.lineCap="round";
    ctx.lineWidth=2.3;
    for (const series of segments) {
        const first=series[0], last=series.at(-1);
        if (series.length>1) {
            ctx.beginPath();ctx.moveTo(first.x,bottom);ctx.lineTo(first.x,first.y);
            for (const p of series.slice(1)) ctx.lineTo(p.x,p.y);
            ctx.lineTo(last.x,bottom);ctx.closePath();
            const area=ctx.createLinearGradient(0,top,0,bottom);
            area.addColorStop(0,metric.color + "32");area.addColorStop(1,metric.color + "04");
            ctx.fillStyle=area;ctx.fill();
            ctx.beginPath();ctx.moveTo(first.x,first.y);
            for (const p of series.slice(1)) ctx.lineTo(p.x,p.y);
            ctx.strokeStyle=metric.color;ctx.stroke();
        }
        if (coords.length < 27 || series.length === 1) {
            ctx.fillStyle=metric.color;
            for (const p of series) { ctx.beginPath();ctx.arc(p.x,p.y,series.length===1?4:2.7,0,Math.PI*2);ctx.fill(); }
        }
    }
    if (dash.pointer !== null) {
        const nearest = coords.reduce((best,p)=>Math.abs(p.x-dash.pointer)<Math.abs(best.x-dash.pointer)?p:best,coords[0]);
        ctx.beginPath();ctx.moveTo(nearest.x,top);ctx.lineTo(nearest.x,bottom);
        ctx.setLineDash([3,4]);ctx.strokeStyle="#9cb1a5";ctx.lineWidth=1;ctx.stroke();ctx.setLineDash([]);
        ctx.beginPath();ctx.arc(nearest.x,nearest.y,4.5,0,Math.PI*2);ctx.fillStyle=metric.color;ctx.fill();
        tip.textContent=formatTime(nearest.point.at_ms)+"　"+amount(nearest.point.value,dash.metric)+" "+unit;
        tip.hidden=false;
        const half = tip.offsetWidth/2+3;
        tip.style.left = Math.max(half,Math.min(width-half,nearest.x))+"px";
        tip.style.top = Math.max(38,nearest.y-9)+"px";
    }
}

async function showAlerts() {
    const dialog = $("alertsDialog");
    const rows = $("alertRows");
    emptyTable(rows, 4, "正在读取异常记录");
    dialog.showModal();
    try {
        const {alerts} = await api("/alerts");
        if (!alerts.length) { emptyTable(rows, 4, "暂无异常记录"); return; }
        rows.replaceChildren(...alerts.map(item => {
            const line = document.createElement("tr");
            const device = item.name + (item.sensor_id ? " · " + item.sensor_id : "");
            const end = item.end_reason === "paused" ? "设备已停用" : item.ended_at_ms ? formatTime(item.ended_at_ms) : "仍在发生";
            line.append(text("td", device), text("td", alertNames[item.kind] || "采集异常"),
                text("td", formatTime(item.started_at_ms)), text("td", end));
            return line;
        }));
    } catch (error) {
        emptyTable(rows, 4, error.status === 404 ? "当前网关版本未提供异常记录" : "暂时无法读取异常记录");
    }
}
function initOverview() {
    renderMetricTabs();
    loadReferences();
    $("deviceSelect").addEventListener("change",e=>chooseDevice(e.target.value));
    $("sensorSelect").addEventListener("change",e=>{ dash.sensor=e.target.value;renderDeviceView();refreshHistory();refreshCollection(); });
    $("timeFilters").addEventListener("click",e=>{
        const control=e.target.closest("[data-range]");
        if (!control) return;
        dash.range = control.dataset.range;
        for (const button of e.currentTarget.querySelectorAll("button")) button.setAttribute("aria-pressed",String(button===control));
        refreshHistory();
    });
    $("applyReader").onclick = () => {
        sessionStorage.setItem("collector-read-token",$("readerToken").value.trim());
        $("readerToken").value="";
        refreshOverview();
    };
    $("readerToken").addEventListener("keydown", e=>{if(e.key==="Enter") $("applyReader").click()});
    $("refresh").onclick = () => { refreshOverview(); refreshCollection(true); };
    $("openAlerts").onclick = showAlerts;
    $("closeAlerts").onclick = () => $("alertsDialog").close();
    $("referenceOpen").onclick = () => $("metricReference").showModal();
    $("referenceClose").onclick = () => $("metricReference").close();
    $("zeroCheck").onclick = () => {
        const details = $("collectionDetails");
        details.open = true;
        details.scrollIntoView({block:"center"});
        details.querySelector("summary").focus({preventScroll:true});
        refreshCollection(true);
    };
    const canvas=$("trendCanvas");
    canvas.addEventListener("pointermove",e=>{ dash.pointer=e.clientX-canvas.getBoundingClientRect().left;drawChart(); });
    canvas.addEventListener("pointerleave",()=>{ dash.pointer=null;drawChart(); });
    new ResizeObserver(()=>drawChart()).observe($("chartArea"));
    refreshOverview();
    setInterval(refreshOverview,2500);
}

async function confirmAction(title, detail) {
    const dialog = $("confirmDialog");
    $("confirmTitle").textContent=title;
    $("confirmHelp").textContent=detail;
    return new Promise(resolve => {
        dialog.returnValue="cancel";
        dialog.addEventListener("close",()=>resolve(dialog.returnValue==="yes"),{once:true});
        dialog.showModal();
    });
}

const admin = { editing:null, replacing:null, transport:"lan", diagnosticDevice:"", diagnosticBusy:false };
function adminMessage(content) { message("deviceFormError",content); }
async function loadDevices() {
    try {
        const response=await api("/admin/devices");
        message("adminError","");
        $("adminCount").textContent = response.devices.length + " 台已添加";
        const table=$("adminRows");
        if (!response.devices.length) { emptyTable(table,6,"还没有采集器，点击「添加采集器」开始。");return; }
        const rows=response.devices.map(d=>{
            const row=document.createElement("tr");
            const name=document.createElement("td");
            name.append(text("span",d.name,"device-name"),text("small",d.area || d.id,"muted"));
            const transport=document.createElement("td");
            transport.append(connectionTag(d),text("small",d.reported_endpoint || d.endpoint,"muted mono"));
            const sensors=text("td",d.sensors?.map(sensor=>sensor.model || sensor.id).join("、") || "等待上报");
            const state=document.createElement("td");
            state.append(tag(d.status));
            if (d.error) state.append(text("small",d.error,"muted"));
            const actions=document.createElement("td");
            const items=text("div","","operations");
            items.append(
                button("设备日志","button quiet",()=>openDiagnostics(d)),
                button("编辑","button quiet",()=>openEditor(d)),
                button(d.enabled?"停用":"启用","button quiet",()=>toggleDevice(d)),
                button("删除","button quiet remove",()=>removeDevice(d))
            );
            if (d.transport === "serial") items.prepend(button("切换到 Wi-Fi","button quiet",()=>openEditor(d,true)));
            actions.append(items);
            row.append(name,transport,sensors,state,text("td",formatTime(d.last_seen)),actions);
            return row;
        });
        table.replaceChildren(...rows);
    } catch(e) { message("adminError",e.message); }
}

const eventNames = ["", "设备启动", "Wi-Fi 已连接", "Wi-Fi 断开", "Wi-Fi 配置失败", "Wi-Fi 配置已保存",
    "网关对时", "手机对时", "传感器预热", "传感器恢复采样", "传感器离线", "传感器报错",
    "UART 读取错误", "采样写入失败", "采样写入恢复", "UART 读取恢复", "公网 SNTP 对时",
    "启动时 NVS 不可用", "启动时采样存储不可用", "启动时网络初始化失败", "退出配网并恢复已保存 Wi-Fi",
    "加载或迁移 Wi-Fi 配置失败"];

function eventDetail(event) {
    if (event.code === 6 || event.code === 7 || event.code === 16) {
        if (event.detail === -2147483648) return "建立 UTC 时间";
        return "校正 " + (event.detail > 0 ? "+" : "") + event.detail + " 秒";
    }
    if (event.code === 1) return "复位原因码 " + event.detail;
    if (event.code === 3) return "断开原因码 " + event.detail;
    if (event.code === 11) return "传感器错误 0x" + event.detail.toString(16).padStart(2,"0");
    return event.detail ? "代码 " + event.detail : "—";
}

async function loadDiagnostics() {
    const id = admin.diagnosticDevice;
    if (!id || admin.diagnosticBusy) return;
    admin.diagnosticBusy = true;
    try {
        const data = await api("/admin/devices/" + encodeURIComponent(id) + "/diagnostics");
        if (id !== admin.diagnosticDevice) return;
        const clock = {synced:"已同步", pending:"等待同步", retry:"等待重试"};
        $("diagnosticClock").textContent = data.connected && data.protocol ? clock[data.clock] || "等待同步" : data.connected ? "等待诊断协议" : "设备未连接";
        message("diagnosticSyncTime", data.last_sync_ms ? "上次成功 " + formatTime(data.last_sync_ms) : "");
        $("diagnosticLogCount").textContent = data.logs_read_ms ? "最近 " + data.events.length + " 条" : "等待设备日志";
        message("diagnosticReadTime",data.logs_read_ms ? "读取于 " + formatTime(data.logs_read_ms) : "");
        message("diagnosticError", [data.clock_error,data.logs_error].filter(Boolean).join("。"));
        if (!data.events.length) { emptyTable($("diagnosticEvents"),4,"暂无设备事件"); return; }
        $("diagnosticEvents").replaceChildren(...data.events.map(event=>{
            const row = document.createElement("tr");
            row.append(text("td", event.utc_seconds ? formatTime(event.utc_seconds*1000) : "校时前"),
                text("td", "#" + event.boot + " / " + event.uptime_seconds + " 秒"),
                text("td", eventNames[event.code] || "事件 " + event.code), text("td",eventDetail(event)));
            return row;
        }));
    } catch(e) {
        if (id === admin.diagnosticDevice) message("diagnosticError",e.message);
    } finally { admin.diagnosticBusy = false; }
}

function openDiagnostics(device) {
    admin.diagnosticDevice = device.id;
    $("diagnosticDevice").textContent = device.name;
    $("diagnosticClock").textContent = $("diagnosticLogCount").textContent = "正在读取";
    for (const id of ["diagnosticSyncTime","diagnosticReadTime","diagnosticError"]) message(id, "");
    emptyTable($("diagnosticEvents"),4,"正在读取设备事件");
    $("diagnosticDialog").showModal();
    loadDiagnostics();
}
function switchTransport(value) {
    if (admin.replacing) value = "lan";
    admin.transport=value;
    $("serialField").hidden=value!=="serial";
    $("lanFields").hidden=value!=="lan";
    for (const item of $("transportTabs").querySelectorAll("button")) {
        item.setAttribute("aria-pressed",String(item.dataset.transport===value));
    }
    adminMessage("");
}
async function scanSerial() {
    const list=$("serialPort");
    list.replaceChildren(option("","正在扫描…"));
    try {
        const [found,current]=await Promise.all([api("/admin/discovery"),api("/admin/devices")]);
        const known=new Set(current.devices.map(d=>d.id));
        const options=found.candidates.filter(c=>!known.has(c.id));
        list.replaceChildren(...(options.length
           ? options.map(c=>option(c.endpoint,c.endpoint + " · " + c.name))
           : [option("",found.candidates.length ? "检测到的设备已添加" : "未检测到 Espressif 串口")]));
    } catch(e) {
        list.replaceChildren(option("","扫描失败"));
        adminMessage(e.message);
    }
}
async function scanNetwork() {
    const wrap=$("lanResults");
    const scan=$("scanLAN");
    wrap.hidden=false;
    scan.disabled=true;
    wrap.textContent="正在发现同一局域网的采集器…";
    try {
        const {candidates}=await api("/admin/discovery?transport=lan");
        if (!candidates.length) { wrap.textContent="暂无符合协议的设备。可手动填写已知地址。"; return; }
        wrap.replaceChildren(...candidates.map(c=>button(c.name+" · "+c.endpoint,"button quiet",()=>{
            $("lanAddress").value=c.endpoint;
            $("remoteID").value=c.id;
            wrap.hidden=true;
            $("collectorPin").focus();
        })));
    } catch(e) { wrap.textContent=e.message; }
    finally { scan.disabled=false; }
}
function useCollectorCode() {
    try {
        const code=JSON.parse($("lanCode").value.trim());
        if (code.type!=="esp-collector" || code.v!==1 || !/^[a-z0-9_.-]{1,64}$/i.test(code.device_id) ||
            !/^[0-9a-f]{64}$/.test(code.pin) || !/^[0-9a-f]{64}$/.test(code.token)) throw new Error();
        $("remoteID").value=code.device_id;
        $("collectorPin").value=code.pin;
        $("collectorToken").value=code.token;
        if (code.endpoint) $("lanAddress").value=code.endpoint;
        $("lanCode").value="";
        adminMessage("");
        if (!code.endpoint) scanNetwork();
        return true;
    } catch(e) { adminMessage("请粘贴 App 从采集器读取的连接码。"); return false; }
}
function openEditor(device, migrate=false) {
    admin.editing=device && !migrate ? device : null;
    admin.replacing=migrate ? device : null;
    $("deviceForm").reset();
    $("addFields").hidden=Boolean(admin.editing);
    $("transportTabs").hidden=migrate;
    $("dialogTitle").textContent=migrate?"切换到 Wi-Fi":device?"编辑采集器":"添加采集器";
    $("dialogHelp").textContent=migrate?"绑定同一台采集器，历史数据将接续原有记录。":device?"更新采集器的名称和位置。":"在同一局域网发现采集器，填入设备连接码后绑定。";
    $("submitDevice").textContent=migrate?"绑定并切换":device?"保存":"绑定并添加";
    $("deviceName").value=device?.name || "";
    $("deviceArea").value=device?.area || "";
    $("lanResults").hidden=true;
    switchTransport("lan");
    $("deviceDialog").showModal();
    if (!admin.editing) scanNetwork();
}
async function submitDevice(event) {
    event.preventDefault();
    adminMessage("");
    const data={name:$("deviceName").value,area:$("deviceArea").value};
    const existing=admin.editing;
    let url="/admin/devices";
    if (existing) url+="/"+encodeURIComponent(existing.id);
    else if (admin.transport==="serial") {
        data.transport="serial";
        data.endpoint=$("serialPort").value;
        if (!data.endpoint) { adminMessage("请选择一个可用的串口采集器。");return; }
    } else {
        if ($("lanCode").value.trim() && !useCollectorCode()) return;
        data.transport="lan";
        data.endpoint=$("lanAddress").value;
        data.remote_id=$("remoteID").value;
        data.pin=$("collectorPin").value;
        data.token=$("collectorToken").value;
        if (admin.replacing) data.replace_id=admin.replacing.id;
        if (!data.endpoint || !data.remote_id || !data.pin || !data.token) {
            adminMessage("请输入地址、设备 ID、公钥指纹和采集器读取令牌。");return;
        }
    }
    $("submitDevice").disabled=true;
    try {
        await api(url,{method:existing?"PATCH":"POST",body:data});
        $("deviceDialog").close();
        toast(existing?"采集器信息已保存":"采集器已添加");
        loadDevices();
    } catch(e) { adminMessage(e.message); }
    finally { $("submitDevice").disabled=false; }
}
async function toggleDevice(device) {
    try {
        await api("/admin/devices/"+encodeURIComponent(device.id),{method:"PATCH",body:{enabled:!device.enabled}});
        toast(device.enabled?"已停止采集":"已启用采集");
        loadDevices();
    } catch(e) { toast(e.message); }
}
async function removeDevice(device) {
    if (!await confirmAction("删除采集器","将从网关移除「"+device.name+"」及其网关历史记录。")) return;
    try {
        await api("/admin/devices/"+encodeURIComponent(device.id),{method:"DELETE"});
        toast("已从网关删除采集器");
        loadDevices();
    } catch(e) { toast(e.message); }
}
async function downloadBackup(e) {
    const control = e.currentTarget;
    control.disabled = true;
    control.textContent = "正在备份…";
    try {
        const response = await fetch("/api/v1/admin/backup", {method:"POST", headers:{"X-Gateway-Web":"1"}, cache:"no-store"});
        if (!response.ok) throw new Error((await response.json()).error || "备份失败");
        const file = await response.blob();
        const link = document.createElement("a");
        link.href = URL.createObjectURL(file);
        link.download = response.headers.get("Content-Disposition")?.match(/filename="([^"]+)"/)?.[1] || "collector-gateway-backup.zip";
        link.click();
        const url = link.href;
        setTimeout(() => URL.revokeObjectURL(url), 30000);
        toast("备份已生成");
    } catch (err) {
        toast(err.message || "备份失败");
    } finally {
        control.disabled = false;
        control.textContent = "下载备份";
    }
}
async function loadBackupStatus() {
    const indicator = $("backupStatus");
    try {
        const value = await api("/admin/backup-status");
        if (!value.enabled) indicator.textContent = "自动备份未启用";
        else if (value.last_success_ms) indicator.textContent = "最近备份 " + formatTime(value.last_success_ms);
        else indicator.textContent = "等待首次自动备份";
        if (value.enabled && value.error) indicator.textContent += " · 最近自动备份有错误";
        indicator.title = value.error || "";
    } catch {
        indicator.textContent = "无法读取自动备份状态";
    }
}
function initDevices() {
    $("addDevice").onclick=()=>openEditor(null);
    $("downloadBackup").onclick=downloadBackup;
    $("adminRefresh").onclick=loadDevices;
    $("closeDevice").onclick=$("cancelDevice").onclick=()=>$("deviceDialog").close();
    $("transportTabs").onclick=e=>{
        const b=e.target.closest("[data-transport]");
        if (!b) return;
        switchTransport(b.dataset.transport);
        if (admin.transport==="serial") scanSerial(); else scanNetwork();
    };
    $("scanSerial").onclick=scanSerial;
    $("scanLAN").onclick=scanNetwork;
    $("useLanCode").onclick=useCollectorCode;
    $("deviceForm").addEventListener("submit",submitDevice);
    $("deviceDialog").addEventListener("close",()=>{ $("collectorToken").value=""; $("lanCode").value=""; });
    $("closeDiagnostics").onclick = () => $("diagnosticDialog").close();
    $("diagnosticDialog").addEventListener("close",()=>{ admin.diagnosticDevice = ""; });
    setInterval(loadDiagnostics, 5000);
    setInterval(loadBackupStatus, 30000);
    loadBackupStatus();
    loadDevices();
}

async function loadTokens() {
    try {
        const {tokens}=await api("/admin/tokens");
        message("accessError","");
        $("tokenCount").textContent=tokens.length+" 个令牌";
        if (!tokens.length) { emptyTable($("tokenRows"),5,"暂无 App 访问令牌");return; }
        $("tokenRows").replaceChildren(...tokens.map(item=>{
            const row=document.createElement("tr");
            const scope=document.createElement("td");
            scope.append(text("span","只读","tag readonly"));
            const action=document.createElement("td");
            const controls = text("div", "", "row");
            controls.append(button("授权添加","button quiet",event=>issueEnrollment(item,event.currentTarget)),
                button("撤销","button quiet",()=>revokeToken(item)));
            action.append(controls);
            row.append(text("td",item.name),text("td",item.prefix+"…","mono"),scope,text("td",formatTime(item.created_at_ms)),action);
            return row;
        }));
    } catch(e) { message("accessError",e.message); }
}
async function issueEnrollment(item, control) {
    control.disabled = true;
    try {
        const {code,expires_at_ms} = await api("/admin/tokens/" + encodeURIComponent(item.id) + "/enrollment", {method:"POST"});
        $("enrollHelp").textContent = `在「${item.name}」的 App 内输入此码。有效至 ${formatTime(expires_at_ms)}。`;
        $("enrollCode").value = code;
        $("enrollDialog").showModal();
    } catch (error) {
        toast(error.message);
    } finally {
        control.disabled = false;
    }
}
async function revokeToken(item) {
    if (!await confirmAction("撤销令牌","使用「"+item.name+"」的 App 将失去访问权限。")) return;
    try {
        await api("/admin/tokens/"+encodeURIComponent(item.id),{method:"DELETE"});
        clearIssuedConnection();
        toast("令牌已撤销");
        loadTokens();
    } catch(e) { toast(e.message); }
}
let issuedPairing = "";
function clearIssuedConnection() {
    issuedPairing = "";
    $("tokenResult").hidden = true;
    $("issuedToken").value = "";
    $("pairingQr").removeAttribute("src");
    $("pairingQr").hidden = true;
    $("pairingBox").hidden = true;
}
function initAccess() {
    $("apiBase").textContent=location.origin+"/api/v1";
    api("/status").then(status => {
        const address = status.app_url;
        $("appEndpoint").textContent = address ? address : (status.app_error || "启动网关时设置 -app-listen 可启用扫码");
        if (address && status.app_discovery_error) $("appEndpoint").textContent += " · " + status.app_discovery_error;
        if (address) $("apiBase").textContent = address + "/api/v1";
    }).catch(err => { $("appEndpoint").textContent = err.message; });
    $("tokenForm").addEventListener("submit",async e=>{
        e.preventDefault();
        const submit=e.currentTarget.querySelector("[type=submit]");
        submit.disabled=true;
        clearIssuedConnection();
        try {
            const result=await api("/admin/tokens",{method:"POST",body:{name:$("tokenName").value}});
            $("issuedToken").value=result.token;
            issuedPairing = result.pairing || "";
            $("pairingBox").hidden = !issuedPairing;
            if (result.qr_png) {
                $("pairingQr").src = "data:image/png;base64," + result.qr_png;
                $("pairingQr").hidden = false;
            }
            $("tokenResult").hidden=false;
            $("tokenForm").reset();
            loadTokens();
        } catch(err) { message("accessError",err.message); }
        finally { submit.disabled=false; }
    });
    $("copyToken").onclick=async()=>{
        const field=$("issuedToken");
        try { await navigator.clipboard.writeText(field.value);toast("令牌已复制"); }
        catch { field.select();toast("请复制已选中的令牌"); }
    };
    $("copyPairing").onclick=async()=>{
        try { await navigator.clipboard.writeText(issuedPairing); toast("连接码已复制"); }
        catch { toast("复制失败，请扫描网关二维码"); }
    };
    $("closeEnrollment").onclick = () => $("enrollDialog").close();
    $("enrollDialog").addEventListener("close", () => { $("enrollCode").value = ""; });
    $("copyEnrollment").onclick = async () => {
        const field = $("enrollCode");
        try { await navigator.clipboard.writeText(field.value); toast("授权码已复制"); }
        catch { field.select(); }
    };
    loadTokens();
}

statusCheck();
if (mode === "overview") initOverview();
if (mode === "devices") initDevices();
if (mode === "access") initAccess();
