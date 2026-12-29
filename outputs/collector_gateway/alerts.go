package main

import (
	"context"
	"log"
	"net/http"
	"time"
)

const (
	collectorOffline = "device_offline"
	sensorStale      = "sensor_stale"
	particlesZero    = "particles_zero"
	collectorTimeout = 15 * time.Second
	offlineDelay     = 2 * time.Minute
	staleDelay       = time.Minute
)

type alertKey struct {
	device string
	sensor string
	kind   string
}

type alertRecord struct {
	ID        int64  `json:"id"`
	DeviceID  string `json:"device_id"`
	Name      string `json:"name"`
	SensorID  string `json:"sensor_id,omitempty"`
	Kind      string `json:"kind"`
	StartedAt int64  `json:"started_at_ms"`
	EndedAt   int64  `json:"ended_at_ms,omitempty"`
	EndReason string `json:"end_reason,omitempty"`
}

func isCollectorOnline(seen, now time.Time) bool {
	return !seen.IsZero() && now.Sub(seen) <= collectorTimeout
}

func (g *gateway) runAlerts(ctx context.Context) {
	tracker := alertTracker{pending: make(map[alertKey]time.Time)}
	for ctx.Err() == nil {
		if err := g.checkAlerts(ctx, &tracker, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("更新异常记录：%v", err)
		}
		if !sleepUntil(ctx, 5*time.Second) {
			return
		}
	}
}

type alertTracker struct {
	pending map[alertKey]time.Time
}

func (g *gateway) checkAlerts(ctx context.Context, tracker *alertTracker, now time.Time) error {
	configs, err := g.storage.configs()
	if err != nil {
		return err
	}
	active, err := g.storage.activeAlerts(ctx)
	if err != nil {
		return err
	}
	pending := make(map[alertKey]time.Time)
	check := func(key alertKey, bad bool, delay time.Duration) error {
		if !bad {
			if id := active[key]; id != 0 {
				return g.storage.endAlert(ctx, id, now, "recovered")
			}
			return nil
		}
		if active[key] != 0 {
			return nil
		}
		since := tracker.pending[key]
		if since.IsZero() {
			since = now
		}
		pending[key] = since
		if now.Sub(since) >= delay {
			return g.storage.addAlert(ctx, key, since.UnixMilli())
		}
		return nil
	}
	for _, d := range configs {
		if !d.Enabled {
			for key, id := range active {
				if key.device == d.ID {
					if err := g.storage.endAlert(ctx, id, now, "paused"); err != nil {
						return err
					}
				}
			}
			continue
		}
		o := g.collectors.observed(d.ID)
		online := isCollectorOnline(o.Seen, now)
		if err := check(alertKey{device: d.ID, kind: collectorOffline}, !online, offlineDelay); err != nil {
			return err
		}
		if !online {
			// A missing collector leaves the sensor's last known condition unconfirmed.
			continue
		}
		sensors := make(map[string]sensorState, len(o.Sensors))
		for _, sensor := range o.Sensors {
			sensors[sensor.ID] = sensor
		}
		last, err := g.storage.latestBySensor(d.ID)
		if err != nil {
			return err
		}
		for _, sample := range last {
			if _, reported := sensors[sample.Sensor]; !reported {
				sensors[sample.Sensor] = sensorState{ID: sample.Sensor, Status: "stale"}
			}
		}
		for _, sensor := range sensors {
			live := sampleIsLive("online", sensor, now)
			if err := check(alertKey{d.ID, sensor.ID, sensorStale}, !live, staleDelay); err != nil {
				return err
			}
			if live {
				if err := g.checkParticles(ctx, alertKey{d.ID, sensor.ID, particlesZero}, active, sensor.Latest, now); err != nil {
					return err
				}
			}
		}
	}
	tracker.pending = pending
	return nil
}

func (g *gateway) checkParticles(ctx context.Context, key alertKey, active map[alertKey]int64, sample *reading, now time.Time) error {
	pm1, hasPM1 := sample.Values["pm1"]
	pm25, hasPM25 := sample.Values["pm25"]
	pm10, hasPM10 := sample.Values["pm10"]
	if !hasPM1 || !hasPM25 || !hasPM10 {
		return nil
	}
	if pm1 != 0 || pm25 != 0 || pm10 != 0 {
		if id := active[key]; id != 0 {
			return g.storage.endAlert(ctx, id, now, "recovered")
		}
		return nil
	}
	if active[key] != 0 {
		return nil
	}
	since, err := g.storage.continuousZero(ctx, key, sample.At)
	if err != nil || since == 0 {
		return err
	}
	return g.storage.addAlert(ctx, key, since)
}

func (s *storage) continuousZero(ctx context.Context, key alertKey, latest int64) (int64, error) {
	rows, err := s.reads.QueryContext(ctx, `SELECT s.observed_at, `+particleZeroSQL+` FROM samples s
		WHERE s.device_id=? AND s.sensor_id=? AND s.observed_at BETWEEN ? AND ?
		ORDER BY s.observed_at DESC,s.id DESC`, key.device, key.sensor, latest-zeroNoticeMS-coverageBucketMS, latest)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	previous := latest
	for rows.Next() {
		var at int64
		var zero bool
		if err := rows.Scan(&at, &zero); err != nil {
			return 0, err
		}
		if !zero || previous-at >= coverageBucketMS {
			break
		}
		if latest-at >= zeroNoticeMS {
			return at, nil
		}
		previous = at
	}
	return 0, rows.Err()
}

func (s *storage) activeAlerts(ctx context.Context) (map[alertKey]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,device_id,sensor_id,kind FROM alerts WHERE ended_at IS NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := make(map[alertKey]int64)
	for rows.Next() {
		var key alertKey
		var id int64
		if err := rows.Scan(&id, &key.device, &key.sensor, &key.kind); err != nil {
			return nil, err
		}
		active[key] = id
	}
	return active, rows.Err()
}

func (s *storage) addAlert(ctx context.Context, key alertKey, at int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO alerts(device_id,sensor_id,kind,started_at) VALUES(?,?,?,?)
		ON CONFLICT(device_id,sensor_id,kind) WHERE ended_at IS NULL DO NOTHING`, key.device, key.sensor, key.kind, at)
	return err
}

func (s *storage) endAlert(ctx context.Context, id int64, at time.Time, reason string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE alerts SET ended_at=?,end_reason=? WHERE id=? AND ended_at IS NULL", at.UnixMilli(), reason, id)
	return err
}

func (g *gateway) alerts(w http.ResponseWriter, r *http.Request) error {
	rows, err := g.storage.db.QueryContext(r.Context(), `SELECT a.id,a.device_id,d.name,a.sensor_id,a.kind,a.started_at,
		COALESCE(a.ended_at,0),COALESCE(a.end_reason,'') FROM alerts a JOIN devices d ON a.device_id=d.id
		ORDER BY a.ended_at IS NULL DESC,a.id DESC LIMIT 100`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]alertRecord, 0)
	for rows.Next() {
		var a alertRecord
		if err := rows.Scan(&a.ID, &a.DeviceID, &a.Name, &a.SensorID, &a.Kind, &a.StartedAt, &a.EndedAt, &a.EndReason); err != nil {
			return err
		}
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	jsonResponse(w, 200, map[string]any{"alerts": items})
	return nil
}
