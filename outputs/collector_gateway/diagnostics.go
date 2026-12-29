package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const (
	serialControlPrefix = "COLLECTOR_CTL "
	clockInterval       = 15 * time.Minute
	logInterval         = 30 * time.Second
	frameInterval       = 10 * time.Second
	commandRetry        = 15 * time.Second
	commandTimeout      = 5 * time.Second
	maxDeviceEvents     = 64
)

type deviceEvent struct {
	Sequence uint32 `json:"seq"`
	Boot     uint32 `json:"boot"`
	Uptime   uint32 `json:"uptime_seconds"`
	UTC      uint32 `json:"utc_seconds,omitempty"`
	Code     uint16 `json:"code"`
	Detail   int32  `json:"detail"`
}

type deviceDiagnostics struct {
	Protocol   int           `json:"protocol,omitempty"`
	Boot       uint32        `json:"boot,omitempty"`
	Clock      string        `json:"clock"`
	ClockError string        `json:"clock_error,omitempty"`
	SyncedAt   int64         `json:"last_sync_ms,omitempty"`
	ReadAt     int64         `json:"logs_read_ms,omitempty"`
	ReadError  string        `json:"logs_error,omitempty"`
	Events     []deviceEvent `json:"events"`
}

type serialDiagnostics struct {
	set       *collectorSet
	device    string
	known     bool
	boot      uint32
	nextClock time.Time
	nextLogs  time.Time
	nextFrame time.Time
	frameSent time.Time
	clockSent time.Time
	logsSent  time.Time
	expected  int
	logFault  int32
	batch     []deviceEvent
}

func (s *serialDiagnostics) update(f func(*deviceDiagnostics)) {
	s.set.observe(s.device, func(o *observation) { f(&o.Diagnostics) })
}

func (s *serialDiagnostics) save() {
	if err := s.set.storage.saveDiagnostics(s.device, s.set.observed(s.device).Diagnostics); err != nil {
		log.Printf("保存采集器 %s 的诊断信息失败：%v", s.device, err)
	}
}

func (s *serialDiagnostics) tick(port io.Writer) error {
	if !s.known {
		return nil
	}
	now := time.Now()
	if !s.clockSent.IsZero() && now.Sub(s.clockSent) >= commandTimeout {
		s.clockSent = time.Time{}
		s.update(func(d *deviceDiagnostics) { d.Clock = "retry"; d.ClockError = "设备未回复对时请求" })
	}
	if !s.logsSent.IsZero() && now.Sub(s.logsSent) >= commandTimeout {
		s.logsSent, s.batch = time.Time{}, nil
		s.update(func(d *deviceDiagnostics) { d.ReadError = "设备日志读取超时" })
	}
	var commands strings.Builder
	if !now.Before(s.nextClock) {
		s.clockSent, s.nextClock = now, now.Add(commandRetry)
		fmt.Fprintf(&commands, serialControlPrefix+"TIME %d\n", now.UnixMilli())
	}
	if !now.Before(s.nextLogs) {
		s.logsSent, s.nextLogs = now, now.Add(commandRetry)
		s.batch = nil
		fmt.Fprintf(&commands, serialControlPrefix+"LOGS %d\n", now.UnixMilli())
	}
	if !now.Before(s.nextFrame) {
		s.frameSent, s.nextFrame = now, now.Add(frameInterval)
		commands.WriteString(serialControlPrefix + "PMS\n")
	}
	if commands.Len() == 0 {
		return nil
	}
	n, err := io.WriteString(port, commands.String())
	if err == nil && n != commands.Len() {
		return io.ErrShortWrite
	}
	return err
}

func (s *serialDiagnostics) ready(fields []string) {
	if len(fields) != 6 || fields[1] != "1" {
		return
	}
	boot, err := strconv.ParseUint(fields[2], 10, 32)
	if err != nil {
		return
	}
	var rssi *int
	if value, err := strconv.Atoi(fields[3]); err == nil && value >= -127 && value < 0 {
		rssi = &value
	}
	var ip string
	if a, err := netip.ParseAddr(fields[4]); err == nil && a.Is4() {
		ip = a.String()
	}
	status := fields[5]
	switch status {
	case "waiting", "warming_up", "online", "offline", "error", "stale":
	default:
		return
	}
	newBoot := !s.known || s.boot != uint32(boot)
	if newBoot {
		s.known, s.boot = true, uint32(boot)
		s.nextClock, s.nextLogs, s.clockSent, s.logsSent = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		s.nextFrame, s.frameSent = time.Time{}, time.Time{}
		s.batch = nil
	}
	s.set.observe(s.device, func(o *observation) {
		o.Seen, o.Model, o.IP, o.RSSI = time.Now(), "ESP32-C3", ip, rssi
		o.Error = ""
		sensor := sensorState{ID: "uart1", Model: "PMS5003T", Status: status}
		if len(o.Sensors) > 0 {
			sensor.Latest = o.Sensors[0].Latest
		}
		o.Sensors = []sensorState{sensor}
		if newBoot {
			o.Frame = nil
			if o.Diagnostics.Boot != s.boot {
				o.Diagnostics.SyncedAt = 0
			}
			o.Diagnostics.Protocol, o.Diagnostics.Boot = 1, s.boot
			o.Diagnostics.Clock, o.Diagnostics.ClockError = "pending", ""
		}
	})
}

func matchingReply(fields []string, sent time.Time) bool {
	return !sent.IsZero() && len(fields) > 1 && fields[1] == strconv.FormatInt(sent.UnixMilli(), 10)
}

func (s *serialDiagnostics) accept(line string) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return
	}
	switch fields[0] {
	case "READY":
		s.ready(fields)
	case "PMS":
		now := time.Now()
		if !s.frameSent.IsZero() && now.Sub(s.frameSent) <= commandTimeout {
			if frame := parseUARTFrame(fields, now); frame != nil {
				s.set.observe(s.device, func(o *observation) { o.Frame = frame })
				s.frameSent = time.Time{}
			}
		}
	case "SYNC":
		if len(fields) != 3 || !matchingReply(fields, s.clockSent) {
			return
		}
		code, err := strconv.ParseInt(fields[2], 10, 32)
		if err != nil {
			return
		}
		s.clockSent = time.Time{}
		now := time.Now()
		if code == 0 {
			s.nextClock = now.Add(clockInterval)
			s.update(func(d *deviceDiagnostics) { d.Clock, d.ClockError, d.SyncedAt = "synced", "", now.UnixMilli() })
			s.save()
		} else {
			s.update(func(d *deviceDiagnostics) { d.Clock, d.ClockError = "retry", fmt.Sprintf("ESP 返回错误 %d", code) })
		}
	case "BEGIN":
		if len(fields) != 4 || !matchingReply(fields, s.logsSent) {
			return
		}
		count, countErr := strconv.Atoi(fields[2])
		fault, faultErr := strconv.ParseInt(fields[3], 10, 32)
		if countErr == nil && faultErr == nil && count >= 0 && count <= maxDeviceEvents {
			s.batch, s.expected, s.logFault = make([]deviceEvent, 0, count), count, int32(fault)
		}
	case "EVENT":
		if s.batch == nil || len(s.batch) >= s.expected || len(fields) != 7 {
			return
		}
		var e deviceEvent
		_, err := fmt.Sscan(strings.TrimPrefix(line, "EVENT"), &e.Sequence, &e.Boot, &e.Uptime, &e.UTC, &e.Code, &e.Detail)
		if err == nil && e.Code != 0 {
			s.batch = append(s.batch, e)
		}
	case "END":
		if len(fields) != 2 || !matchingReply(fields, s.logsSent) || s.batch == nil || len(s.batch) != s.expected {
			return
		}
		s.logsSent = time.Time{}
		if s.logFault == 0 {
			now := time.Now()
			s.nextLogs = now.Add(logInterval)
			s.update(func(d *deviceDiagnostics) { d.Events, d.ReadAt, d.ReadError = s.batch, now.UnixMilli(), "" })
			s.save()
		} else {
			s.update(func(d *deviceDiagnostics) { d.ReadError = fmt.Sprintf("ESP 日志存储返回错误 %d", s.logFault) })
		}
		s.batch = nil
	}
}

type uartFrame struct {
	CheckedAt int64    `json:"checked_at_ms"`
	Valid     bool     `json:"valid"`
	Counts    []uint16 `json:"counts_per_0_1l,omitempty"`
	Error     uint8    `json:"sensor_error,omitempty"`
}

func parseUARTFrame(fields []string, now time.Time) *uartFrame {
	if len(fields) == 2 && fields[1] == "NONE" {
		return &uartFrame{CheckedAt: now.UnixMilli()}
	}
	if len(fields) != 3 || len(fields[2]) != 64 {
		return nil
	}
	payload, err := hex.DecodeString(fields[2])
	if err != nil || binary.BigEndian.Uint32(payload[:4]) != 0x424d001c {
		return nil
	}
	var sum uint16
	for _, value := range payload[:30] {
		sum += uint16(value)
	}
	if binary.BigEndian.Uint16(payload[30:]) != sum {
		return nil
	}
	counts := make([]uint16, 4)
	for i := range counts {
		counts[i] = binary.BigEndian.Uint16(payload[16+2*i:])
	}
	return &uartFrame{CheckedAt: now.UnixMilli(), Valid: true, Counts: counts, Error: payload[29]}
}
