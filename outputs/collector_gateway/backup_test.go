package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOnlineBackupRestoresHistoryAndPairings(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "existing gateway")
	s, err := openStorage(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	config := deviceConfig{ID: "esp-backup", Name: "PMS5003T", Transport: "lan", Endpoint: "192.168.0.4:443",
		RemoteID: "esp-backup", Enabled: true, Pin: shaText("device pin"), Secret: "device-secret"}
	if err := s.recordConfig(config); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	values := map[string]float64{"pm25": 8}
	if _, err := s.saveReplay(config.ID, 256, []flashSample{{256, 1, 15, uint32(now.Unix()), values}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDiagnostics(config.ID, deviceDiagnostics{Clock: "synced", SyncedAt: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	_, token, err := s.makeToken("paired phone")
	if err != nil {
		t.Fatal(err)
	}
	oldTLS, err := appCertificate(filepath.Join(data, appIdentityFile), net.ParseIP("192.168.0.3"))
	if err != nil {
		t.Fatal(err)
	}
	oldLeaf, err := x509.ParseCertificate(oldTLS.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE devices SET name='uncommitted'"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "gateway backup.zip")
	if err := saveGatewayBackup(context.Background(), data, file); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "moved gateway")
	if err := restoreGatewayBackup(file, destination); err != nil {
		t.Fatal(err)
	}
	if err := restoreGatewayBackup(file, destination); err == nil {
		t.Fatal("restore accepted an existing data directory")
	}
	restored, err := openStorage(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.close()
	configs, err := restored.configs()
	if err != nil || len(configs) != 1 || configs[0] != config || restored.owner != s.owner {
		t.Fatal("restored gateway did not retain its original collector binding")
	}
	cursor, err := restored.replayCursor(config.ID)
	if err != nil || cursor != 256 {
		t.Fatalf("restore replay cursor: %d, %v", cursor, err)
	}
	last, err := restored.recent(context.Background(), config.ID, "uart1", 1)
	if err != nil || len(last) != 1 || last[0].Values["pm25"] != 8 {
		t.Fatalf("restored history: %v, %v", last, err)
	}
	diagnostics, err := restored.diagnostics(config.ID)
	if err != nil || diagnostics.SyncedAt != now.UnixMilli() {
		t.Fatal("missing restored diagnostics")
	}
	newTLS, err := appCertificate(filepath.Join(destination, appIdentityFile), net.ParseIP("192.168.1.3"))
	if err != nil {
		t.Fatal(err)
	}
	newLeaf, err := x509.ParseCertificate(newTLS.Certificate[0])
	if err != nil || !bytes.Equal(oldLeaf.RawSubjectPublicKeyInfo, newLeaf.RawSubjectPublicKeyInfo) || bytes.Equal(oldTLS.Certificate[0], newTLS.Certificate[0]) {
		t.Fatal("moving to a new address must retain the original App public key")
	}
	web, err := fs.Sub(assets, "web")
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{storage: restored, dataDir: destination, collectors: newCollectors(context.Background(), restored), assets: web}
	app := httptest.NewUnstartedServer(g.appRoutes())
	app.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{newTLS}}
	app.StartTLS()
	defer app.Close()
	client := clientFor(fmt.Sprintf("%x", sha256.Sum256(oldLeaf.RawSubjectPublicKeyInfo)))
	defer client.CloseIdleConnections()
	request, _ := http.NewRequest(http.MethodGet, app.URL+"/api/v1/overview", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("previously paired App returned HTTP %d", response.StatusCode)
	}
	request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8791/api/v1/admin/backup", nil)
	request.RemoteAddr = "192.168.0.9:12345"
	request.Header.Set("X-Gateway-Web", "1")
	reply := httptest.NewRecorder()
	g.routes().ServeHTTP(reply, request)
	if reply.Code != 403 {
		t.Fatalf("remote backup request returned HTTP %d", reply.Code)
	}
	request.RemoteAddr = "127.0.0.1:12345"
	reply = httptest.NewRecorder()
	g.routes().ServeHTTP(reply, request)
	if reply.Code != 200 || !bytes.HasPrefix(reply.Body.Bytes(), []byte("PK")) {
		t.Fatalf("local backup returned HTTP %d or an invalid ZIP", reply.Code)
	}
	invalid := filepath.Join(root, "truncated.zip")
	if err := os.WriteFile(invalid, reply.Body.Bytes()[:10], 0600); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(root, "failed restore")
	if err := restoreGatewayBackup(invalid, failed); err == nil {
		t.Fatal("restore accepted a truncated ZIP")
	}
	if _, err := os.Stat(failed); !os.IsNotExist(err) {
		t.Fatal("failed restore left a data directory")
	}
}
