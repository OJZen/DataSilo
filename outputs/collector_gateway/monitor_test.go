package main

import (
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMonitorDashboard(t *testing.T) {
	web, err := fs.Sub(assets, "web")
	if err != nil {
		t.Fatal(err)
	}
	subnet := &net.IPNet{IP: net.ParseIP("192.168.0.99").To4(), Mask: net.CIDRMask(24, 32)}
	handler := (&gateway{assets: web}).webRoutes(subnet)
	for _, tc := range []struct {
		method, host, path, peer string
		want                     int
	}{
		{"GET", "192.168.0.99:8791", "/", "192.168.0.20:53000", http.StatusOK},
		{"GET", "192.168.0.99:8791", "/api/v1/status", "192.168.0.20:53000", http.StatusOK},
		{"GET", "192.168.0.99:8791", "/api/v1/overview", "192.168.0.20:53000", http.StatusUnauthorized},
		{"GET", "192.168.0.99:8791", "/api/v1/devices/a/samples", "192.168.0.20:53000", http.StatusUnauthorized},
		{"GET", "192.168.0.99:8791", "/admin/", "192.168.0.20:53000", http.StatusNotFound},
		{"POST", "192.168.0.99:8791", "/api/v1/admin/backup", "192.168.0.20:53000", http.StatusNotFound},
		{"POST", "192.168.0.99:8791", "/api/v1/enrollment", "192.168.0.20:53000", http.StatusNotFound},
		{"GET", "192.168.0.99:8791", "/", "192.168.1.20:53000", http.StatusForbidden},
		{"GET", "example.com:8791", "/", "192.168.0.20:53000", http.StatusForbidden},
	} {
		t.Run(tc.method+" "+tc.host+tc.path+"/"+tc.peer, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, "https://"+tc.host+tc.path, nil)
			request.RemoteAddr = tc.peer
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tc.want {
				t.Errorf("status = %d, want %d", response.Code, tc.want)
			}
		})
	}
}
