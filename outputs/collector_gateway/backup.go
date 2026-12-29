package main

import (
	"archive/zip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
)

const gatewayDBFile = "gateway.db"
const appIdentityFile = "app-identity.pem"
const backupManifestFile = "manifest.json"

type backupManifest struct {
	Version     int  `json:"version"`
	AppIdentity bool `json:"app_identity"`
}

func snapshotDatabase(ctx context.Context, source, target string) error {
	db, err := readDatabase(source)
	if err != nil {
		return err
	}
	defer db.Close()
	connection, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer connection.Close()
	destination, err := databaseURI(target, "rwc")
	if err != nil {
		return err
	}
	return connection.Raw(func(raw any) (err error) {
		backup, err := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(destination)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, backup.Finish()) }()
		for ctx.Err() == nil {
			more, err := backup.Step(128)
			if err != nil || !more {
				return err
			}
		}
		return ctx.Err()
	})
}

func writeGatewayBackup(ctx context.Context, dataDir string, output io.Writer) error {
	identity, err := os.ReadFile(filepath.Join(dataDir, appIdentityFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if _, err := tls.X509KeyPair(identity, identity); err != nil {
			return fmt.Errorf("读取 App 接入身份：%w", err)
		}
	}
	temp, err := os.MkdirTemp("", "collector-snapshot-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	snapshot := filepath.Join(temp, gatewayDBFile)
	if err := snapshotDatabase(ctx, filepath.Join(dataDir, gatewayDBFile), snapshot); err != nil {
		return fmt.Errorf("创建 SQLite 快照：%w", err)
	}
	archive := zip.NewWriter(output)
	manifest, err := archive.Create(backupManifestFile)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(manifest).Encode(backupManifest{Version: 1, AppIdentity: identity != nil}); err != nil {
		return err
	}
	if identity != nil {
		entry, err := archive.Create(appIdentityFile)
		if err != nil {
			return err
		}
		if _, err := entry.Write(identity); err != nil {
			return err
		}
	}
	file, err := os.Open(snapshot)
	if err != nil {
		return err
	}
	defer file.Close()
	entry, err := archive.Create(gatewayDBFile)
	if err != nil {
		return err
	}
	if _, err := io.Copy(entry, file); err != nil {
		return err
	}
	return archive.Close()
}

func saveGatewayBackup(ctx context.Context, dataDir, target string) error {
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = writeGatewayBackup(ctx, dataDir, file)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		os.Remove(target)
		return err
	}
	return nil
}

func restoreGatewayBackup(source, dataDir string) error {
	target, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return errors.New("恢复目标需使用尚未创建的 -data 目录")
	}
	archive, err := zip.OpenReader(source)
	if err != nil {
		return err
	}
	defer archive.Close()
	files := make(map[string]*zip.File, 3)
	for _, entry := range archive.File {
		name := entry.Name
		if (name != backupManifestFile && name != gatewayDBFile && name != appIdentityFile) ||
			files[name] != nil || !entry.Mode().IsRegular() {
			return errors.New("备份包包含无效文件")
		}
		files[name] = entry
	}
	manifest, err := readBackupEntry(files[backupManifestFile], 1024)
	if err != nil {
		return err
	}
	var info backupManifest
	if json.Unmarshal(manifest, &info) != nil || info.Version != 1 || files[gatewayDBFile] == nil ||
		info.AppIdentity != (files[appIdentityFile] != nil) {
		return errors.New("备份格式不受支持或文件不完整")
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".collector-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if info.AppIdentity {
		identity, err := readBackupEntry(files[appIdentityFile], 64*1024)
		if err != nil {
			return err
		}
		if _, err := tls.X509KeyPair(identity, identity); err != nil {
			return fmt.Errorf("备份中的 App 接入身份无效：%w", err)
		}
		if err := os.WriteFile(filepath.Join(staging, appIdentityFile), identity, 0600); err != nil {
			return err
		}
	}
	database := filepath.Join(staging, gatewayDBFile)
	if err := extractBackupDB(files[gatewayDBFile], database); err != nil {
		return err
	}
	if err := validateGatewayDB(database); err != nil {
		return fmt.Errorf("备份数据库校验失败：%w", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return errors.New("恢复目标已存在")
	}
	return os.Rename(staging, target)
}

func readBackupEntry(entry *zip.File, maxBytes uint64) ([]byte, error) {
	if entry == nil || entry.UncompressedSize64 > maxBytes {
		return nil, errors.New("备份清单或证书文件无效")
	}
	file, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, int64(maxBytes)+1))
}

func extractBackupDB(entry *zip.File, path string) error {
	input, err := entry.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, input)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func validateGatewayDB(path string) error {
	db, err := readDatabase(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var integrity, owner string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return errors.New("SQLite 完整性检查失败")
	}
	if err := db.QueryRow("SELECT owner FROM gateway_identity WHERE id=1").Scan(&owner); err != nil {
		return err
	}
	_, err = normalizePin(owner)
	return err
}

func (g *gateway) downloadBackup(w http.ResponseWriter, r *http.Request) error {
	file, err := os.CreateTemp("", "collector-gateway-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	// A backup may take longer than the default response deadline for interactive endpoints.
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if err := writeGatewayBackup(r.Context(), g.dataDir, file); err != nil {
		return err
	}
	name := "collector-gateway-" + time.Now().Format("20060102-150405") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(w, r, name, time.Time{}, file)
	return nil
}
