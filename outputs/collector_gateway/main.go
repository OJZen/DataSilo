package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

//go:embed web/*
var assets embed.FS

const version = "0.7.0"
const retention = 7

type deviceView struct {
	deviceConfig
	Status           string        `json:"status"`
	LastSeen         *time.Time    `json:"last_seen,omitempty"`
	ReportedEndpoint string        `json:"reported_endpoint,omitempty"`
	IP               string        `json:"ip,omitempty"`
	Firmware         string        `json:"firmware,omitempty"`
	RSSI             *int          `json:"rssi_dbm,omitempty"`
	Sensors          []sensorState `json:"sensors"`
	Error            string        `json:"error,omitempty"`
}
type gateway struct {
	storage    *storage
	dataDir    string
	backupDir  string
	collectors *collectorSet
	assets     fs.FS
	mutations  sync.Mutex
	appAccess  *appAccess
	appError   string
	enrollment map[string]enrollmentGrant
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8791", "gateway address")
	data := flag.String("data", "gateway-data", "private local data directory")
	serialPort := flag.String("serial", "", "register one currently connected Espressif USB serial port on first use")
	cert := flag.String("tls-cert", "", "HTTPS certificate PEM")
	key := flag.String("tls-key", "", "HTTPS private key PEM")
	appListen := flag.String("app-listen", "", "auto:port or IP:port for the Android app's read-only HTTPS listener")
	monitorListen := flag.String("monitor-listen", "", "private IPv4:port for the authenticated HTTPS dashboard")
	backup := flag.String("backup", "", "write a consistent backup to a new ZIP file and exit")
	restore := flag.String("restore", "", "restore a backup ZIP to a new -data directory and exit")
	backupDir := flag.String("backup-dir", "", "directory for daily automatic backups (keeps seven)")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *backup != "" && *restore != "" {
		log.Fatal("请分别执行备份和恢复")
	}
	if *backup != "" {
		if err := saveGatewayBackup(ctx, *data, *backup); err != nil {
			log.Fatalf("备份失败：%v", err)
		}
		fmt.Println("已保存备份", *backup)
		return
	}
	if *restore != "" {
		if err := restoreGatewayBackup(*restore, *data); err != nil {
			log.Fatalf("恢复失败：%v", err)
		}
		fmt.Println("已恢复到", *data)
		return
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatal(err)
	}
	secure := *cert != "" && *key != ""
	if (*cert == "") != (*key == "") || (!isLoopbackHost(host) && !secure) {
		log.Fatal("在非回环地址监听时，请同时提供 -tls-cert 和 -tls-key")
	}
	db, err := openStorage(*data)
	if err != nil {
		log.Fatal(err)
	}
	defer db.close()
	web, err := fs.Sub(assets, "web")
	if err != nil {
		log.Fatal(err)
	}
	gateway := &gateway{storage: db, dataDir: *data, backupDir: *backupDir, collectors: newCollectors(ctx, db), assets: web}
	if *serialPort != "" {
		if err := gateway.registerInitialSerial(*serialPort); err != nil {
			log.Fatal(err)
		}
	}
	configs, err := db.configs()
	if err != nil {
		log.Fatal(err)
	}
	for _, d := range configs {
		gateway.collectors.configure(d)
	}
	var monitorServer *http.Server
	if *monitorListen != "" {
		monitorServer, err = gateway.startMonitor(*monitorListen)
		if err != nil {
			log.Fatal(err)
		}
	}
	var appServer *http.Server
	if *appListen != "" {
		appServer, err = gateway.startAppAccess(ctx, *appListen, *data)
		if err != nil {
			gateway.appError = err.Error()
			log.Printf("App 接入未启动：%v", err)
		}
	}
	var background sync.WaitGroup
	background.Add(1)
	go func() {
		defer background.Done()
		gateway.runAlerts(ctx)
	}()
	if *backupDir != "" {
		background.Add(1)
		go func() {
			defer background.Done()
			gateway.runBackups(ctx)
		}()
	}

	go func() {
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			if err := db.prune(time.Now().Add(-retention * 24 * time.Hour)); err != nil {
				log.Print(err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	server := &http.Server{Addr: *listen, Handler: gateway.routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if appServer != nil {
			appServer.Shutdown(shutdown)
		}
		if monitorServer != nil {
			monitorServer.Shutdown(shutdown)
		}
		server.Shutdown(shutdown)
		gateway.collectors.close()
	}()
	scheme := "http"
	if secure {
		scheme = "https"
	}
	log.Printf("采集网关 %s  %s://%s", version, scheme, *listen)
	if secure {
		err = server.ListenAndServeTLS(*cert, *key)
	} else {
		err = server.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	stop()
	<-shutdownDone
	background.Wait()
}

func (g *gateway) registerInitialSerial(port string) error {
	candidates, err := serialCandidates()
	if err != nil {
		return err
	}
	for _, item := range candidates {
		if !strings.EqualFold(item.Endpoint, port) {
			continue
		}
		configs, err := g.storage.configs()
		if err != nil {
			return err
		}
		for _, cfg := range configs {
			if cfg.ID == item.ID {
				return nil
			}
		}
		return g.storage.recordConfig(deviceConfig{ID: item.ID, Name: "PMS5003T 采集器", Transport: "serial",
			Endpoint: item.Endpoint, Enabled: true, Model: item.Name, USBKey: item.USBKey})
	}
	return fmt.Errorf("串口 %s 上没有检测到 Espressif USB 采集器", port)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
func localRequest(r *http.Request) bool {
	source, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !isLoopbackHost(source) {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return isLoopbackHost(strings.Trim(host, "[]"))
}
func browserMutation(r *http.Request) bool {
	if r.Header.Get("X-Gateway-Web") != "1" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return origin == "" || strings.EqualFold(origin, scheme+"://"+r.Host)
}

type action func(http.ResponseWriter, *http.Request) error

func (g *gateway) allowRead(next action) action {
	remote := g.requireApp(next)
	return func(w http.ResponseWriter, r *http.Request) error {
		if !localRequest(r) {
			return remote(w, r)
		}
		return next(w, r)
	}
}
func (g *gateway) allowAdmin(next action) action {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !localRequest(r) || (r.Method != http.MethodGet && !browserMutation(r)) {
			problem(w, 403, "管理操作仅限网关本机")
			return nil
		}
		return next(w, r)
	}
}

func serve(next action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := next(w, r); err != nil {
			if errors.Is(err, errMissing) {
				problem(w, 404, errMissing.Error())
			} else {
				log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
				problem(w, 500, "网关处理请求失败")
			}
		}
	}
}
func jsonResponse(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Print(err)
	}
}
func problem(w http.ResponseWriter, status int, detail string) {
	jsonResponse(w, status, map[string]string{"error": detail})
}
func body(w http.ResponseWriter, r *http.Request, target interface{}) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 32768)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		problem(w, 400, "请求字段或格式无效")
		return false
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		problem(w, 400, "请求只允许一个 JSON 对象")
		return false
	}
	return true
}

func (g *gateway) routes() http.Handler {
	return g.webRoutes(nil)
}

func (g *gateway) webRoutes(monitorNet *net.IPNet) http.Handler {
	mux := http.NewServeMux()
	webPage := func(file string, admin bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if admin && !localRequest(r) {
				http.Error(w, "管理后台仅限本机", 403)
				return
			}
			data, err := fs.ReadFile(g.assets, file)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Write(data)
		}
	}
	mux.HandleFunc("GET /{$}", webPage("index.html", false))
	mux.HandleFunc("GET /assets/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		switch name {
		case "app.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		case "style.css", "monitor.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		default:
			http.NotFound(w, r)
			return
		}
		contents, err := fs.ReadFile(g.assets, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(contents)
	})
	jsonAsset := func(file string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			data, err := fs.ReadFile(g.assets, file)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-cache")
			w.Write(data)
		}
	}
	allowRead := g.allowRead
	if monitorNet != nil {
		allowRead = g.requireApp
	}
	mux.HandleFunc("GET /api/v1/references", serve(g.references))
	mux.HandleFunc("GET /api/v1/status", serve(g.status))
	mux.HandleFunc("GET /api/v1/overview", serve(allowRead(g.overview)))
	mux.HandleFunc("GET /api/v1/devices", serve(allowRead(g.deviceList)))
	mux.HandleFunc("GET /api/v1/devices/{id}", serve(allowRead(g.getDevice)))
	mux.HandleFunc("GET /api/v1/devices/{id}/samples", serve(allowRead(g.history)))
	mux.HandleFunc("GET /api/v1/devices/{id}/collection", serve(allowRead(g.collectionStatus)))
	mux.HandleFunc("GET /api/v1/alerts", serve(allowRead(g.alerts)))
	if monitorNet == nil {
		mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/admin/", http.StatusSeeOther) })
		mux.HandleFunc("GET /admin/{$}", webPage("admin.html", true))
		mux.HandleFunc("GET /admin/access", webPage("access.html", true))
		mux.HandleFunc("GET /api/v1/openapi.json", jsonAsset("openapi.json"))
		mux.HandleFunc("GET /api/v1/admin/discovery", serve(g.allowAdmin(g.discover)))
		mux.HandleFunc("GET /api/v1/admin/devices", serve(g.allowAdmin(g.adminDevices)))
		mux.HandleFunc("GET /api/v1/admin/devices/{id}/diagnostics", serve(g.allowAdmin(g.diagnostics)))
		mux.HandleFunc("POST /api/v1/admin/devices", serve(g.allowAdmin(g.addDevice)))
		mux.HandleFunc("PATCH /api/v1/admin/devices/{id}", serve(g.allowAdmin(g.patchDevice)))
		mux.HandleFunc("DELETE /api/v1/admin/devices/{id}", serve(g.allowAdmin(g.deleteDevice)))
		mux.HandleFunc("GET /api/v1/admin/tokens", serve(g.allowAdmin(g.tokenList)))
		mux.HandleFunc("POST /api/v1/admin/backup", serve(g.allowAdmin(g.downloadBackup)))
		mux.HandleFunc("GET /api/v1/admin/backup-status", serve(g.allowAdmin(g.automaticBackupStatus)))
		mux.HandleFunc("POST /api/v1/admin/tokens", serve(g.allowAdmin(g.createToken)))
		mux.HandleFunc("POST /api/v1/admin/tokens/{id}/enrollment", serve(g.allowAdmin(g.issueEnrollment)))
		mux.HandleFunc("DELETE /api/v1/admin/tokens/{id}", serve(g.allowAdmin(g.deleteToken)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; object-src 'none'; base-uri 'none'; form-action 'self'")
		if monitorNet != nil && !monitorRequest(r, monitorNet) {
			problem(w, 403, "请使用网关的局域网 IP，从同一网段访问监控页")
			return
		}
		if monitorNet == nil && r.TLS == nil && !localRequest(r) {
			problem(w, 403, "本机 HTTP 仅限回环地址")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (g *gateway) status(w http.ResponseWriter, r *http.Request) error {
	local := localRequest(r)
	status := map[string]interface{}{"version": version, "now_ms": time.Now().UnixMilli(),
		"retention_days": retention, "local_access": local, "secure": r.TLS != nil}
	if local && g.appAccess != nil {
		status["app_url"] = g.appAccess.currentURL(g.storage)
		if g.appAccess.discoveryError != "" {
			status["app_discovery_error"] = g.appAccess.discoveryError
		}
	}
	if local && g.appError != "" {
		status["app_error"] = g.appError
	}
	jsonResponse(w, 200, status)
	return nil
}

func (g *gateway) references(w http.ResponseWriter, r *http.Request) error {
	data, err := fs.ReadFile(g.assets, "references.json")
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, err = w.Write(data)
	return err
}

func (g *gateway) view(d deviceConfig, admin bool) (deviceView, error) {
	o := g.collectors.observed(d.ID)
	view := deviceView{deviceConfig: d, Status: "waiting", ReportedEndpoint: o.Endpoint,
		IP: o.IP, Firmware: o.Firmware, RSSI: o.RSSI, Sensors: make([]sensorState, 0)}
	if o.Model != "" {
		view.Model = o.Model
	}
	if !o.Seen.IsZero() {
		view.LastSeen = &o.Seen
	}
	if !d.Enabled {
		view.Status = "paused"
	} else if isCollectorOnline(o.Seen, time.Now()) {
		view.Status = "online"
	} else if !o.Seen.IsZero() || o.Error != "" {
		view.Status = "offline"
	}

	states := make(map[string]sensorState, len(o.Sensors))
	needHistory := len(o.Sensors) == 0
	for _, sensor := range o.Sensors {
		if view.Status != "online" {
			sensor.Status = "stale"
		}
		states[sensor.ID] = sensor
		needHistory = needHistory || sensor.Latest == nil
	}
	if needHistory {
		latest, err := g.storage.latestBySensor(d.ID)
		if err != nil {
			return view, err
		}
		for _, sample := range latest {
			state, ok := states[sample.Sensor]
			if !ok {
				state = sensorState{ID: sample.Sensor, Model: sample.Model, Status: "stale"}
			}
			if state.Latest == nil {
				state.Latest = &sample
				states[sample.Sensor] = state
			}
		}
	}
	now := time.Now()
	for _, state := range states {
		state.Live = sampleIsLive(view.Status, state, now)
		view.Sensors = append(view.Sensors, state)
	}
	sortSensors(view.Sensors)
	if admin {
		view.Error = o.Error
	}
	return view, nil
}

func (g *gateway) views(admin bool) ([]deviceView, error) {
	configs, err := g.storage.configs()
	if err != nil {
		return nil, err
	}
	views := make([]deviceView, 0, len(configs))
	for _, cfg := range configs {
		item, err := g.view(cfg, admin)
		if err != nil {
			return nil, err
		}
		views = append(views, item)
	}
	return views, nil
}
func sortSensors(items []sensorState) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].ID < items[j-1].ID; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

func (g *gateway) overview(w http.ResponseWriter, r *http.Request) error {
	items, err := g.views(false)
	if err != nil {
		return err
	}
	online := 0
	for _, item := range items {
		if item.Status == "online" {
			online++
		}
	}
	var active int
	if err := g.storage.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM alerts WHERE ended_at IS NULL").Scan(&active); err != nil {
		return err
	}
	jsonResponse(w, 200, map[string]interface{}{"devices": items, "online": online, "total": len(items),
		"now_ms": time.Now().UnixMilli(), "retention_days": retention, "active_alerts": active})
	return nil
}
func (g *gateway) deviceList(w http.ResponseWriter, r *http.Request) error {
	items, err := g.views(false)
	if err == nil {
		jsonResponse(w, 200, map[string]interface{}{"devices": items})
	}
	return err
}
func (g *gateway) adminDevices(w http.ResponseWriter, r *http.Request) error {
	items, err := g.views(true)
	if err == nil {
		jsonResponse(w, 200, map[string]interface{}{"devices": items})
	}
	return err
}

func (g *gateway) diagnostics(w http.ResponseWriter, r *http.Request) error {
	d, err := g.device(r.PathValue("id"))
	if errors.Is(err, errMissing) {
		problem(w, 404, "采集器不存在")
		return nil
	}
	if err != nil {
		return err
	}
	o := g.collectors.observed(d.ID)
	diag := o.Diagnostics
	if diag.Events == nil {
		diag.Events = []deviceEvent{}
	}
	if diag.Clock == "" {
		diag.Clock = "unavailable"
	}
	cursor, err := g.storage.replayCursor(d.ID)
	if err != nil {
		return err
	}
	untimed, err := g.storage.untimedCount(d.ID)
	if err != nil {
		return err
	}
	jsonResponse(w, 200, struct {
		deviceDiagnostics
		Connected bool   `json:"connected"`
		History   uint64 `json:"history_cursor,omitempty"`
		Untimed   int    `json:"untimed_samples,omitempty"`
	}{diag, d.Enabled && !o.Seen.IsZero() && time.Since(o.Seen) <= 15*time.Second, cursor, untimed})
	return nil
}
func (g *gateway) device(id string) (deviceConfig, error) {
	all, err := g.storage.configs()
	if err != nil {
		return deviceConfig{}, err
	}
	for _, cfg := range all {
		if cfg.ID == id {
			return cfg, nil
		}
	}
	return deviceConfig{}, errMissing
}
func (g *gateway) getDevice(w http.ResponseWriter, r *http.Request) error {
	cfg, err := g.device(r.PathValue("id"))
	if err != nil {
		return err
	}
	info, err := g.view(cfg, false)
	if err == nil {
		jsonResponse(w, 200, info)
	}
	return err
}

func (g *gateway) history(w http.ResponseWriter, r *http.Request) error {
	cfg, err := g.device(r.PathValue("id"))
	if err != nil {
		return err
	}
	window := r.URL.Query().Get("range")
	metric := r.URL.Query().Get("metric")
	sensor := r.URL.Query().Get("sensor")
	if window == "" {
		window = "15m"
	}
	if metric == "" {
		metric = "pm25"
	}
	if !metricID.MatchString(metric) || (sensor != "" && !simpleID.MatchString(sensor)) {
		problem(w, 400, "指标或传感器标识无效")
		return nil
	}
	interval := int64(10_000)
	duration := 15 * time.Minute
	switch window {
	case "15m":
	case "1h":
		interval = 60_000
		duration = time.Hour
	case "24h":
		interval = 600_000
		duration = 24 * time.Hour
	default:
		problem(w, 400, "时间范围须为 15m、1h 或 24h")
		return nil
	}
	if sensor == "" {
		device, err := g.view(cfg, false)
		if err != nil {
			return err
		}
		if len(device.Sensors) > 0 {
			sensor = device.Sensors[0].ID
		}
	}
	now := time.Now()
	from := now.Add(-duration).UnixMilli()
	recent, err := g.storage.recent(r.Context(), cfg.ID, sensor, 8)
	if err != nil {
		return err
	}
	points, err := g.storage.series(r.Context(), cfg.ID, sensor, metric, from, interval)
	if err != nil {
		return err
	}
	jsonResponse(w, 200, map[string]interface{}{"device_id": cfg.ID, "sensor_id": sensor,
		"metric": metric, "from_ms": from, "to_ms": now.UnixMilli(), "bucket_ms": interval,
		"series": points, "latest": recent})
	return nil
}

func (g *gateway) discover(w http.ResponseWriter, r *http.Request) error {
	var found []candidate
	var err error
	switch r.URL.Query().Get("transport") {
	case "", "serial":
		found, err = serialCandidates()
	case "lan":
		found, err = lanCandidates(r.Context())
	default:
		problem(w, 400, "请选择 USB 或 HTTPS")
		return nil
	}
	if err != nil {
		problem(w, 503, "暂时无法扫描设备："+err.Error())
		return nil
	}
	jsonResponse(w, 200, map[string]interface{}{"candidates": found})
	return nil
}

func validateLabel(input string, max int, required bool) (string, bool) {
	trimmed := strings.TrimSpace(input)
	return trimmed, (!required || trimmed != "") && utf8.RuneCountInString(trimmed) <= max
}

func (g *gateway) addDevice(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Name      string `json:"name"`
		Area      string `json:"area"`
		Transport string `json:"transport"`
		Endpoint  string `json:"endpoint"`
		RemoteID  string `json:"remote_id"`
		Pin       string `json:"pin"`
		Token     string `json:"token"`
		ReplaceID string `json:"replace_id"`
	}
	if !body(w, r, &input) {
		return nil
	}
	name, ok := validateLabel(input.Name, 40, true)
	area, areaOK := validateLabel(input.Area, 40, false)
	if !ok || !areaOK {
		problem(w, 400, "请输入设备名称，名称和位置最多 40 个字符")
		return nil
	}
	cfg := deviceConfig{Name: name, Area: area, Transport: input.Transport, Enabled: true, Model: "ESP32"}
	switch input.Transport {
	case "serial":
		ports, err := serialCandidates()
		if err != nil {
			return err
		}
		for _, port := range ports {
			if strings.EqualFold(port.Endpoint, strings.TrimSpace(input.Endpoint)) {
				cfg.ID = port.ID
				cfg.Endpoint = port.Endpoint
				cfg.USBKey = port.USBKey
				cfg.Model = port.Name
				break
			}
		}
		if cfg.ID == "" {
			problem(w, 400, "请选择已连接的 Espressif USB 串口")
			return nil
		}
	case "lan":
		var err error
		if strings.TrimSpace(input.Endpoint) == "" {
			problem(w, 400, "请输入采集器局域网 HTTPS 地址")
			return nil
		}
		cfg, err = lanDeviceConfig(name, area, collectorLink{Endpoint: input.Endpoint, RemoteID: input.RemoteID,
			Pin: input.Pin, Token: input.Token})
		if err != nil {
			problem(w, 400, err.Error())
			return nil
		}
	default:
		problem(w, 400, "请选择接入方式")
		return nil
	}
	g.mutations.Lock()
	defer g.mutations.Unlock()
	if input.ReplaceID != "" {
		old, err := g.device(input.ReplaceID)
		if err != nil {
			return err
		}
		if cfg.Transport != "lan" || old.Transport != "serial" || !matchesCollector(old.USBKey, cfg.RemoteID) {
			problem(w, 409, "发现的采集器与原 USB 记录不匹配")
			return nil
		}
		cfg.ID, cfg.USBKey = old.ID, old.USBKey
	}
	all, err := g.storage.configs()
	if err != nil {
		return err
	}
	for _, existing := range all {
		if existing.ID == cfg.ID && input.ReplaceID == "" ||
			cfg.Transport == "lan" && existing.Transport == "lan" && existing.RemoteID == cfg.RemoteID {
			problem(w, 409, "该采集器已添加")
			return nil
		}
	}
	if cfg.Transport == "lan" {
		if err := g.verifyCollector(r.Context(), &cfg); err != nil {
			problem(w, 422, "设备验证失败："+err.Error())
			return nil
		}
	}
	if input.ReplaceID != "" {
		err = g.storage.migrateToLAN(cfg)
	} else {
		err = g.storage.recordConfig(cfg)
	}
	if err != nil {
		return err
	}
	g.collectors.configure(cfg)
	item, err := g.view(cfg, true)
	if err == nil {
		jsonResponse(w, 201, item)
	}
	return err
}

func matchesCollector(usbKey, remoteID string) bool {
	mac := strings.NewReplacer(":", "", "-", "").Replace(strings.TrimPrefix(usbKey, "303A:1001:"))
	if len(mac) != 12 || !strings.HasPrefix(remoteID, "c3-") {
		return true
	}
	return strings.EqualFold("c3-"+mac, remoteID)
}

func (g *gateway) patchDevice(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Name    *string `json:"name"`
		Area    *string `json:"area"`
		Enabled *bool   `json:"enabled"`
	}
	if !body(w, r, &input) {
		return nil
	}
	g.mutations.Lock()
	defer g.mutations.Unlock()
	cfg, err := g.device(r.PathValue("id"))
	if err != nil {
		return err
	}
	wasEnabled := cfg.Enabled
	if input.Name != nil {
		var ok bool
		cfg.Name, ok = validateLabel(*input.Name, 40, true)
		if !ok {
			problem(w, 400, "名称须为 1–40 个字符")
			return nil
		}
	}
	if input.Area != nil {
		var ok bool
		cfg.Area, ok = validateLabel(*input.Area, 40, false)
		if !ok {
			problem(w, 400, "位置最多 40 个字符")
			return nil
		}
	}
	if input.Enabled != nil {
		cfg.Enabled = *input.Enabled
	}
	if err := g.storage.changeConfig(cfg); err != nil {
		return err
	}
	if wasEnabled != cfg.Enabled {
		g.collectors.configure(cfg)
	}
	item, err := g.view(cfg, true)
	if err == nil {
		jsonResponse(w, 200, item)
	}
	return err
}

func (g *gateway) deleteDevice(w http.ResponseWriter, r *http.Request) error {
	g.mutations.Lock()
	defer g.mutations.Unlock()
	d, err := g.device(r.PathValue("id"))
	if err != nil {
		return err
	}
	g.collectors.remove(d.ID)
	if err := g.storage.removeDevice(d.ID); err != nil {
		g.collectors.configure(d)
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (g *gateway) tokenList(w http.ResponseWriter, r *http.Request) error {
	tokens, err := g.storage.tokens()
	if err == nil {
		jsonResponse(w, 200, map[string]interface{}{"tokens": tokens})
	}
	return err
}
func (g *gateway) createToken(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Name string `json:"name"`
	}
	if !body(w, r, &input) {
		return nil
	}
	label, ok := validateLabel(input.Name, 40, true)
	if !ok {
		problem(w, 400, "请输入 1–40 个字符的令牌名称")
		return nil
	}
	item, raw, err := g.storage.makeToken(label)
	if err == nil {
		result := map[string]interface{}{"token": raw, "credential": item}
		if g.appAccess != nil {
			result["pairing"], result["qr_png"] = g.appAccess.pairing(raw, g.storage)
		}
		jsonResponse(w, 201, result)
	}
	return err
}
func (g *gateway) deleteToken(w http.ResponseWriter, r *http.Request) error {
	g.mutations.Lock()
	defer g.mutations.Unlock()
	id := r.PathValue("id")
	if err := g.storage.revokeToken(id); err != nil {
		return err
	}
	delete(g.enrollment, id)
	w.WriteHeader(204)
	return nil
}
