package main

import (
	"context"
	"database/sql"
	"net/http"
	"time"
)

const (
	coverageBucketMS int64 = 10000
	zeroNoticeMS     int64 = 10 * 60 * 1000
	reportSpanLimit        = 8
)

const particleZeroSQL = `CASE WHEN json_extract(s.values_json,'$.pm1')=0 AND json_extract(s.values_json,'$.pm25')=0
	AND json_extract(s.values_json,'$.pm10')=0 THEN 1 ELSE 0 END`

type collectionSpan struct {
	From    int64 `json:"from_ms"`
	To      int64 `json:"to_ms"`
	Samples int   `json:"samples,omitempty"`
}

type collectionHistory struct {
	From           int64            `json:"from_ms,omitempty"`
	To             int64            `json:"to_ms"`
	Coverage       *float64         `json:"coverage_pct,omitempty"`
	PM25Mean       *float64         `json:"pm25_mean,omitempty"`
	Samples        int              `json:"samples"`
	GapCount       int              `json:"gap_count"`
	Gaps           []collectionSpan `json:"gaps"`
	RecoveredCount int              `json:"recovered_count"`
	Recovered      []collectionSpan `json:"recovered"`
	LastRecovery   int64            `json:"last_recovery_ms,omitempty"`
	ZeroSince      int64            `json:"zero_since_ms,omitempty"`
	ZeroDuration   int64            `json:"zero_duration_ms,omitempty"`
}

type collectionReport struct {
	collectionHistory
	DeviceID    string     `json:"device_id"`
	SensorID    string     `json:"sensor_id"`
	DeviceState string     `json:"device_status"`
	SensorState string     `json:"sensor_status"`
	SampleAt    int64      `json:"sample_at_ms,omitempty"`
	Live        bool       `json:"live"`
	Frame       *uartFrame `json:"uart_frame,omitempty"`
	Replay      string     `json:"replay"`
	WarmUntil   int64      `json:"warm_until_ms,omitempty"`
}

func sampleIsLive(deviceStatus string, sensor sensorState, now time.Time) bool {
	if sensor.Latest == nil || deviceStatus != "online" || sensor.Status != "online" {
		return false
	}
	age := now.UnixMilli() - sensor.Latest.At
	return age >= -5000 && age < coverageBucketMS
}

func (g *gateway) collectionStatus(w http.ResponseWriter, r *http.Request) error {
	cfg, err := g.device(r.PathValue("id"))
	if err != nil {
		return err
	}
	view, err := g.view(cfg, false)
	if err != nil {
		return err
	}
	id := r.URL.Query().Get("sensor")
	var sensor sensorState
	for _, candidate := range view.Sensors {
		if id == "" || candidate.ID == id {
			sensor = candidate
			break
		}
	}
	if id != "" && sensor.ID == "" {
		problem(w, 404, "没有找到该传感器")
		return nil
	}
	now := time.Now()
	history, err := g.storage.collectionHistory(r.Context(), cfg.ID, sensor.ID, now.UnixMilli())
	if err != nil {
		return err
	}
	o := g.collectors.observed(cfg.ID)
	report := collectionReport{
		collectionHistory: history, DeviceID: cfg.ID, SensorID: sensor.ID,
		DeviceState: view.Status, SensorState: sensor.Status, Frame: o.Frame, Replay: o.Replay,
		Live: sampleIsLive(view.Status, sensor, now),
	}
	if sensor.Latest != nil {
		report.SampleAt = sensor.Latest.At
	}
	if !report.Live || history.ZeroDuration < zeroNoticeMS {
		report.ZeroSince, report.ZeroDuration = 0, 0
	}
	if !cfg.Enabled || view.Status == "offline" {
		report.Replay = "disconnected"
	} else if report.Replay == "" {
		report.Replay = "unavailable"
	}
	if sensor.Status == "warming_up" {
		report.WarmUntil = warmUntil(o.Diagnostics, now.UnixMilli())
	}
	jsonResponse(w, 200, report)
	return nil
}

func warmUntil(diag deviceDiagnostics, now int64) int64 {
	var clock *deviceEvent
	for i := len(diag.Events) - 1; i >= 0; i-- {
		e := &diag.Events[i]
		if e.Boot != diag.Boot {
			continue
		}
		if clock == nil && e.UTC != 0 && (e.Code == 6 || e.Code == 7 || e.Code == 16) {
			clock = e
		}
		if e.Code != 8 {
			continue
		}
		utc := int64(e.UTC)
		if clock != nil && clock.Uptime >= e.Uptime && clock.Uptime-e.Uptime <= 60 {
			utc = int64(clock.UTC) - int64(clock.Uptime-e.Uptime)
		}
		until := utc*1000 + 30000
		if until > now && until <= now+30000 {
			return until
		}
		break
	}
	return 0
}

func (s *storage) collectionHistory(ctx context.Context, device, sensor string, now int64) (collectionHistory, error) {
	report := collectionHistory{To: now, Gaps: []collectionSpan{}, Recovered: []collectionSpan{}}
	if sensor == "" {
		return report, nil
	}
	var earliest sql.NullInt64
	if err := s.reads.QueryRowContext(ctx,
		"SELECT MIN(observed_at) FROM samples WHERE device_id=? AND sensor_id=?", device, sensor,
	).Scan(&earliest); err != nil {
		return report, err
	}
	if !earliest.Valid || earliest.Int64 >= now {
		return report, nil
	}
	report.From = max(earliest.Int64, now-int64(24*time.Hour/time.Millisecond))
	rows, err := s.reads.QueryContext(ctx, `SELECT s.observed_at, `+particleZeroSQL+`,
		CASE WHEN json_type(s.values_json,'$.pm25') IN ('integer','real')
		     THEN json_extract(s.values_json,'$.pm25') END,
		COALESCE(r.recovered_at,0)
		FROM samples s LEFT JOIN sample_recoveries r ON r.sample_id=s.id
		WHERE s.device_id=? AND s.sensor_id=? AND s.observed_at>=? AND s.observed_at<?
		ORDER BY s.observed_at,s.id`, device, sensor, report.From, now)
	if err != nil {
		return report, err
	}
	defer rows.Close()

	previous, bucket, covered := report.From, int64(-1), 0
	meanSum, bucketSum := 0.0, 0.0
	meanBuckets, pmCount := 0, 0
	for rows.Next() {
		var at, recoveredAt int64
		var zero bool
		var pm25 sql.NullFloat64
		if err := rows.Scan(&at, &zero, &pm25, &recoveredAt); err != nil {
			return report, err
		}
		report.Samples++
		if at-previous >= coverageBucketMS {
			report.addGap(previous, at)
			report.ZeroSince = 0
		}
		if !zero {
			report.ZeroSince = 0
		} else if report.ZeroSince == 0 {
			report.ZeroSince = at
		}
		previous = at
		if slot := (at - report.From) / coverageBucketMS; slot != bucket {
			covered++
			bucket = slot
			if pmCount != 0 {
				meanSum += bucketSum / float64(pmCount)
				meanBuckets++
				bucketSum, pmCount = 0, 0
			}
		}
		if pm25.Valid && pm25.Float64 >= 0 {
			bucketSum += pm25.Float64
			pmCount++
		}
		if recoveredAt != 0 {
			report.addRecovery(at, recoveredAt)
		}
	}
	if err := rows.Err(); err != nil {
		return report, err
	}
	if now-previous >= coverageBucketMS {
		report.addGap(previous, now)
	}
	if report.ZeroSince != 0 {
		report.ZeroDuration = previous - report.ZeroSince
	}
	if pmCount != 0 {
		meanSum += bucketSum / float64(pmCount)
		meanBuckets++
	}
	if meanBuckets != 0 {
		avg := meanSum / float64(meanBuckets)
		report.PM25Mean = &avg
	}
	slotCount := (now - report.From + coverageBucketMS - 1) / coverageBucketMS
	coverage := 100 * float64(covered) / float64(slotCount)
	report.Coverage = &coverage
	return report, nil
}

func (r *collectionHistory) addGap(from, to int64) {
	r.GapCount++
	r.Gaps = recentSpan(r.Gaps, collectionSpan{From: from, To: to})
}

func (r *collectionHistory) addRecovery(at, recoveredAt int64) {
	r.RecoveredCount++
	r.LastRecovery = max(r.LastRecovery, recoveredAt)
	if n := len(r.Recovered); n != 0 && at-r.Recovered[n-1].To < coverageBucketMS {
		r.Recovered[n-1].To = at
		r.Recovered[n-1].Samples++
		return
	}
	r.Recovered = recentSpan(r.Recovered, collectionSpan{From: at, To: at, Samples: 1})
}

func recentSpan(spans []collectionSpan, span collectionSpan) []collectionSpan {
	if len(spans) == reportSpanLimit {
		copy(spans, spans[1:])
		spans[len(spans)-1] = span
		return spans
	}
	return append(spans, span)
}
