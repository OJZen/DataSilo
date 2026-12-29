package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

type appAccess struct {
	URL            string
	Certificate    string
	certificateIPs []net.IP
	autoPort       int
	discoveryError string
}

func (a *appAccess) currentURL(db *storage) string {
	if a.autoPort != 0 {
		// Prefer the actual collectors' subnets when the host has several interfaces.
		var nearby []net.IP
		if configs, err := db.configs(); err == nil {
			for _, device := range configs {
				if device.Enabled && device.Transport == "lan" {
					host, _, _ := net.SplitHostPort(device.Endpoint)
					nearby = append(nearby, net.ParseIP(host))
				}
			}
		}
		nearby = append(nearby, a.certificateIPs...)
		return "https://" + net.JoinHostPort(appLANIP(nearby...).String(), strconv.Itoa(a.autoPort))
	}
	return a.URL
}

func (a *appAccess) pairing(token string, db *storage) (string, []byte) {
	payload, _ := json.Marshal(map[string]interface{}{
		"type": "collector-gateway", "v": 1, "url": a.currentURL(db),
		"certificate": a.Certificate, "token": token,
	})
	// A negative size gives each QR module an exact number of pixels.
	qr, err := qrcode.Encode(string(payload), qrcode.Medium, -3)
	if err != nil {
		log.Printf("生成 App 连接二维码失败：%v", err)
	}
	return string(payload), qr
}

func (g *gateway) startAppAccess(ctx context.Context, addr, dir string) (*http.Server, error) {
	host, service, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	port, err := strconv.ParseUint(service, 10, 16)
	if err != nil || port == 0 || (host != "auto" && (ip == nil || ip.IsUnspecified() || ip.IsMulticast())) {
		return nil, errors.New("请为 -app-listen 指定 auto:8792 或网关的局域网 IP 和端口")
	}
	cert, err := appCertificate(filepath.Join(dir, appIdentityFile), ip)
	if err != nil {
		return nil, fmt.Errorf("准备 App 接入证书：%w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	network := "tcp"
	access := &appAccess{URL: "https://" + addr, Certificate: base64.StdEncoding.EncodeToString(cert.Certificate[0]),
		certificateIPs: leaf.IPAddresses}
	handler := g.appRoutes()
	if host == "auto" {
		network, addr = "tcp4", net.JoinHostPort("0.0.0.0", service)
		access.autoPort = int(port)
		appRoutes := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peer, _, _ := net.SplitHostPort(r.RemoteAddr)
			if !appLocalIPv4(net.ParseIP(peer)) {
				problem(w, http.StatusForbidden, "App 接入仅限局域网")
				return
			}
			appRoutes.ServeHTTP(w, r)
		})
	}
	listener, err := net.Listen(network, addr)
	if err != nil {
		return nil, err
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(leaf.RawSubjectPublicKeyInfo))
	server := &http.Server{
		Handler: handler,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	if socket, listenErr := net.ListenUDP("udp4", &net.UDPAddr{Port: appDiscoveryPort}); listenErr != nil {
		access.discoveryError = fmt.Sprintf("自动发现未启动（UDP %d）", appDiscoveryPort)
		log.Printf("%s：%v", access.discoveryError, listenErr)
	} else {
		server.RegisterOnShutdown(func() { socket.Close() })
		go serveAppDiscovery(ctx, socket, pin, int(port))
	}
	g.appAccess = access
	go func() {
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("App 接入服务退出：%v", err)
		}
	}()
	log.Printf("App HTTPS 只读接口 %s", access.currentURL(g.storage))
	return server, nil
}

func (g *gateway) appRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/status", serve(g.requireApp(g.status)))
	mux.HandleFunc("GET /api/v1/overview", serve(g.requireApp(g.overview)))
	mux.HandleFunc("GET /api/v1/devices", serve(g.requireApp(g.deviceList)))
	mux.HandleFunc("GET /api/v1/devices/{id}", serve(g.requireApp(g.getDevice)))
	mux.HandleFunc("GET /api/v1/devices/{id}/samples", serve(g.requireApp(g.history)))
	mux.HandleFunc("GET /api/v1/devices/{id}/collection", serve(g.requireApp(g.collectionStatus)))
	mux.HandleFunc("GET /api/v1/references", serve(g.requireApp(g.references)))
	mux.HandleFunc("GET /api/v1/alerts", serve(g.requireApp(g.alerts)))
	mux.HandleFunc("POST /api/v1/enrollment", serve(g.enrollFromApp))
	return mux
}

func (g *gateway) requireApp(next action) action {
	return func(w http.ResponseWriter, r *http.Request) error {
		if g.appBearer(r) == "" {
			appUnauthorized(w)
			return nil
		}
		return next(w, r)
	}
}

func (g *gateway) appBearer(r *http.Request) string {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if r.TLS == nil || len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return g.storage.appTokenID(parts[1])
}

func appUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	problem(w, http.StatusUnauthorized, "需要有效的 App 只读令牌")
}

func appCertificate(path string, ip net.IP) (tls.Certificate, error) {
	var key *ecdsa.PrivateKey
	now := time.Now()
	bundle, err := os.ReadFile(path)
	if err == nil {
		pair, err := tls.X509KeyPair(bundle, bundle)
		if err != nil {
			return tls.Certificate{}, err
		}
		cert, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return tls.Certificate{}, err
		}
		if !now.Before(cert.NotBefore) && cert.NotAfter.After(now.Add(30*24*time.Hour)) &&
			(ip == nil || cert.VerifyHostname(ip.String()) == nil) {
			return pair, nil
		}
		var ok bool
		key, ok = pair.PrivateKey.(*ecdsa.PrivateKey)
		if !ok {
			return tls.Certificate{}, errors.New("App 接入私钥格式无效")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, err
		}
	} else {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	if ip == nil {
		ip = appLANIP()
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Collector Gateway"},
		IPAddresses:  []net.IP{ip},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(4, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	bundle = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private})...)
	if err := writeAppIdentity(path, bundle); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(bundle, bundle)
}

func writeAppIdentity(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".app-identity-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
