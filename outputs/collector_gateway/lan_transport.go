package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const lanDiscoveryPort = 45127

func lanCandidates(parent context.Context) ([]candidate, error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	broadcast := make(chan []candidate, 1)
	go func() { broadcast <- discoverBroadcast(ctx) }()
	mdns, _ := mdnsCandidates(ctx)
	devices := map[string]candidate{}
	for _, device := range append(mdns, <-broadcast...) {
		devices[device.ID] = device
	}
	found := make([]candidate, 0, len(devices))
	for _, device := range devices {
		found = append(found, device)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	return found, nil
}

func discoverBroadcast(ctx context.Context) []candidate {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil
	}
	defer socket.Close()
	until, _ := ctx.Deadline()
	socket.SetDeadline(until)
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	destinations := map[string]net.IP{"255.255.255.255": net.IPv4bcast}
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			subnet, ok := address.(*net.IPNet)
			if !ok || len(subnet.Mask) != net.IPv4len || !subnet.IP.IsPrivate() {
				continue
			}
			ip := subnet.IP.To4()
			if ip == nil {
				continue
			}
			end := make(net.IP, net.IPv4len)
			for i := range end {
				end[i] = ip[i] | ^subnet.Mask[i]
			}
			destinations[end.String()] = end
		}
	}
	for _, ip := range destinations {
		socket.WriteToUDP([]byte("ESP_COLLECT_DISCOVER 1"), &net.UDPAddr{IP: ip, Port: lanDiscoveryPort})
	}
	var results []candidate
	var buffer [128]byte
	for {
		n, peer, err := socket.ReadFromUDP(buffer[:])
		if err != nil {
			break
		}
		fields := strings.Fields(string(buffer[:n]))
		if len(fields) != 4 || fields[0] != "ESP_COLLECT" || fields[1] != "1" ||
			!simpleID.MatchString(fields[2]) {
			continue
		}
		endpoint, err := lanEndpoint(net.JoinHostPort(peer.IP.String(), fields[3]))
		if err == nil {
			results = append(results, candidate{ID: fields[2], Name: fields[2], Endpoint: endpoint,
				Transport: "lan", Details: "局域网发现 · 待验证身份"})
		}
	}
	return results
}

type lanHTTPError int

func (e lanHTTPError) Error() string {
	switch e {
	case 401:
		return "采集器连接码无效"
	case 403:
		return "采集器需要确认绑定"
	case 409:
		return "采集器已绑定到其他网关"
	default:
		return fmt.Sprintf("采集器返回 HTTP %d", int(e))
	}
}

func lanJSON(ctx context.Context, client *http.Client, d deviceConfig, owner, method, path string,
	query url.Values, clock string, out interface{}) error {
	target := url.URL{Scheme: "https", Host: d.Endpoint, Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.Secret)
	req.Header.Set("X-Collector-Owner", owner)
	req.Header.Set("X-Collector-Id", d.RemoteID)
	req.Header.Set("Accept", "application/json")
	if clock != "" {
		req.Header.Set("X-Collector-Epoch-Ms", clock)
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return lanHTTPError(res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil {
		return err
	}
	if len(data) > 65536 || (out != nil && json.Unmarshal(data, out) != nil) {
		return errors.New("采集器响应格式无效")
	}
	return nil
}

func claimLAN(ctx context.Context, d deviceConfig, owner string) (espSnapshot, error) {
	client := clientFor(d.Pin)
	defer client.CloseIdleConnections()
	err := lanJSON(ctx, client, d, owner, http.MethodPost, "/v1/claim", nil, "", nil)
	if err != nil && err != lanHTTPError(404) && err != lanHTTPError(405) {
		return espSnapshot{}, err
	}
	snapshot, snapshotErr := fetchSnapshot(ctx, client, d, owner)
	if snapshotErr == nil && snapshot.History && err != nil {
		return espSnapshot{}, errors.New("采集器未开放绑定接口")
	}
	return snapshot, snapshotErr
}

func validFlashID(id uint64) bool {
	return id >= 256 && id < 1<<40 && id&255 < 254
}

type lanHistoryPage struct {
	Next    uint64 `json:"next"`
	Samples []struct {
		ID     uint64             `json:"id"`
		Boot   uint32             `json:"boot"`
		Uptime uint32             `json:"uptime_seconds"`
		UTC    uint32             `json:"utc_seconds"`
		Values map[string]float64 `json:"values"`
	} `json:"samples"`
}

func (c *collectorSet) runLANMaintenance(ctx context.Context, d deviceConfig) {
	client := clientFor(d.Pin)
	defer client.CloseIdleConnections()
	var nextClock, nextLogs time.Time
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(nextClock) {
			err := lanJSON(ctx, client, d, c.storage.owner, http.MethodPost, "/v1/time",
				nil, strconv.FormatInt(now.UnixMilli(), 10), nil)
			c.observe(d.ID, func(o *observation) {
				if err != nil {
					nextClock = now.Add(commandRetry)
					o.Diagnostics.Clock, o.Diagnostics.ClockError = "retry", err.Error()
				} else {
					nextClock = now.Add(clockInterval)
					o.Diagnostics.Clock, o.Diagnostics.ClockError, o.Diagnostics.SyncedAt = "synced", "", now.UnixMilli()
				}
			})
		}
		if ctx.Err() == nil && !now.Before(nextLogs) {
			nextLogs = now.Add(logInterval)
			c.readLANDiagnostics(ctx, client, d)
		}
		if ctx.Err() != nil {
			return
		}
		c.replayLAN(ctx, client, d)
		if !sleepUntil(ctx, 2*time.Second) {
			return
		}
	}
}

func (c *collectorSet) replayLAN(ctx context.Context, client *http.Client, d deviceConfig) {
	cursor, err := c.storage.replayCursor(d.ID)
	set := func(state string) { c.observe(d.ID, func(o *observation) { o.Replay = state }) }
	if err != nil {
		set("retry")
		return
	}
	for i := 0; i < 4 && ctx.Err() == nil; i++ {
		args := url.Values{"after": {strconv.FormatUint(cursor, 10)}}
		var page lanHistoryPage
		err := lanJSON(ctx, client, d, c.storage.owner, http.MethodGet, "/v1/history", args, "", &page)
		if err != nil || page.Next < cursor || page.Next >= 1<<40 || len(page.Samples) > maxHistoryBatch {
			set("retry")
			return
		}
		if page.Next == cursor && len(page.Samples) == 0 {
			set("caught_up")
			return
		}
		batch := make([]flashSample, 0, len(page.Samples))
		last := cursor
		for _, sample := range page.Samples {
			if !validFlashID(sample.ID) || sample.ID <= last || sample.ID > page.Next || len(sample.Values) == 0 || len(sample.Values) > 32 {
				set("retry")
				return
			}
			for metric := range sample.Values {
				if !metricID.MatchString(metric) {
					set("retry")
					return
				}
			}
			batch = append(batch, flashSample{sample.ID, sample.Boot, sample.Uptime, sample.UTC, sample.Values})
			last = sample.ID
		}
		recovered, err := c.storage.saveReplay(d.ID, page.Next, batch, time.Now())
		if err != nil {
			set("retry")
			return
		}
		if recovered != 0 {
			set("recovering")
		}
		cursor = page.Next
	}
}

func (c *collectorSet) readLANDiagnostics(ctx context.Context, client *http.Client, d deviceConfig) {
	var reply struct {
		Boot   uint32        `json:"boot"`
		Events []deviceEvent `json:"events"`
		Frame  string        `json:"frame_hex"`
	}
	if err := lanJSON(ctx, client, d, c.storage.owner, http.MethodGet, "/v1/diagnostics", nil, "", &reply); err != nil {
		c.observe(d.ID, func(o *observation) { o.Diagnostics.ReadError = err.Error() })
		return
	}
	if len(reply.Events) > maxDeviceEvents {
		return
	}
	now := time.Now()
	frame := parseUARTFrame([]string{"PMS", "0", reply.Frame}, now)
	if reply.Frame == "" {
		frame = parseUARTFrame([]string{"PMS", "NONE"}, now)
	}
	c.observe(d.ID, func(o *observation) {
		o.Frame = frame
		o.Diagnostics.Protocol, o.Diagnostics.Boot = 1, reply.Boot
		o.Diagnostics.ReadAt, o.Diagnostics.ReadError, o.Diagnostics.Events = now.UnixMilli(), "", reply.Events
	})
	c.storage.saveDiagnostics(d.ID, c.observed(d.ID).Diagnostics)
}
