package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

func (g *gateway) startMonitor(address string) (*http.Server, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("局域网监控地址：%w", err)
	}
	ip := net.ParseIP(host).To4()
	if ip == nil || !ip.IsPrivate() {
		return nil, errors.New("局域网监控需要使用主机的私有 IPv4 地址")
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("查找网关所在网段：%w", err)
	}
	var subnet *net.IPNet
	for _, address := range addresses {
		if network, ok := address.(*net.IPNet); ok && network.IP.Equal(ip) {
			subnet = network
			break
		}
	}
	if subnet == nil {
		return nil, fmt.Errorf("未找到局域网监控地址 %s 对应的网卡", ip)
	}
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return nil, fmt.Errorf("启动局域网监控：%w", err)
	}
	certificate, err := appCertificate(filepath.Join(g.dataDir, appIdentityFile), ip)
	if err != nil {
		listener.Close()
		return nil, fmt.Errorf("准备局域网监控证书：%w", err)
	}
	server := &http.Server{Handler: g.webRoutes(subnet), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}}
	log.Printf("局域网只读监控 https://%s", listener.Addr())
	go func() {
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("局域网监控停止：%v", err)
		}
	}()
	return server, nil
}

func monitorRequest(r *http.Request, subnet *net.IPNet) bool {
	if r.TLS == nil {
		return false
	}
	source, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !subnet.Contains(net.ParseIP(source)) {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return subnet.IP.Equal(net.ParseIP(host))
}
