package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	autoBackupInterval = 24 * time.Hour
	autoBackupRetry    = 15 * time.Minute
	autoBackupRetain   = 7
	autoBackupName     = "collector-auto-20060102T150405.000000000Z.zip"
)

type backupStatus struct {
	Enabled bool   `json:"enabled"`
	Attempt int64  `json:"last_attempt_ms,omitempty"`
	Success int64  `json:"last_success_ms,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (g *gateway) backupState(ctx context.Context) (backupStatus, error) {
	status := backupStatus{Enabled: g.backupDir != ""}
	err := g.storage.db.QueryRowContext(ctx, "SELECT attempted_at,succeeded_at,error FROM automatic_backup WHERE id=1").
		Scan(&status.Attempt, &status.Success, &status.Error)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return status, err
}

func (g *gateway) automaticBackupStatus(w http.ResponseWriter, r *http.Request) error {
	status, err := g.backupState(r.Context())
	if err == nil {
		jsonResponse(w, 200, status)
	}
	return err
}

func (g *gateway) runBackups(ctx context.Context) {
	for ctx.Err() == nil {
		if err := g.runBackupIfDue(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("自动备份：%v", err)
		}
		if !sleepUntil(ctx, time.Minute) {
			return
		}
	}
}

func (g *gateway) runBackupIfDue(ctx context.Context, now time.Time) error {
	status, err := g.backupState(ctx)
	if err != nil || !status.Enabled {
		return err
	}
	if status.Error != "" && status.Attempt != 0 && now.Sub(time.UnixMilli(status.Attempt)) < autoBackupRetry {
		return nil
	}
	if status.Success != 0 && now.Sub(time.UnixMilli(status.Success)) < autoBackupInterval {
		path := filepath.Join(g.backupDir, time.UnixMilli(status.Success).UTC().Format(autoBackupName))
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return nil
		}
	}
	// Use the database timestamp as the precise filename key across restarts.
	stamp := now.UTC().Truncate(time.Millisecond)
	status.Attempt = stamp.UnixMilli()
	status.Error = ""
	err = g.publishAutomaticBackup(ctx, stamp)
	if err == nil {
		status.Success = stamp.UnixMilli()
		err = retainAutomaticBackups(g.backupDir)
	}
	if err != nil {
		status.Error = err.Error()
	}
	_, recordErr := g.storage.db.ExecContext(ctx, `INSERT INTO automatic_backup(id,attempted_at,succeeded_at,error) VALUES(1,?,?,?)
		ON CONFLICT(id) DO UPDATE SET attempted_at=excluded.attempted_at,succeeded_at=excluded.succeeded_at,error=excluded.error`,
		status.Attempt, status.Success, status.Error)
	return errors.Join(err, recordErr)
}

func (g *gateway) publishAutomaticBackup(ctx context.Context, stamp time.Time) error {
	if err := os.MkdirAll(g.backupDir, 0700); err != nil {
		return err
	}
	partial, err := os.CreateTemp(g.backupDir, ".collector-backup-*.partial")
	if err != nil {
		return err
	}
	defer os.Remove(partial.Name())
	err = writeGatewayBackup(ctx, g.dataDir, partial)
	if err == nil {
		err = partial.Sync()
	}
	if err := errors.Join(err, partial.Close(), ctx.Err()); err != nil {
		return err
	}
	return os.Rename(partial.Name(), filepath.Join(g.backupDir, stamp.Format(autoBackupName)))
}

func retainAutomaticBackups(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var backups []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), "collector-auto-") {
			continue
		}
		if _, err := time.Parse(autoBackupName, entry.Name()); err == nil {
			backups = append(backups, entry.Name())
		}
	}
	slices.Sort(backups)
	for _, old := range backups[:max(0, len(backups)-autoBackupRetain)] {
		if err := os.Remove(filepath.Join(dir, old)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
