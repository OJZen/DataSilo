package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var errMissing = errors.New("记录不存在")

type deviceConfig struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Area      string `json:"area"`
	Transport string `json:"transport"`
	Endpoint  string `json:"endpoint"`
	Enabled   bool   `json:"enabled"`
	Model     string `json:"model"`
	RemoteID  string `json:"remote_id,omitempty"`
	Pin       string `json:"-"`
	Secret    string `json:"-"`
	USBKey    string `json:"-"`
}

type reading struct {
	At     int64              `json:"at_ms"`
	Sensor string             `json:"sensor_id"`
	Model  string             `json:"model"`
	Values map[string]float64 `json:"values"`
}

type point struct {
	At    int64   `json:"at_ms"`
	Value float64 `json:"value"`
	Count int     `json:"count"`
}

type accessToken struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Prefix  string `json:"prefix"`
	Created int64  `json:"created_at_ms"`
}

type storage struct {
	db    *sql.DB
	reads *sql.DB
	owner string
}

func databaseURI(path, mode string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute := filepath.ToSlash(abs)
	if !strings.HasPrefix(absolute, "/") {
		absolute = "/" + absolute
	}
	uri := url.URL{Scheme: "file", Path: absolute}
	uri.RawQuery = url.Values{"mode": {mode}, "_pragma": {"busy_timeout(4000)"}}.Encode()
	return uri.String(), nil
}

func readDatabase(path string) (*sql.DB, error) {
	uri, err := databaseURI(path, "ro")
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", uri)
}

func (s *storage) close() error {
	return errors.Join(s.reads.Close(), s.db.Close())
}

func openStorage(dir string) (*storage, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, gatewayDBFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}

	uri, err := databaseURI(path, "rw")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=4000;
PRAGMA foreign_keys=ON;
CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    area TEXT NOT NULL,
    transport TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    enabled INTEGER NOT NULL,
    model TEXT NOT NULL,
    remote_id TEXT NOT NULL,
    pin TEXT NOT NULL,
    secret TEXT NOT NULL,
    usb_key TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS samples (
    id INTEGER PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    sensor_id TEXT NOT NULL,
    model TEXT NOT NULL,
    observed_at INTEGER NOT NULL,
    origin TEXT NOT NULL,
    values_json TEXT NOT NULL,
    UNIQUE(device_id, sensor_id, origin)
);
CREATE INDEX IF NOT EXISTS samples_by_time ON samples(device_id, observed_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS samples_retention ON samples(observed_at);
CREATE TABLE IF NOT EXISTS sample_recoveries (
    sample_id INTEGER PRIMARY KEY REFERENCES samples(id) ON DELETE CASCADE,
    recovered_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sample_heads (
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    sensor_id TEXT NOT NULL,
    model TEXT NOT NULL,
    observed_at INTEGER NOT NULL,
    values_json TEXT NOT NULL,
    PRIMARY KEY(device_id, sensor_id)
);
CREATE TABLE IF NOT EXISTS device_diagnostics (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    snapshot TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS serial_replay (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    cursor INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS untimed_samples (
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    origin TEXT NOT NULL,
    boot INTEGER NOT NULL,
    uptime INTEGER NOT NULL,
    received_at INTEGER NOT NULL,
    values_json TEXT NOT NULL,
    PRIMARY KEY(device_id, origin)
);
CREATE INDEX IF NOT EXISTS untimed_retention ON untimed_samples(received_at);
CREATE TABLE IF NOT EXISTS gateway_identity (
    id INTEGER PRIMARY KEY CHECK (id=1),
    owner TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS app_tokens (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    prefix TEXT NOT NULL,
    digest TEXT UNIQUE NOT NULL,
    created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS alerts (
    id INTEGER PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    sensor_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    ended_at INTEGER,
    end_reason TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS active_alerts ON alerts(device_id,sensor_id,kind) WHERE ended_at IS NULL;
CREATE TABLE IF NOT EXISTS automatic_backup (
    id INTEGER PRIMARY KEY CHECK(id=1),
    attempted_at INTEGER NOT NULL,
    succeeded_at INTEGER NOT NULL,
    error TEXT NOT NULL
);`); err != nil {
		db.Close()
		return nil, err
	}
	var schemaVersion int
	if err := db.QueryRow("PRAGMA user_version").Scan(&schemaVersion); err != nil {
		db.Close()
		return nil, err
	}
	if schemaVersion < 1 {
		_, err := db.Exec(`INSERT OR IGNORE INTO sample_heads(device_id,sensor_id,model,observed_at,values_json)
		    SELECT device_id,sensor_id,model,observed_at,values_json FROM (
		        SELECT device_id,sensor_id,model,observed_at,values_json,
		               ROW_NUMBER() OVER(PARTITION BY device_id,sensor_id ORDER BY observed_at DESC,id DESC) rn
		        FROM samples
		    ) WHERE rn=1;
		    PRAGMA user_version=1;`)
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	owner, err := randomHex(32)
	if err == nil {
		_, err = db.Exec("INSERT OR IGNORE INTO gateway_identity(id,owner) VALUES(1,?)", owner)
	}
	if err == nil {
		err = db.QueryRow("SELECT owner FROM gateway_identity WHERE id=1").Scan(&owner)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	reads, err := readDatabase(path)
	if err != nil {
		db.Close()
		return nil, err
	}
	reads.SetMaxOpenConns(2)
	return &storage{db: db, reads: reads, owner: owner}, nil
}

const configColumns = "id,name,area,transport,endpoint,enabled,model,remote_id,pin,secret,usb_key"

func (s *storage) configs() ([]deviceConfig, error) {
	rows, err := s.db.Query("SELECT " + configColumns + " FROM devices ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]deviceConfig, 0)
	for rows.Next() {
		var item deviceConfig
		if err = rows.Scan(&item.ID, &item.Name, &item.Area, &item.Transport, &item.Endpoint, &item.Enabled,
			&item.Model, &item.RemoteID, &item.Pin, &item.Secret, &item.USBKey); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *storage) recordConfig(d deviceConfig) error {
	_, err := s.db.Exec("INSERT INTO devices ("+configColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?)",
		d.ID, d.Name, d.Area, d.Transport, d.Endpoint, d.Enabled, d.Model, d.RemoteID, d.Pin, d.Secret, d.USBKey)
	return err
}

func (s *storage) changeConfig(d deviceConfig) error {
	r, err := s.db.Exec("UPDATE devices SET name=?, area=?, enabled=? WHERE id=?", d.Name, d.Area, d.Enabled, d.ID)
	return hasRow(r, err)
}

func (s *storage) migrateToLAN(d deviceConfig) error {
	result, err := s.db.Exec(`UPDATE devices SET name=?,area=?,transport='lan',endpoint=?,enabled=?,model=?,
	    remote_id=?,pin=?,secret=? WHERE id=? AND transport='serial'`,
		d.Name, d.Area, d.Endpoint, d.Enabled, d.Model, d.RemoteID, d.Pin, d.Secret, d.ID)
	return hasRow(result, err)
}

func (s *storage) changeEndpoint(id string, endpoint string) error {
	result, err := s.db.Exec("UPDATE devices SET endpoint=? WHERE id=?", endpoint, id)
	return hasRow(result, err)
}

func (s *storage) removeDevice(id string) error {
	r, err := s.db.Exec("DELETE FROM devices WHERE id=?", id)
	return hasRow(r, err)
}

func hasRow(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := r.RowsAffected()
	if err == nil && count == 0 {
		return errMissing
	}
	return err
}

func (s *storage) save(id, origin string, sample reading) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := insertReading(tx, id, origin, sample, 0); err != nil {
		return err
	}
	return tx.Commit()
}

func insertReading(tx *sql.Tx, id, origin string, sample reading, recoveredAt int64) (bool, error) {
	buf, err := json.Marshal(sample.Values)
	if err != nil {
		return false, err
	}
	result, err := tx.Exec(`INSERT INTO samples(device_id,sensor_id,model,observed_at,origin,values_json)
	    VALUES(?,?,?,?,?,?) ON CONFLICT(device_id,sensor_id,origin) DO NOTHING`,
		id, sample.Sensor, sample.Model, sample.At, origin, buf)
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if inserted > 0 {
		if recoveredAt != 0 {
			sampleID, err := result.LastInsertId()
			if err != nil {
				return false, err
			}
			if _, err := tx.Exec("INSERT INTO sample_recoveries(sample_id,recovered_at) VALUES(?,?)",
				sampleID, recoveredAt); err != nil {
				return false, err
			}
		}
		_, err = tx.Exec(`INSERT INTO sample_heads(device_id,sensor_id,model,observed_at,values_json)
		    VALUES(?,?,?,?,?) ON CONFLICT(device_id,sensor_id) DO UPDATE SET model=excluded.model,
		    observed_at=excluded.observed_at,values_json=excluded.values_json
		    WHERE excluded.observed_at >= sample_heads.observed_at`, id, sample.Sensor, sample.Model, sample.At, buf)
		if err != nil {
			return false, err
		}
	}
	return inserted > 0, nil
}

func (s *storage) replayCursor(id string) (uint64, error) {
	var cursor uint64
	err := s.db.QueryRow("SELECT cursor FROM serial_replay WHERE device_id=?", id).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return cursor, err
}

func (s *storage) saveReplay(id string, cursor uint64, batch []flashSample, now time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	recovered := 0
	for _, item := range batch {
		reading := item.reading(now)
		origin := item.origin()
		if reading.At != 0 {
			inserted, err := insertReading(tx, id, origin, reading, now.UnixMilli())
			if err != nil {
				return 0, err
			}
			if inserted {
				recovered++
			}
			if _, err := tx.Exec("DELETE FROM untimed_samples WHERE device_id=? AND origin=?", id, origin); err != nil {
				return 0, err
			}
			continue
		}
		values, err := json.Marshal(item.values)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO untimed_samples(device_id,origin,boot,uptime,received_at,values_json)
		    SELECT ?,?,?,?,?,? WHERE NOT EXISTS (
		        SELECT 1 FROM samples WHERE device_id=? AND sensor_id='uart1' AND origin=?
		    )`, id, origin, item.boot, item.uptime, now.UnixMilli(), values, id, origin); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO serial_replay(device_id,cursor) VALUES(?,?)
	    ON CONFLICT(device_id) DO UPDATE SET cursor=excluded.cursor WHERE excluded.cursor > serial_replay.cursor`,
		id, cursor); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return recovered, nil
}

func (s *storage) untimedCount(id string) (int, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM untimed_samples WHERE device_id=?", id).Scan(&count)
	return count, err
}

func (s *storage) diagnostics(id string) (deviceDiagnostics, error) {
	var snapshot deviceDiagnostics
	var body []byte
	err := s.db.QueryRow("SELECT snapshot FROM device_diagnostics WHERE device_id=?", id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	err = json.Unmarshal(body, &snapshot)
	return snapshot, err
}

func (s *storage) saveDiagnostics(id string, snapshot deviceDiagnostics) error {
	body, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO device_diagnostics(device_id,snapshot) VALUES(?,?)
	    ON CONFLICT(device_id) DO UPDATE SET snapshot=excluded.snapshot`, id, string(body))
	return err
}

func (s *storage) recent(ctx context.Context, id, sensor string, count int) ([]reading, error) {
	rows, err := s.reads.QueryContext(ctx, `SELECT observed_at,sensor_id,model,values_json FROM samples
      WHERE device_id=? AND (?='' OR sensor_id=?) ORDER BY observed_at DESC,id DESC LIMIT ?`, id, sensor, sensor, count)
	if err != nil {
		return nil, err
	}
	return readSamples(rows)
}

func readSamples(rows *sql.Rows) ([]reading, error) {
	defer rows.Close()
	result := make([]reading, 0)
	for rows.Next() {
		var sample reading
		var data []byte
		if err := rows.Scan(&sample.At, &sample.Sensor, &sample.Model, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &sample.Values); err != nil {
			return nil, err
		}
		result = append(result, sample)
	}
	return result, rows.Err()
}

func (s *storage) latestBySensor(id string) ([]reading, error) {
	rows, err := s.db.Query(`SELECT observed_at,sensor_id,model,values_json FROM sample_heads
	    WHERE device_id=? AND observed_at>=? ORDER BY sensor_id`, id, time.Now().Add(-retention*24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	return readSamples(rows)
}

func (s *storage) series(ctx context.Context, id, sensor, metric string, from int64, step int64) ([]point, error) {
	rows, err := s.reads.QueryContext(ctx, `SELECT observed_at/?*? AS bucket,
        AVG(json_extract(values_json,?)), COUNT(*) FROM samples
        WHERE device_id=? AND sensor_id=? AND observed_at>=?
        AND json_type(values_json,?) IN ('integer','real')
        GROUP BY bucket ORDER BY bucket`, step, step, "$."+metric, id, sensor, from, "$."+metric)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]point, 0)
	for rows.Next() {
		var p point
		if err := rows.Scan(&p.At, &p.Value, &p.Count); err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

func (s *storage) prune(until time.Time) error {
	_, err := s.db.Exec("DELETE FROM samples WHERE observed_at<?", until.UnixMilli())
	if err == nil {
		_, err = s.db.Exec("DELETE FROM untimed_samples WHERE received_at<?", until.UnixMilli())
	}
	return err
}

func randomHex(n int) (string, error) {
	data := make([]byte, n)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}

func shaText(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }

func (s *storage) makeToken(label string) (accessToken, string, error) {
	id, err := randomHex(9)
	if err != nil {
		return accessToken{}, "", err
	}
	raw, err := randomHex(32)
	if err != nil {
		return accessToken{}, "", err
	}
	raw = "cg_" + raw
	item := accessToken{ID: id, Name: label, Prefix: raw[:11], Created: time.Now().UnixMilli()}
	_, err = s.db.Exec("INSERT INTO app_tokens(id,name,prefix,digest,created) VALUES(?,?,?,?,?)",
		item.ID, item.Name, item.Prefix, shaText(raw), item.Created)
	return item, raw, err
}

func (s *storage) tokens() ([]accessToken, error) {
	rows, err := s.db.Query("SELECT id,name,prefix,created FROM app_tokens ORDER BY created DESC,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]accessToken, 0)
	for rows.Next() {
		var token accessToken
		if err := rows.Scan(&token.ID, &token.Name, &token.Prefix, &token.Created); err != nil {
			return nil, err
		}
		result = append(result, token)
	}
	return result, rows.Err()
}

func (s *storage) appTokenID(token string) string {
	if len(token) != 67 || token[:3] != "cg_" {
		return ""
	}
	var id string
	if err := s.db.QueryRow("SELECT id FROM app_tokens WHERE digest=?", shaText(token)).Scan(&id); err != nil {
		return ""
	}
	return id
}

func (s *storage) revokeToken(id string) error {
	r, err := s.db.Exec("DELETE FROM app_tokens WHERE id=?", id)
	return hasRow(r, err)
}
