package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppDiscoveryRepliesForPairedPublicKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loopback := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	listener, err := net.ListenUDP("udp4", loopback)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	const nonce = "bfae2543f37541e8bcd396e5322d4e79"
	pin := shaText("paired identity")
	go serveAppDiscovery(ctx, listener, pin, 18792)
	client, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte("COLLECTOR_GATEWAY_DISCOVER 1 " + shaText("other identity") + " " + nonce)); err != nil {
		t.Fatal(err)
	}
	client.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var response [192]byte
	if _, err := client.Read(response[:]); err == nil {
		t.Fatal("gateway responded to an unrelated public key")
	}
	if _, err := client.Write([]byte("COLLECTOR_GATEWAY_DISCOVER 1 " + pin + " " + nonce)); err != nil {
		t.Fatal(err)
	}
	client.SetReadDeadline(time.Now().Add(time.Second))
	n, err := client.Read(response[:])
	if err != nil || string(response[:n]) != "COLLECTOR_GATEWAY 1 "+pin+" "+nonce+" 18792" {
		t.Fatalf("unexpected discovery response: %q (%v)", response[:n], err)
	}
}

func TestAppPairingAndReadOnlyAccess(t *testing.T) {
	dir := t.TempDir()
	db, err := openStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	web, err := fs.Sub(assets, "web")
	if err != nil {
		t.Fatal(err)
	}
	host := net.ParseIP("127.0.0.1")
	pemPath := filepath.Join(dir, "app-identity.pem")
	identity, err := appCertificate(pemPath, host)
	if err != nil {
		t.Fatal(err)
	}
	restart, err := appCertificate(pemPath, host)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(identity.Certificate[0], restart.Certificate[0]) {
		t.Fatal("App certificate changed across restarts")
	}
	g := &gateway{storage: db, collectors: newCollectors(context.Background(), db), assets: web}
	listener := httptest.NewUnstartedServer(g.appRoutes())
	listener.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{identity}}
	listener.StartTLS()
	defer listener.Close()
	g.appAccess = &appAccess{
		URL: listener.URL, Certificate: base64.StdEncoding.EncodeToString(identity.Certificate[0]),
	}

	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8791/api/v1/admin/tokens",
		strings.NewReader("{\"name\":\"Android test\"}"))
	request.RemoteAddr = "127.0.0.1:10000"
	request.Header.Set("X-Gateway-Web", "1")
	reply := httptest.NewRecorder()
	g.routes().ServeHTTP(reply, request)
	var created struct {
		Token      string
		Pairing    string
		Credential accessToken
		QRPNG      []byte `json:"qr_png"`
	}
	if err := json.Unmarshal(reply.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if reply.Code != 201 || created.Token == "" || created.Credential.ID == "" {
		t.Fatalf("App connection creation returned %d", reply.Code)
	}
	var config struct {
		Type        string
		V           int
		URL         string
		Certificate []byte
		Token       string
	}
	if err := json.Unmarshal([]byte(created.Pairing), &config); err != nil {
		t.Fatal(err)
	}
	if config.Type != "collector-gateway" || config.V != 1 || config.Token != created.Token ||
		config.URL != listener.URL || !bytes.Equal(config.Certificate, identity.Certificate[0]) {
		t.Fatal("Connection code does not describe the issued credential and TLS listener")
	}
	picture, err := png.Decode(bytes.NewReader(created.QRPNG))
	if err != nil {
		t.Fatalf("App QR is not a PNG: %v", err)
	}
	if picture.Bounds().Dx()%3 != 0 {
		t.Fatal("QR modules should occupy a whole number of pixels")
	}
	cert, err := x509.ParseCertificate(config.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	defer client.CloseIdleConnections()
	check := func(method, path, token string, want int) {
		t.Helper()
		req, err := http.NewRequest(method, config.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		io.Copy(io.Discard, res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, res.StatusCode, want)
		}
	}
	check("GET", "/api/v1/overview", "", 401)
	check("GET", "/api/v1/overview", config.Token, 200)
	check("GET", "/api/v1/references", config.Token, 200)
	check("GET", "/api/v1/devices/missing/collection", "", 401)
	check("GET", "/api/v1/devices/missing/collection", config.Token, 404)
	check("GET", "/api/v1/admin/tokens", config.Token, 404)
	check("POST", "/api/v1/admin/devices", config.Token, 404)
	if err := db.revokeToken(created.Credential.ID); err != nil {
		t.Fatal(err)
	}
	check("GET", "/api/v1/overview", config.Token, 401)
}
