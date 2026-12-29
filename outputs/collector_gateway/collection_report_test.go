package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"
)

func TestCollectionReportSeparatesRecoveredSamplesFromGaps(t *testing.T) {
	s, err := openStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	const device, sensor = "test", "uart1"
	if err := s.recordConfig(deviceConfig{ID: device, Name: "test", Transport: "serial", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	values := map[string]float64{"pm1": 0, "pm25": 0, "pm10": 0}
	item := func(sec int64) flashSample {
		return flashSample{id: 256 + uint64(sec), utc: uint32(start.Unix() + sec), values: values}
	}
	now := start.Add(37 * time.Second)
	for _, seconds := range []int64{0, 2, 4, 18, 20, 32, 34, 36} {
		v := item(seconds)
		if err := s.save(device, v.origin(), v.reading(now)); err != nil {
			t.Fatal(err)
		}
	}
	read := func() collectionHistory {
		t.Helper()
		report, err := s.collectionHistory(context.Background(), device, sensor, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if report := read(); report.GapCount != 2 || report.RecoveredCount != 0 || report.ZeroSince != start.Add(32*time.Second).UnixMilli() {
		t.Fatalf("unexpected report for missing samples: %+v", report)
	}
	count, err := s.saveReplay(device, item(18).id, []flashSample{item(4), item(8), item(10), item(12), item(14), item(18)}, now)
	if err != nil || count != 4 {
		t.Fatalf("replay inserted %d samples, error %v", count, err)
	}
	count, err = s.saveReplay(device, item(18).id, []flashSample{item(8), item(10)}, now)
	if err != nil || count != 0 {
		t.Fatalf("retry inserted %d samples, error %v", count, err)
	}
	report := read()
	if report.Samples != 12 || report.RecoveredCount != 4 || len(report.Recovered) != 1 ||
		report.GapCount != 1 || report.Gaps[0].From != start.Add(20*time.Second).UnixMilli() ||
		report.PM25Mean == nil || *report.PM25Mean != 0 || report.ZeroDuration != 4000 {
		t.Fatalf("gaps, recovered and real zeros were not kept distinct: %+v", report)
	}
}

func TestSampleAndUARTFreshness(t *testing.T) {
	now := time.Unix(1796824000, 0)
	s := sensorState{Status: "online", Latest: &reading{At: now.Add(-2 * time.Second).UnixMilli()}}
	if !sampleIsLive("online", s, now) || sampleIsLive("offline", s, now) ||
		sampleIsLive("online", s, now.Add(12*time.Second)) {
		t.Fatal("old readings must not appear live")
	}
	var frame [32]byte
	binary.BigEndian.PutUint32(frame[:], 0x424d001c)
	binary.BigEndian.PutUint16(frame[16:], 572)
	var sum uint16
	for _, b := range frame[:30] {
		sum += uint16(b)
	}
	binary.BigEndian.PutUint16(frame[30:], sum)
	parsed := parseUARTFrame([]string{"PMS", "36000", hex.EncodeToString(frame[:])}, now)
	if parsed == nil || !parsed.Valid || parsed.Counts[0] != 572 || parsed.CheckedAt != now.UnixMilli() {
		t.Fatalf("valid PMS response rejected: %+v", parsed)
	}
	frame[16] ^= 1
	if parseUARTFrame([]string{"PMS", "36000", hex.EncodeToString(frame[:])}, now) != nil {
		t.Fatal("UART frame with corrupted checksum accepted")
	}
	if none := parseUARTFrame([]string{"PMS", "NONE"}, now); none == nil || none.Valid {
		t.Fatal("no frame must be distinct from a zero reading")
	}
}
