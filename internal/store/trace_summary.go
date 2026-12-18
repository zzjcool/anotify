package store

import (
	"context"
	"fmt"
)

const (
	traceSummaryChunk     = 200
	traceSummaryMaxParams = 900
)

type TraceSummary struct {
	Tasks       int
	Failed      int
	RouteEvents []*Event
}

func (d *DB) SummarizeTraces(ctx context.Context, namespaceID string, traceIDs []string) (map[string]TraceSummary, error) {
	byNamespace, err := d.SummarizeTracesInNamespaces(ctx, []string{namespaceID}, traceIDs)
	if err != nil {
		return nil, err
	}
	sums := byNamespace[namespaceID]
	if sums == nil {
		sums = map[string]TraceSummary{}
	}
	return sums, nil
}

func (d *DB) SummarizeTracesInNamespaces(ctx context.Context, namespaceIDs, traceIDs []string) (map[string]map[string]TraceSummary, error) {
	if err := requireNamespaces(namespaceIDs); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]TraceSummary, len(namespaceIDs))
	ids := uniqueTraceIDs(traceIDs)
	if len(namespaceIDs) == 0 || len(ids) == 0 {
		return out, nil
	}
	size := traceSummaryMaxParams - len(namespaceIDs)
	if size > traceSummaryChunk {
		size = traceSummaryChunk
	}
	if size < 1 {
		size = 1
	}
	for start := 0; start < len(ids); start += size {
		end := start + size
		if end > len(ids) {
			end = len(ids)
		}
		if err := d.summarizeTraceChunk(ctx, namespaceIDs, ids[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (d *DB) summarizeTraceChunk(ctx context.Context, namespaceIDs, ids []string, out map[string]map[string]TraceSummary) error {
	idPlaceholders := placeholdersFor(len(ids))
	nsPlaceholders := placeholdersFor(len(namespaceIDs))
	nsArgs := anyArgs(namespaceIDs)

	args := append(append([]any{}, nsArgs...), anyArgs(ids)...)
	rows, err := d.cachedQueryContext(ctx,
		`SELECT namespace_id, trace_id, COUNT(*), COUNT(CASE WHEN phase = 'failed' THEN 1 END) FROM tasks
		  WHERE namespace_id IN (`+nsPlaceholders+`) AND trace_id IN (`+idPlaceholders+`)
		  GROUP BY namespace_id, trace_id`, args...)
	if err != nil {
		return fmt.Errorf("summarize traces: count tasks: %w", err)
	}
	for rows.Next() {
		var nsID, id string
		var n, failed int
		if err := rows.Scan(&nsID, &id, &n, &failed); err != nil {
			rows.Close()
			return fmt.Errorf("summarize traces: scan task count: %w", err)
		}
		perNS := out[nsID]
		if perNS == nil {
			perNS = make(map[string]TraceSummary)
			out[nsID] = perNS
		}
		sum := perNS[id]
		sum.Tasks = n
		sum.Failed = failed
		perNS[id] = sum
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("summarize traces: count tasks: %w", err)
	}
	rows.Close()

	pruneArgs := append(append([]any{}, nsArgs...), EventPruneSource)
	pruneArgs = append(pruneArgs, anyArgs(ids)...)
	prRows, err := d.cachedQueryContext(ctx,
		`SELECT `+eventColumns+` FROM events
		  WHERE namespace_id IN (`+nsPlaceholders+`) AND source = ? AND trace_id IN (`+idPlaceholders+`)
		  ORDER BY created_at, id`, pruneArgs...)
	if err != nil {
		return fmt.Errorf("summarize traces: list route events: %w", err)
	}
	defer prRows.Close()
	for prRows.Next() {
		e, err := scanEventRow(prRows)
		if err != nil {
			return err
		}
		perNS := out[e.NamespaceID]
		if perNS == nil {
			perNS = make(map[string]TraceSummary)
			out[e.NamespaceID] = perNS
		}
		sum := perNS[e.TraceID]
		sum.RouteEvents = append(sum.RouteEvents, e)
		perNS[e.TraceID] = sum
	}
	if err := prRows.Err(); err != nil {
		return fmt.Errorf("summarize traces: list route events: %w", err)
	}
	return nil
}

func uniqueTraceIDs(traceIDs []string) []string {
	seen := make(map[string]struct{}, len(traceIDs))
	out := make([]string, 0, len(traceIDs))
	for _, id := range traceIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
