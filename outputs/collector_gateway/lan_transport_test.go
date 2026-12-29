package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLANLivePollingContinuesDuringSlowHistory(t *testing.T) {
	s, err := openStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var count atomic.Uint64
	started := make(chan struct{}, 1)
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/snapshot":
			seq := count.Add(1)
			jsonResponse(w, 200, map[string]any{
				"v": 1, "device_id": "slow-history", "boot_id": "c3-boot", "history": true,
				"sensors": []map[string]any{{"id": "uart1", "model": "PMS5003T", "status": "online",
					"sample": map[string]any{"seq": seq, "age_ms": 0, "values": map[string]uint64{"pm25": seq}}}},
			})
		case "/v1/history":
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case "/v1/time", "/v1/diagnostics":
			jsonResponse(w, 200, map[string]any{})
		default:
			w.WriteHeader(404)
		}
	}))
	defer fixture.Close()
	pin := sha256.Sum256(fixture.Certificate().RawSubjectPublicKeyInfo)
	d := deviceConfig{ID: "slow-history", RemoteID: "slow-history", Endpoint: strings.TrimPrefix(fixture.URL, "https://"),
		Transport: "lan", Enabled: true, Pin: hex.EncodeToString(pin[:])}
	if err := s.recordConfig(d); err != nil {
		t.Fatal(err)
	}
	c := newCollectors(context.Background(), s)
	c.configure(d)
	defer c.remove(d.ID)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("LAN history worker never ran")
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		view := c.observed(d.ID)
		if len(view.Sensors) == 1 && view.Sensors[0].Latest != nil && view.Sensors[0].Latest.Values["pm25"] >= 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("live sample stopped updating with history request in flight")
}

func TestWiFiOwnerAndMigrationKeepSampleHistory(t *testing.T) {
	dir := t.TempDir()
	s, err := openStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	owner := s.owner
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if s.owner != owner {
		t.Fatal("gateway ownership was lost across a restart")
	}
	ctx := context.Background()
	stamp := time.Now().Add(-5 * time.Second).Unix()
	const deviceID, remoteID = "recorded-device", "c3-0123456789ab"
	token := strings.Repeat("a", 64)
	var bound string
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Collector-Id") != remoteID {
			w.WriteHeader(401)
			return
		}
		remoteOwner := r.Header.Get("X-Collector-Owner")
		if r.URL.Path == "/v1/claim" && r.Method == http.MethodPost && bound == "" {
			bound = remoteOwner
		}
		if bound == "" || remoteOwner != bound {
			w.WriteHeader(http.StatusConflict)
			return
		}
		switch r.URL.Path {
		case "/v1/claim":
			fmtBody(w, map[string]bool{"bound": true})
		case "/v1/snapshot":
			fmtBody(w, map[string]interface{}{
				"v": 1, "device_id": remoteID, "boot_id": "2", "history": true,
				"sensors": []interface{}{map[string]interface{}{"id": "uart1", "status": "online", "model": "PMS5003T",
					"sample": map[string]interface{}{"seq": 10, "flash_id": 259, "utc_seconds": stamp, "age_ms": 0, "values": map[string]int{"pm25": 6}}}},
			})
		case "/v1/history":
			after, _ := strconv.Atoi(r.URL.Query().Get("after"))
			page := map[string]interface{}{"next": 259, "samples": []interface{}{}}
			if after < 259 {
				page["samples"] = []interface{}{
					map[string]interface{}{"id": 258, "boot": 2, "uptime_seconds": 8, "utc_seconds": stamp - 2, "values": map[string]int{"pm25": 5}},
					map[string]interface{}{"id": 259, "boot": 2, "uptime_seconds": 10, "utc_seconds": stamp, "values": map[string]int{"pm25": 6}},
				}
			}
			fmtBody(w, page)
		default:
			w.WriteHeader(404)
		}
	}))
	defer fixture.Close()
	pin := sha256.Sum256(fixture.Certificate().RawSubjectPublicKeyInfo)
	old := deviceConfig{ID: deviceID, Name: "Living room", Model: "ESP32-C3", Enabled: true, Transport: "serial",
		Endpoint: "COM5", USBKey: "303A:1001:01:23:45:67:89:AB"}
	if err := s.recordConfig(old); err != nil {
		t.Fatal(err)
	}
	if !matchesCollector(old.USBKey, remoteID) || matchesCollector(old.USBKey, "c3-1123456789ab") {
		t.Fatal("USB to Wi-Fi identity check failed")
	}
	if err := s.save(deviceID, "flash/259", reading{At: stamp * 1000, Sensor: "uart1", Model: "PMS5003T", Values: map[string]float64{"pm25": 6}}); err != nil {
		t.Fatal(err)
	}
	d := old
	d.Transport, d.Endpoint, d.RemoteID, d.Pin, d.Secret = "lan", strings.TrimPrefix(fixture.URL, "https://"),
		remoteID, hex.EncodeToString(pin[:]), token
	wrong := d
	wrong.Pin = strings.Repeat("0", 64)
	if _, err := claimLAN(ctx, wrong, owner); err == nil {
		t.Fatal("a collector with the wrong TLS pin was accepted")
	}
	snapshot, err := claimLAN(ctx, d, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claimLAN(ctx, d, strings.Repeat("b", 64)); err != lanHTTPError(409) {
		t.Fatalf("different gateway was not refused: %v", err)
	}
	if err := s.migrateToLAN(d); err != nil {
		t.Fatal(err)
	}
	c := newCollectors(ctx, s)
	if err := c.publishLAN(d, snapshot); err != nil {
		t.Fatal(err)
	}
	client := clientFor(d.Pin)
	defer client.CloseIdleConnections()
	c.replayLAN(ctx, client, d)
	history, err := s.collectionHistory(ctx, deviceID, "uart1", time.Now().UnixMilli())
	if err != nil || history.Samples != 2 || history.RecoveredCount != 1 || c.observed(deviceID).Replay != "caught_up" {
		t.Fatalf("Wi-Fi did not continue the original sample history: %+v, %v", history, err)
	}
}

func fmtBody(w http.ResponseWriter, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}
