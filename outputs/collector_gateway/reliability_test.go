package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAlertEpisodesSurviveRepeatedChecks(t *testing.T) {
	ctx := context.Background()
	s, err := openStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	d := deviceConfig{ID: "test-device", Name: "Room sensor", Enabled: true}
	if err := s.recordConfig(d); err != nil {
		t.Fatal(err)
	}
	g := &gateway{storage: s, collectors: newCollectors(ctx, s)}
	tracker := alertTracker{}
	now := time.Now().Truncate(time.Second)
	check := func(at time.Time, expected ...string) {
		t.Helper()
		if err := g.checkAlerts(ctx, &tracker, at); err != nil {
			t.Fatal(err)
		}
		active, err := s.activeAlerts(ctx)
		if err != nil || len(active) != len(expected) {
			t.Fatalf("active alerts = %v, error = %v, expected %v", active, err, expected)
		}
		for key := range active {
			found := false
			for _, kind := range expected {
				found = found || key.kind == kind
			}
			if !found {
				t.Fatalf("unexpected alert: %v", key)
			}
		}
	}
	observe := func(at time.Time, sensor sensorState) {
		g.collectors.observe(d.ID, func(o *observation) { o.Seen = at; o.Sensors = []sensorState{sensor} })
	}
	check(now)
	check(now.Add(offlineDelay - time.Second))
	check(now.Add(offlineDelay), collectorOffline)
	check(now.Add(offlineDelay+time.Second), collectorOffline)
	staleSince := now.Add(offlineDelay + 5*time.Second)
	stale := sensorState{ID: "uart1", Status: "warming_up"}
	observe(staleSince, stale)
	check(staleSince)
	observe(staleSince.Add(staleDelay), stale)
	check(staleSince.Add(staleDelay), sensorStale)

	last := staleSince.Add(staleDelay + time.Second)
	values := map[string]float64{"pm1": 0, "pm25": 0, "pm10": 0}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	start := last.Add(-time.Duration(zeroNoticeMS) * time.Millisecond)
	for at := start; !at.After(last); at = at.Add(2 * time.Second) {
		_, err := insertReading(tx, d.ID, at.Format(time.RFC3339Nano), reading{Sensor: "uart1", Model: "PMS5003T", At: at.UnixMilli(), Values: values}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	live := sensorState{ID: "uart1", Status: "online", Latest: &reading{At: last.UnixMilli(), Values: values}}
	observe(last, live)
	check(last, particlesZero)
	tracker = alertTracker{}
	check(last.Add(time.Second), particlesZero)
	end := last.Add(2 * time.Second)
	live.Latest = &reading{At: end.UnixMilli(), Values: map[string]float64{"pm1": 1, "pm25": 2, "pm10": 3}}
	observe(end, live)
	check(end)
	var count, recovered int
	if err := s.db.QueryRow("SELECT COUNT(*), SUM(end_reason='recovered') FROM alerts").Scan(&count, &recovered); err != nil || count != 3 || recovered != 3 {
		t.Fatalf("recorded %d episodes and %d recoveries: %v", count, recovered, err)
	}
}

func TestAutomaticBackupChecksDueAndKeepsSeven(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "active")
	dir := filepath.Join(root, "backup files")
	s, err := openStorage(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for i := 1; i <= 8; i++ {
		if err := os.WriteFile(filepath.Join(dir, now.Add(-time.Duration(i)*24*time.Hour).Format(autoBackupName)), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "manual.zip"), []byte("manual"), 0600); err != nil {
		t.Fatal(err)
	}
	g := &gateway{storage: s, dataDir: data, backupDir: dir}
	ctx := context.Background()
	if err := g.runBackupIfDue(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := g.runBackupIfDue(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	status, err := g.backupState(ctx)
	if err != nil || !status.Enabled || status.Success != now.UnixMilli() || status.Error != "" {
		t.Fatalf("backup status %+v: %v", status, err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 8 {
		t.Fatalf("kept %d files: %v", len(files), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "manual.zip")); err != nil {
		t.Fatal(err)
	}
	if err := restoreGatewayBackup(filepath.Join(dir, now.Format(autoBackupName)), filepath.Join(root, "restored")); err != nil {
		t.Fatal(err)
	}
}

func TestAppEnrollmentRequiresAnUnusedGrantForThatPhone(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	s, err := openStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var claims atomic.Uint32
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Collector-Owner") != s.owner {
			w.WriteHeader(403)
			return
		}
		if r.URL.Path == "/v1/claim" {
			claims.Add(1)
			jsonResponse(w, 200, map[string]any{})
			return
		}
		jsonResponse(w, 200, map[string]any{"v": 1, "device_id": "esp-fixture", "boot_id": "probe", "board": "ESP32-C3",
			"sensors": []map[string]any{{"id": "uart1", "model": "PMS5003T", "status": "online", "sample": map[string]any{"seq": 1, "values": map[string]int{"pm25": 7}}}}})
	}))
	defer fixture.Close()
	g := &gateway{storage: s, collectors: newCollectors(ctx, s), appAccess: &appAccess{URL: "https://fixture:8792"}}
	defer g.collectors.close()
	phone, token, err := s.makeToken("phone")
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := s.makeToken("other phone")
	if err != nil {
		t.Fatal(err)
	}
	codeRequest := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8791/api/v1/admin/tokens/"+phone.ID+"/enrollment", nil)
	codeRequest.RemoteAddr = "127.0.0.1:33000"
	codeRequest.Header.Set("X-Gateway-Web", "1")
	codeResponse := httptest.NewRecorder()
	g.routes().ServeHTTP(codeResponse, codeRequest)
	var credential struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(codeResponse.Body.Bytes(), &credential); err != nil || codeResponse.Code != 201 || credential.Code == "" {
		t.Fatal("issuing enrollment grant failed")
	}
	link := collectorLink{Type: "esp-collector", Version: 1, RemoteID: "esp-fixture", Endpoint: fixture.URL,
		Pin: fmt.Sprintf("%x", sha256.Sum256(fixture.Certificate().RawSubjectPublicKeyInfo)), Token: strings.Repeat("a", 64)}
	post := func(bearer, code string, source collectorLink) int {
		payload, _ := json.Marshal(map[string]any{"code": code, "name": "Living room", "area": "First floor", "link": source})
		r := httptest.NewRequest(http.MethodPost, "https://fixture:8792/api/v1/enrollment", bytes.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+bearer)
		reply := httptest.NewRecorder()
		g.appRoutes().ServeHTTP(reply, r)
		return reply.Code
	}
	if post(other, credential.Code, link) != 403 || post(token, "0000-0000-0000", link) != 403 || claims.Load() != 0 {
		t.Fatal("ungranted phone reached the device")
	}
	if post(token, credential.Code, link) != 201 || post(token, credential.Code, link) != 200 {
		t.Fatal("valid grant or identical retry failed")
	}
	link.RemoteID = "esp-other"
	if post(token, credential.Code, link) != 409 || claims.Load() != 1 {
		t.Fatal("grant accepted another device or repeated the claim")
	}
	grant := g.enrollment[phone.ID]
	grant.expires = time.Now().Add(-time.Second)
	g.enrollment[phone.ID] = grant
	if post(token, credential.Code, link) != 403 {
		t.Fatal("expired grant was accepted")
	}
}
