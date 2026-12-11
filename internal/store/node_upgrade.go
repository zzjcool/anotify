package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/protocol"
)

func (d *DB) MarkAgentUpgradeSent(ctx context.Context, nodeID, targetVersion string, at int64) error {
	_, err := d.mutateAgentUpgrade(ctx, nodeID, func(up *AgentUpgrade, version string) bool {
		*up = AgentUpgrade{
			Status:        AgentUpgradeSent,
			FromVersion:   version,
			TargetVersion: targetVersion,
			StartedAt:     at,
			At:            at,
		}
		return true
	})
	if err != nil {
		return fmt.Errorf("mark agent upgrade sent: %w", err)
	}
	return nil
}

func (d *DB) RecordAgentUpgradeReplaced(ctx context.Context, nodeID string, at int64) (bool, error) {
	return d.mutateAgentUpgrade(ctx, nodeID, func(up *AgentUpgrade, _ string) bool {
		if up.Status != AgentUpgradeSent {
			return false
		}
		up.At = at
		appendUpgradePhase(up, protocol.UpgradePhaseReplaced, at)
		return true
	})
}

func (d *DB) FailAgentUpgrade(ctx context.Context, nodeID, errCode string, at int64) error {
	return d.FailAgentUpgradeReason(ctx, nodeID, errCode, "", at)
}

func (d *DB) mutateAgentUpgrade(ctx context.Context, nodeID string, mutate func(*AgentUpgrade, string) bool) (bool, error) {
	var retv0 bool
	if err := d.writeTx(ctx, "agent upgrade", func(ex txExec) error {
		var err error
		var raw, version string
		err = ex.queryRowContext(ctx,
			`SELECT agent_upgrade, agent_version FROM nodes WHERE id = ?`, nodeID).Scan(&raw, &version)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("agent upgrade read: %w", err)
		}
		var up AgentUpgrade
		if raw != "" && raw != "{}" {
			if derr := json.Unmarshal([]byte(raw), &up); derr != nil {
				return fmt.Errorf("agent upgrade read: 解 %s 上的 agent_upgrade: %w", nodeID, derr)
			}
		}
		if !mutate(&up, version) {
			retv0 = false
			return nil
		}
		out, err := json.Marshal(up)
		if err != nil {
			return fmt.Errorf("encode agent upgrade: %w", err)
		}
		if _, err := ex.execContext(ctx,
			`UPDATE nodes SET agent_upgrade = ?, resource_version = resource_version + 1
		  WHERE id = ?`, string(out), nodeID); err != nil {
			return fmt.Errorf("agent upgrade write: %w", err)
		}
		retv0 = true
		return nil
	}); err != nil {
		return false, err
	}
	return retv0, nil
}

func appendUpgradePhase(up *AgentUpgrade, phase string, at int64) bool {
	if !protocol.ValidUpgradePhase(phase) || phase == "" {
		return false
	}
	rank := protocol.UpgradePhaseRank(phase)
	if last := protocol.UpgradePhaseRank(up.Phase); last >= 0 && rank <= last {
		return false
	}
	if up.Phases == nil {
		up.Phases = []AgentUpgradePhase{}
	}
	up.Phases = append(up.Phases, AgentUpgradePhase{Phase: phase, At: at})
	up.Phase = phase
	return true
}

func (d *DB) RecordAgentUpgradePhase(ctx context.Context, nodeID, phase, targetVersion, fromVersion string, at int64) (bool, error) {
	if !protocol.ValidUpgradePhase(phase) || phase == "" || phase == protocol.UpgradePhaseReconnected {
		return false, fmt.Errorf("record agent upgrade phase: invalid phase %q", phase)
	}
	return d.mutateAgentUpgrade(ctx, nodeID, func(up *AgentUpgrade, version string) bool {
		if up.Status != AgentUpgradeSent {
			return false
		}
		up.At = at
		if up.StartedAt == 0 {
			up.StartedAt = at
		}
		if up.FromVersion == "" {
			up.FromVersion = fromVersion
		}
		if up.TargetVersion == "" {
			up.TargetVersion = targetVersion
		}
		return appendUpgradePhase(up, phase, at)
	})
}

func (d *DB) RecordAgentUpgradeReconnected(ctx context.Context, nodeID, version string, newSession bool, at int64) (bool, error) {
	if strings.TrimSpace(version) == "" {
		return false, nil
	}
	return d.mutateAgentUpgrade(ctx, nodeID, func(up *AgentUpgrade, _ string) bool {
		if up.Status != AgentUpgradeSent && up.Status != AgentUpgradeStuck {
			return false
		}
		sameVersionTarget := up.FromVersion != "" && up.TargetVersion == up.FromVersion
		if sameVersionTarget && (!newSession ||
			protocol.UpgradePhaseRank(up.Phase) < protocol.UpgradePhaseRank(protocol.UpgradePhaseReplaced)) {
			return false
		}
		confirmed := up.TargetVersion != "" && up.TargetVersion == version
		if !confirmed && up.FromVersion != "" && up.FromVersion != version {
			confirmed = true
		}
		if !confirmed {
			return false
		}
		up.Status = AgentUpgradeOK
		up.At = at
		up.Error = ""
		up.Message = ""
		if up.StartedAt == 0 {
			up.StartedAt = at
		}
		appendUpgradePhase(up, protocol.UpgradePhaseReconnected, at)
		return true
	})
}

func (d *DB) FailAgentUpgradeReason(ctx context.Context, nodeID, errCode, message string, at int64) error {
	_, err := d.FailAgentUpgradePhase(ctx, nodeID, "", errCode, message, at)
	return err
}

func (d *DB) FailAgentUpgradePhase(ctx context.Context, nodeID, phase, errCode, message string, at int64) (bool, error) {
	return d.mutateAgentUpgrade(ctx, nodeID, func(up *AgentUpgrade, _ string) bool {
		if up.Status != AgentUpgradeSent {
			return false
		}
		up.Status = AgentUpgradeFailed
		up.Error = errCode
		up.Message = message
		up.At = at
		if up.StartedAt == 0 {
			up.StartedAt = at
		}
		if protocol.UpgradePhaseRank(phase) > protocol.UpgradePhaseRank(up.Phase) {
			up.Phase = phase
		}
		return true
	})
}

func (d *DB) MarkAgentUpgradeStuck(ctx context.Context, nodeID string, at int64) (bool, error) {
	return d.mutateAgentUpgrade(ctx, nodeID, func(up *AgentUpgrade, version string) bool {
		if up.Status != AgentUpgradeSent {
			return false
		}
		rank := protocol.UpgradePhaseRank(up.Phase)
		if rank < protocol.UpgradePhaseRank(protocol.UpgradePhaseReplaced) {
			return false
		}
		if up.FromVersion != version && up.TargetVersion != "" && version == up.TargetVersion {
			return false
		}
		if up.FromVersion != "" && version != up.FromVersion {
			return false
		}
		up.Status = AgentUpgradeStuck
		up.Error = protocol.UpgradeErrRestartStuck
		up.Message = ""
		up.At = at
		return true
	})
}

func (d *DB) SweepStuckAgentUpgrades(ctx context.Context, now int64, grace time.Duration) ([]string, error) {
	if grace <= 0 {
		return []string{}, nil
	}
	rows, err := d.QueryContext(ctx,
		`SELECT id, agent_version, agent_upgrade FROM nodes
		  WHERE agent_upgrade LIKE '%"status":"sent"%'`)
	if err != nil {
		return nil, fmt.Errorf("sweep stuck upgrades: %w", err)
	}
	type candidate struct {
		id      string
		version string
		raw     string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.version, &c.raw); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("sweep stuck upgrades: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("sweep stuck upgrades: %w", err)
	}
	_ = rows.Close()

	deadline := now - protocol.Seconds(grace)
	stuck := []string{}
	for _, c := range candidates {
		var up AgentUpgrade
		if c.raw == "" || c.raw == "{}" {
			continue
		}
		if err := json.Unmarshal([]byte(c.raw), &up); err != nil {
			continue
		}
		if up.Status != AgentUpgradeSent || up.At > deadline || up.At == 0 {
			continue
		}
		if protocol.UpgradePhaseRank(up.Phase) < protocol.UpgradePhaseRank(protocol.UpgradePhaseReplaced) {
			continue
		}
		if up.FromVersion != c.version && up.TargetVersion != "" && c.version == up.TargetVersion {
			continue
		}
		if up.FromVersion != "" && c.version != up.FromVersion {
			continue
		}
		marked, err := d.MarkAgentUpgradeStuck(ctx, c.id, now)
		if err != nil {
			return stuck, err
		}
		if marked {
			stuck = append(stuck, c.id)
		}
	}
	return stuck, nil
}
