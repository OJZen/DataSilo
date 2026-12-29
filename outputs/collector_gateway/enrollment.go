package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

const enrollmentLifetime = 10 * time.Minute

type enrollmentGrant struct {
	digest   string
	expires  time.Time
	deviceID string
	remoteID string
	pin      string
}

type collectorLink struct {
	Type     string `json:"type"`
	Version  int    `json:"v"`
	RemoteID string `json:"device_id"`
	Endpoint string `json:"endpoint"`
	Pin      string `json:"pin"`
	Token    string `json:"token"`
}

func (g *gateway) issueEnrollment(w http.ResponseWriter, r *http.Request) error {
	g.mutations.Lock()
	defer g.mutations.Unlock()
	if g.appAccess == nil {
		problem(w, 409, "请先启用 App 接入")
		return nil
	}
	tokenID := r.PathValue("id")
	var exists bool
	if err := g.storage.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM app_tokens WHERE id=?)", tokenID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return errMissing
	}
	code, err := randomHex(6)
	if err != nil {
		return err
	}
	if g.enrollment == nil {
		g.enrollment = make(map[string]enrollmentGrant)
	}
	now := time.Now()
	for id, grant := range g.enrollment {
		if !now.Before(grant.expires) {
			delete(g.enrollment, id)
		}
	}
	expires := now.Add(enrollmentLifetime)
	g.enrollment[tokenID] = enrollmentGrant{digest: shaText(code), expires: expires}
	jsonResponse(w, 201, map[string]any{
		"code": strings.ToUpper(code[:4] + "-" + code[4:8] + "-" + code[8:]), "expires_at_ms": expires.UnixMilli(),
	})
	return nil
}

func (g *gateway) enrollFromApp(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Code string          `json:"code"`
		Name string          `json:"name"`
		Area string          `json:"area"`
		Link json.RawMessage `json:"link"`
	}
	if !body(w, r, &input) {
		return nil
	}
	g.mutations.Lock()
	defer g.mutations.Unlock()
	tokenID := g.appBearer(r)
	if tokenID == "" {
		appUnauthorized(w)
		return nil
	}
	code := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(input.Code), "-", ""))
	grant, ok := g.enrollment[tokenID]
	if !ok || time.Now().After(grant.expires) || len(code) != 12 ||
		subtle.ConstantTimeCompare([]byte(shaText(code)), []byte(grant.digest)) != 1 {
		problem(w, 403, "添加授权码无效或已过期，请从网关重新获取")
		return nil
	}
	var link collectorLink
	if json.Unmarshal(input.Link, &link) != nil || link.Type != "esp-collector" || link.Version != 1 {
		problem(w, 400, "无法识别采集器连接信息，请重新读取 BLE 连接码")
		return nil
	}
	name, validName := validateLabel(input.Name, 40, true)
	area, validArea := validateLabel(input.Area, 40, false)
	if !validName || !validArea {
		problem(w, 400, "请输入设备名称，名称和位置最多 40 个字符")
		return nil
	}
	cfg, err := lanDeviceConfig(name, area, link)
	if err != nil {
		problem(w, 400, err.Error())
		return nil
	}
	if grant.deviceID != "" {
		if grant.remoteID != cfg.RemoteID || grant.pin != cfg.Pin {
			problem(w, 409, "此授权码已用于添加一台采集器")
			return nil
		}
		jsonResponse(w, 200, map[string]string{"id": grant.deviceID})
		return nil
	}
	all, err := g.storage.configs()
	if err != nil {
		return err
	}
	for _, d := range all {
		if d.Transport == "lan" && d.RemoteID == cfg.RemoteID {
			if d.Pin != cfg.Pin {
				problem(w, 409, "设备 ID 已使用，采集器公钥不匹配")
				return nil
			}
			jsonResponse(w, 200, map[string]string{"id": d.ID})
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 11*time.Second)
	defer cancel()
	if err := g.findAndVerifyCollector(ctx, &cfg); err != nil {
		problem(w, 422, "设备验证失败："+err.Error())
		return nil
	}
	if err := g.storage.recordConfig(cfg); err != nil {
		return err
	}
	grant.deviceID, grant.remoteID, grant.pin = cfg.ID, cfg.RemoteID, cfg.Pin
	g.enrollment[tokenID] = grant
	g.collectors.configure(cfg)
	jsonResponse(w, 201, map[string]string{"id": cfg.ID})
	return nil
}

func lanDeviceConfig(name, area string, link collectorLink) (deviceConfig, error) {
	d := deviceConfig{Name: name, Area: area, Transport: "lan", Enabled: true, Model: "ESP32"}
	var err error
	if strings.TrimSpace(link.Endpoint) != "" {
		d.Endpoint, err = lanEndpoint(link.Endpoint)
		if err != nil {
			return d, err
		}
	}
	d.Pin, err = normalizePin(link.Pin)
	if err != nil {
		return d, err
	}
	d.RemoteID, d.Secret = strings.TrimSpace(link.RemoteID), strings.TrimSpace(link.Token)
	if !simpleID.MatchString(d.RemoteID) || len(d.Secret) < 16 || len(d.Secret) > 256 || strings.ContainsAny(d.Secret, "\r\n\t ") {
		return d, errors.New("请填写采集器设备 ID 和读取令牌")
	}
	d.ID = "lan-" + shaText(d.RemoteID)[:12]
	return d, nil
}

func (g *gateway) verifyCollector(ctx context.Context, d *deviceConfig) error {
	snap, err := claimLAN(ctx, *d, g.storage.owner)
	if err == nil && snap.Board != "" {
		d.Model = snap.Board
	}
	return err
}

func (g *gateway) findAndVerifyCollector(ctx context.Context, d *deviceConfig) error {
	if d.Endpoint != "" {
		err := g.verifyCollector(ctx, d)
		var response lanHTTPError
		if err == nil || errors.As(err, &response) {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	devices, err := lanCandidates(ctx)
	if err != nil {
		return err
	}
	for _, device := range devices {
		if device.ID == d.RemoteID {
			d.Endpoint = device.Endpoint
			return g.verifyCollector(ctx, d)
		}
	}
	return errors.New("网关没有发现这台采集器，请确认它已连上同一局域网")
}
