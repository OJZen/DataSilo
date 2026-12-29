package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
	"go.bug.st/serial"
	"go.bug.st/serial/enumerator"
)

var sampleLine = regexp.MustCompile(`^PMS_LOG uptime=(\d+) PM1\.0=(\d+) PM2\.5=(\d+) PM10=(\d+) ug/m3 T=(-?\d+(\.\d+)?) C RH=(\d+(\.\d+)?)%$`)
var simpleID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
var metricID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

type candidate struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Endpoint  string `json:"endpoint"`
	Transport string `json:"transport"`
	Details   string `json:"details"`
	USBKey    string `json:"-"`
}

func serialCandidates() ([]candidate, error) {
	ports, err := enumerator.GetDetailedPortsList()
	if err != nil {
		return nil, err
	}
	result := make([]candidate, 0)
	for _, port := range ports {
		if !port.IsUSB || !strings.EqualFold(port.VID, "303A") || !strings.EqualFold(port.PID, "1001") {
			continue
		}
		serialName := strings.ToUpper(strings.TrimSpace(port.SerialNumber))
		if serialName == "" {
			serialName = strings.ToUpper(port.Name)
		}
		key := "303A:1001:" + serialName
		result = append(result, candidate{
			ID: "esp-" + shaText(key)[:10], Name: "ESP32-C3", Endpoint: port.Name,
			Transport: "serial", Details: "Espressif USB Serial/JTAG", USBKey: key,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Endpoint < result[j].Endpoint })
	return result, nil
}

func mdnsCandidates(ctx context.Context) ([]candidate, error) {
	resolver, err := zeroconf.NewResolver()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	entries := make(chan *zeroconf.ServiceEntry, 16)
	if err := resolver.Browse(ctx, "_espcollect._tcp", "local.", entries); err != nil {
		return nil, err
	}
	results := map[string]candidate{}
	for {
		select {
		case <-ctx.Done():
			result := make([]candidate, 0, len(results))
			for _, entry := range results {
				result = append(result, entry)
			}
			sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
			return result, nil
		case entry, ok := <-entries:
			if !ok {
				entries = nil
				continue
			}
			var id string
			for _, txt := range entry.Text {
				if strings.HasPrefix(txt, "id=") {
					id = strings.TrimPrefix(txt, "id=")
				}
			}
			if !simpleID.MatchString(id) || len(entry.AddrIPv4) == 0 {
				continue
			}
			address := net.JoinHostPort(entry.AddrIPv4[0].String(), strconv.Itoa(entry.Port))
			if _, err := lanEndpoint(address); err != nil {
				continue
			}
			results[id] = candidate{ID: id, Name: entry.Instance, Endpoint: address, Transport: "lan", Details: "DNS-SD · 待验证身份"}
		}
	}
}

type sensorState struct {
	ID     string   `json:"id"`
	Model  string   `json:"model"`
	Status string   `json:"status"`
	Latest *reading `json:"latest,omitempty"`
	Live   bool     `json:"live"`
}

type observation struct {
	Seen        time.Time
	Endpoint    string
	IP          string
	Firmware    string
	Model       string
	RSSI        *int
	Error       string
	Sensors     []sensorState
	Diagnostics deviceDiagnostics
	Frame       *uartFrame
	Replay      string
}

type running struct {
	cancel context.CancelFunc
	done   chan struct{}
}
type collectorSet struct {
	ctx     context.Context
	storage *storage
	tasksMu sync.Mutex
	tasks   map[string]running
	mu      sync.RWMutex
	state   map[string]observation
}

func newCollectors(ctx context.Context, s *storage) *collectorSet {
	return &collectorSet{ctx: ctx, storage: s, tasks: make(map[string]running), state: make(map[string]observation)}
}
func (c *collectorSet) observed(id string) observation {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state[id]
}
func (c *collectorSet) observe(id string, apply func(*observation)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.state[id]
	apply(&state)
	c.state[id] = state
}
func (c *collectorSet) configure(d deviceConfig) {
	c.tasksMu.Lock()
	defer c.tasksMu.Unlock()
	c.stopLocked(d.ID)
	if d.Transport == "serial" {
		snapshot, err := c.storage.diagnostics(d.ID)
		if err != nil {
			log.Printf("读取采集器 %s 的诊断缓存失败：%v", d.ID, err)
		} else {
			c.observe(d.ID, func(o *observation) {
				if o.Diagnostics.ReadAt == 0 && o.Diagnostics.SyncedAt == 0 {
					o.Diagnostics = snapshot
				}
			})
		}
	}
	if !d.Enabled {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	task := running{cancel: cancel, done: make(chan struct{})}
	c.tasks[d.ID] = task
	go func() {
		defer close(task.done)
		if d.Transport == "serial" {
			c.runSerial(ctx, d)
		} else {
			c.runLAN(ctx, d)
		}
	}()
}
func (c *collectorSet) stopLocked(id string) {
	if task, ok := c.tasks[id]; ok {
		task.cancel()
		<-task.done
		delete(c.tasks, id)
	}
}
func (c *collectorSet) close() {
	c.tasksMu.Lock()
	defer c.tasksMu.Unlock()
	for id := range c.tasks {
		c.stopLocked(id)
	}
}
func (c *collectorSet) remove(id string) {
	c.tasksMu.Lock()
	defer c.tasksMu.Unlock()
	c.stopLocked(id)
	c.mu.Lock()
	delete(c.state, id)
	c.mu.Unlock()
}

func sleepUntil(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (c *collectorSet) runSerial(ctx context.Context, d deviceConfig) {
	for ctx.Err() == nil {
		port, err := resolveUSB(d.USBKey)
		if err == nil {
			err = c.readSerial(ctx, d, port)
		}
		if err != nil && ctx.Err() == nil {
			c.observe(d.ID, func(o *observation) { o.Error = err.Error() })
		}
		if !sleepUntil(ctx, 3*time.Second) {
			return
		}
	}
}

func resolveUSB(key string) (string, error) {
	candidates, err := serialCandidates()
	if err != nil {
		return "", err
	}
	for _, port := range candidates {
		if key == port.USBKey {
			return port.Endpoint, nil
		}
	}
	return "", errors.New("未检测到该 USB 采集器")
}

func (c *collectorSet) readSerial(ctx context.Context, d deviceConfig, name string) error {
	mode := &serial.Mode{BaudRate: 115200, InitialStatusBits: &serial.ModemOutputBits{}}
	port, err := serial.Open(name, mode)
	if err != nil {
		return fmt.Errorf("无法打开 %s：%w", name, err)
	}
	defer port.Close()
	if err := port.SetReadTimeout(500 * time.Millisecond); err != nil {
		return err
	}
	boot, err := randomHex(8)
	if err != nil {
		return err
	}
	var counter uint64
	control := serialDiagnostics{set: c, device: d.ID}
	history := serialHistory{store: c.storage, device: d.ID, status: func(state string) {
		c.observe(d.ID, func(o *observation) { o.Replay = state })
	}}
	probeUntil := time.Now().Add(6 * time.Second)
	var legacyQueue []reading
	c.observe(d.ID, func(o *observation) {
		o.Endpoint, o.Error = name, ""
		o.Diagnostics.Protocol, o.Diagnostics.Clock, o.Diagnostics.ClockError = 0, "pending", ""
		o.Frame, o.Replay = nil, ""
	})
	var fragment []byte
	buf := make([]byte, 512)
	for ctx.Err() == nil {
		now := time.Now()
		if history.supported {
			legacyQueue = nil
		} else if !now.Before(probeUntil) {
			for _, sample := range legacyQueue {
				counter++
				c.saveSerialLive(d.ID, boot+"/"+strconv.FormatUint(counter, 10), sample)
			}
			legacyQueue = nil
		}
		if err := control.tick(port); err != nil {
			return fmt.Errorf("串口指令发送中断：%w", err)
		}
		if err := history.tick(port, now); err != nil {
			return fmt.Errorf("串口补传请求发送中断：%w", err)
		}
		n, err := port.Read(buf)
		if err != nil {
			return fmt.Errorf("串口读取中断：%w", err)
		}
		for _, ch := range buf[:n] {
			if ch != '\n' {
				if len(fragment) < 4096 {
					fragment = append(fragment, ch)
				}
				continue
			}
			line := strings.TrimSpace(string(fragment))
			fragment = fragment[:0]
			if payload, ok := strings.CutPrefix(line, serialControlPrefix); ok {
				now := time.Now()
				if words, ok := strings.CutPrefix(payload, "SAMPLE "); ok {
					if item, valid := parseFlashSample(strings.Fields(words)); valid {
						history.enable()
						sample := item.reading(now)
						if sample.At == 0 {
							sample.At = now.UnixMilli()
						}
						origin := item.origin()
						if item.id == 0 {
							counter++
							origin = boot + "/" + strconv.FormatUint(counter, 10)
						}
						c.saveSerialLive(d.ID, origin, sample)
					}
				} else {
					history.accept(payload, now)
					control.accept(payload)
				}
				continue
			}
			if candidate, ok := strings.CutPrefix(line, "COLLECTOR_IP "); ok {
				if addr, err := netip.ParseAddr(candidate); err == nil {
					c.observe(d.ID, func(o *observation) { o.IP = addr.String() })
				}
				continue
			}
			if history.supported {
				continue
			}
			values := parseSample(line)
			if values == nil {
				continue
			}
			sample := reading{At: time.Now().UnixMilli(), Sensor: "uart1", Model: "PMS5003T", Values: values}
			if now.Before(probeUntil) {
				if len(legacyQueue) < 8 {
					legacyQueue = append(legacyQueue, sample)
				}
				continue
			}
			counter++
			c.saveSerialLive(d.ID, boot+"/"+strconv.FormatUint(counter, 10), sample)
		}
	}
	return nil
}

func (c *collectorSet) saveSerialLive(device, origin string, sample reading) {
	if err := c.storage.save(device, origin, sample); err != nil {
		c.observe(device, func(o *observation) { o.Error = "历史样本写入失败" })
		return
	}
	c.observe(device, func(o *observation) {
		o.Seen = time.Now()
		o.Model = "ESP32-C3"
		o.Error = ""
		o.Sensors = []sensorState{{ID: "uart1", Model: sample.Model, Status: "online", Latest: &sample}}
	})
}

func parseSample(line string) map[string]float64 {
	fields := sampleLine.FindStringSubmatch(line)
	if fields == nil {
		return nil
	}
	values := make(map[string]float64, 5)
	for i, key := range []string{"pm1", "pm25", "pm10", "temperature", "humidity"} {
		idx := []int{2, 3, 4, 5, 7}[i]
		value, err := strconv.ParseFloat(fields[idx], 64)
		if err != nil || math.IsInf(value, 0) {
			return nil
		}
		values[key] = value
	}
	return values
}

func lanEndpoint(raw string) (string, error) {
	address := strings.TrimSpace(raw)
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("请输入局域网 HTTPS 地址，例如 192.168.0.112:443")
	}
	ip, err := netip.ParseAddr(parsed.Hostname())
	if err != nil || !(ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback()) {
		return "", errors.New("地址须为可访问的局域网 IP")
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", errors.New("端口无效")
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func normalizePin(value string) (string, error) {
	pin := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), ":", ""))
	raw, err := hex.DecodeString(pin)
	if err != nil || len(raw) != 32 {
		return "", errors.New("请填写采集器公钥的 SHA-256 指纹")
	}
	return pin, nil
}

func clientFor(pin string) *http.Client {
	transport := &http.Transport{
		MaxIdleConns: 2, MaxIdleConnsPerHost: 1, IdleConnTimeout: 45 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The device is self-signed. Verify its out-of-band SPKI pin on every handshake.
			InsecureSkipVerify: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 {
					return errors.New("采集器没有提供证书")
				}
				cert := state.PeerCertificates[0]
				got := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
				if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(got[:])), []byte(pin)) != 1 {
					return errors.New("采集器公钥指纹不匹配")
				}
				now := time.Now()
				if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
					return errors.New("采集器证书不在有效期内")
				}
				return nil
			},
		},
	}
	return &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type espSnapshot struct {
	Version  int    `json:"v"`
	DeviceID string `json:"device_id"`
	Board    string `json:"board"`
	Firmware string `json:"firmware"`
	BootID   string `json:"boot_id"`
	History  bool   `json:"history"`
	WiFi     struct {
		RSSI *int `json:"rssi_dbm"`
	} `json:"wifi"`
	Sensors []struct {
		ID     string `json:"id"`
		Model  string `json:"model"`
		Status string `json:"status"`
		Sample *struct {
			Seq    *uint64            `json:"seq"`
			Flash  uint64             `json:"flash_id"`
			UTC    uint32             `json:"utc_seconds"`
			Age    int64              `json:"age_ms"`
			Values map[string]float64 `json:"values"`
		} `json:"sample"`
	} `json:"sensors"`
}

func fetchSnapshot(ctx context.Context, client *http.Client, d deviceConfig, owner string) (espSnapshot, error) {
	var snap espSnapshot
	if err := lanJSON(ctx, client, d, owner, http.MethodGet, "/v1/snapshot", nil, "", &snap); err != nil {
		return snap, err
	}
	if snap.Version != 1 || snap.DeviceID != d.RemoteID || !simpleID.MatchString(snap.BootID) || len(snap.Sensors) > 32 {
		return snap, errors.New("采集器 ID 或快照版本不匹配")
	}
	seen := make(map[string]bool, len(snap.Sensors))
	for _, sensor := range snap.Sensors {
		if !simpleID.MatchString(sensor.ID) || seen[sensor.ID] || len(sensor.Model) > 80 {
			return snap, errors.New("采集器传感器 ID 无效")
		}
		seen[sensor.ID] = true
		if sensor.Sample == nil {
			continue
		}
		if sensor.Sample.Seq == nil || sensor.Sample.Age < 0 || sensor.Sample.Age > 7*24*60*60*1000 ||
			(sensor.Sample.Flash != 0 && !validFlashID(sensor.Sample.Flash)) ||
			len(sensor.Sample.Values) > 32 {
			return snap, errors.New("采集器采样信息无效")
		}
		for key, value := range sensor.Sample.Values {
			if !metricID.MatchString(key) || math.IsInf(value, 0) || math.IsNaN(value) {
				return snap, errors.New("采集器指标格式无效")
			}
		}
	}
	return snap, nil
}

func (c *collectorSet) runLAN(ctx context.Context, d deviceConfig) {
	client := clientFor(d.Pin)
	defer client.CloseIdleConnections()
	var discoverAfter time.Time
	var maintenance running
	var boot, endpoint string
	stopMaintenance := func() {
		if maintenance.cancel != nil {
			maintenance.cancel()
			<-maintenance.done
			maintenance = running{}
		}
	}
	defer stopMaintenance()
	for ctx.Err() == nil {
		snapshot, err := fetchSnapshot(ctx, client, d, c.storage.owner)
		if err != nil {
			stopMaintenance()
		}
		if err != nil && ctx.Err() == nil && time.Now().After(discoverAfter) {
			discoverAfter = time.Now().Add(time.Minute)
			snapshot, err = c.rediscoverLAN(ctx, client, &d, err)
		}
		if err == nil {
			err = c.publishLAN(d, snapshot)
			if !snapshot.History || boot != snapshot.BootID || endpoint != d.Endpoint {
				stopMaintenance()
			}
			if err == nil && snapshot.History && maintenance.cancel == nil {
				boot, endpoint = snapshot.BootID, d.Endpoint
				c.observe(d.ID, func(o *observation) { o.Frame, o.Replay = nil, "checking" })
				maintenanceCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				maintenance = running{cancel: cancel, done: done}
				go func(device deviceConfig) {
					defer close(done)
					c.runLANMaintenance(maintenanceCtx, device)
				}(d)
			}
		}
		if err != nil && ctx.Err() == nil {
			c.observe(d.ID, func(o *observation) { o.Error = err.Error() })
		}
		if !sleepUntil(ctx, 2*time.Second) {
			return
		}
	}
}

func (c *collectorSet) rediscoverLAN(ctx context.Context, client *http.Client, d *deviceConfig, original error) (espSnapshot, error) {
	found, err := lanCandidates(ctx)
	if err != nil {
		return espSnapshot{}, original
	}
	for _, candidate := range found {
		if candidate.ID != d.RemoteID || candidate.Endpoint == d.Endpoint {
			continue
		}
		trial := *d
		trial.Endpoint = candidate.Endpoint
		snapshot, err := fetchSnapshot(ctx, client, trial, c.storage.owner)
		if err != nil {
			continue
		}
		if err := c.storage.changeEndpoint(d.ID, trial.Endpoint); err != nil {
			return espSnapshot{}, err
		}
		d.Endpoint = trial.Endpoint
		return snapshot, nil
	}
	return espSnapshot{}, original
}

func (c *collectorSet) publishLAN(d deviceConfig, snap espSnapshot) error {
	now := time.Now()
	sensors := make([]sensorState, 0, len(snap.Sensors))
	for _, sensor := range snap.Sensors {
		current := sensorState{ID: sensor.ID, Model: sensor.Model, Status: sensor.Status}
		if sensor.Sample != nil && len(sensor.Sample.Values) > 0 {
			sample := &reading{At: now.UnixMilli() - sensor.Sample.Age, Sensor: sensor.ID, Model: sensor.Model, Values: sensor.Sample.Values}
			origin := snap.BootID + "/" + strconv.FormatUint(*sensor.Sample.Seq, 10)
			if sensor.Sample.Flash != 0 {
				origin = "flash/" + strconv.FormatUint(sensor.Sample.Flash, 10)
				if sensor.Sample.UTC >= minSampleUTC && int64(sensor.Sample.UTC) <= now.Add(5*time.Minute).Unix() {
					sample.At = int64(sensor.Sample.UTC) * 1000
				}
			}
			if err := c.storage.save(d.ID, origin, *sample); err != nil {
				return err
			}
			current.Latest = sample
		}
		sensors = append(sensors, current)
	}
	host, _, _ := net.SplitHostPort(d.Endpoint)
	c.observe(d.ID, func(o *observation) {
		o.Endpoint = d.Endpoint
		o.Seen = now
		o.IP = host
		o.Firmware = snap.Firmware
		o.Model = snap.Board
		o.RSSI = snap.WiFi.RSSI
		o.Error = ""
		o.Sensors = sensors
	})
	return nil
}
