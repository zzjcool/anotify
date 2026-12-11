package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

type DBFileStats struct {
	PageSize      int64 `json:"pageSize"`
	PageCount     int64 `json:"pageCount"`
	FreelistCount int64 `json:"freelistCount"`
	DataBytes     int64 `json:"dataBytes"`
	FreeBytes     int64 `json:"freeBytes"`
	FileBytes     int64 `json:"fileBytes"`
	WalBytes      int64 `json:"walBytes"`
}

type CompactReport struct {
	Before         DBFileStats `json:"before"`
	After          DBFileStats `json:"after"`
	ReclaimedBytes int64       `json:"reclaimedBytes"`
}

type IntegrityReport struct {
	OK                bool     `json:"ok"`
	IntegrityIssues   []string `json:"integrityIssues"`
	ForeignKeyIssues  int      `json:"foreignKeyIssues"`
	ForeignKeyDetails []string `json:"foreignKeyDetails"`
}

func (d *DB) FileStats(ctx context.Context) (DBFileStats, error) {
	var s DBFileStats
	for _, p := range []struct {
		dst    *int64
		pragma string
	}{
		{&s.PageSize, `PRAGMA page_size`},
		{&s.PageCount, `PRAGMA page_count`},
		{&s.FreelistCount, `PRAGMA freelist_count`},
	} {
		if err := d.QueryRowContext(ctx, p.pragma).Scan(p.dst); err != nil {
			return DBFileStats{}, fmt.Errorf("db file stats %s: %w", p.pragma, err)
		}
	}
	s.DataBytes = s.PageCount * s.PageSize
	s.FreeBytes = s.FreelistCount * s.PageSize
	if d.path != "" {
		var err error
		if s.FileBytes, err = fileBytes(d.path); err != nil {
			return DBFileStats{}, err
		}
		if s.WalBytes, err = fileBytes(d.path + "-wal"); err != nil {
			return DBFileStats{}, err
		}
	}
	return s, nil
}

func fileBytes(path string) (int64, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", path, err)
	}
	return info.Size(), nil
}

func (d *DB) Compact(ctx context.Context) (CompactReport, error) {
	if err := d.checkpointTruncate(ctx); err != nil {
		return CompactReport{}, err
	}
	before, err := d.FileStats(ctx)
	if err != nil {
		return CompactReport{}, err
	}
	if _, err := d.ExecContext(ctx, `VACUUM`); err != nil {
		return CompactReport{}, fmt.Errorf("vacuum: %w", err)
	}
	if err := d.checkpointTruncate(ctx); err != nil {
		return CompactReport{}, err
	}
	after, err := d.FileStats(ctx)
	if err != nil {
		return CompactReport{}, err
	}
	return CompactReport{Before: before, After: after, ReclaimedBytes: before.FileBytes - after.FileBytes}, nil
}

func (d *DB) checkpointTruncate(ctx context.Context) error {
	var busy, logFrames, checkpointed int64
	if err := d.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("wal checkpoint 被占用（busy=%d）：先停掉服务再重试", busy)
	}
	return nil
}

func (d *DB) IntegrityCheck(ctx context.Context) (IntegrityReport, error) {
	rep, err := d.integrityScan(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return rep, err
	}
	fk, err := d.foreignKeyScan(ctx)
	if err != nil {
		return rep, err
	}
	rep.ForeignKeyIssues = fk.ForeignKeyIssues
	rep.ForeignKeyDetails = fk.ForeignKeyDetails
	rep.OK = len(rep.IntegrityIssues) == 0 && rep.ForeignKeyIssues == 0
	return rep, nil
}

func (d *DB) QuickCheck(ctx context.Context) (IntegrityReport, error) {
	rep, err := d.integrityScan(ctx, `PRAGMA quick_check`)
	if err != nil {
		return rep, err
	}
	rep.OK = len(rep.IntegrityIssues) == 0
	return rep, nil
}

func (d *DB) integrityScan(ctx context.Context, pragma string) (IntegrityReport, error) {
	rep := IntegrityReport{IntegrityIssues: []string{}}
	rows, err := d.QueryContext(ctx, pragma)
	if err != nil {
		return rep, fmt.Errorf("integrity check: %w", err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return rep, fmt.Errorf("scan integrity check: %w", err)
		}
		if line != "ok" {
			rep.IntegrityIssues = append(rep.IntegrityIssues, line)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, fmt.Errorf("iterate integrity check: %w", err)
	}
	rows.Close()
	return rep, nil
}

func (d *DB) foreignKeyScan(ctx context.Context) (IntegrityReport, error) {
	rep := IntegrityReport{IntegrityIssues: []string{}}
	fk, err := d.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return rep, fmt.Errorf("foreign key check: %w", err)
	}
	for fk.Next() {
		var table string
		var rowid sql.NullInt64
		var parent sql.NullString
		var fkid int
		if err := fk.Scan(&table, &rowid, &parent, &fkid); err != nil {
			fk.Close()
			return rep, fmt.Errorf("scan foreign key check: %w", err)
		}
		rep.ForeignKeyIssues++
		rep.ForeignKeyDetails = append(rep.ForeignKeyDetails, fmt.Sprintf("table=%s rowid=%d parent=%s constraint=%d", table, rowid.Int64, parent.String, fkid))
	}
	if err := fk.Err(); err != nil {
		fk.Close()
		return rep, fmt.Errorf("iterate foreign key check: %w", err)
	}
	fk.Close()

	return rep, nil
}

const objectIDQueryChunk = 400

func (d *DB) KnownArtifactObjectIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	known := make(map[string]bool, len(ids))
	for start := 0; start < len(ids); start += objectIDQueryChunk {
		end := start + objectIDQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		q := `SELECT id FROM task_artifact_objects WHERE id IN (?` + strings.Repeat(`,?`, len(batch)-1) + `)`
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		rows, err := d.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("known artifact object ids: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan known artifact object id: %w", err)
			}
			known[id] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("iterate known artifact object ids: %w", err)
		}
	}
	return known, nil
}

func (d *DB) LiveManifestObjectIDs(ctx context.Context, now int64) ([]string, error) {
	if now == 0 {
		now = d.now()
	}
	rows, err := d.QueryContext(ctx, `SELECT o.id FROM task_artifact_objects o
	WHERE o.purged_at IS NULL AND EXISTS(SELECT 1 FROM task_artifact_manifests m
	  WHERE m.object_id=o.id AND m.expired_at IS NULL AND (m.expires_at=0 OR m.expires_at>?))
	ORDER BY o.id`, now)
	if err != nil {
		return nil, fmt.Errorf("live artifact object ids: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan live artifact object id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
