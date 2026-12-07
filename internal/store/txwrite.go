package store

import (
	"context"
	"database/sql"
	"fmt"
)

type txExec struct {
	tx   *sql.Tx
	op   string
	done *bool
}

func (t txExec) commit() error {
	if t.done != nil && *t.done {
		return nil
	}
	if err := t.tx.Commit(); err != nil {
		return fmt.Errorf("%s: commit: %w", t.op, err)
	}
	if t.done != nil {
		*t.done = true
	}
	return nil
}

func (t txExec) rollback() error {
	if t.done != nil && *t.done {
		return nil
	}
	if err := t.tx.Rollback(); err != nil {
		return fmt.Errorf("%s: rollback: %w", t.op, err)
	}
	if t.done != nil {
		*t.done = true
	}
	return nil
}

func (d *DB) writeTx(ctx context.Context, op string, fn func(ex txExec) error) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: begin: %w", op, err)
	}
	done := false
	ex := txExec{tx: tx, op: op, done: &done}
	defer func() { _ = tx.Rollback() }()
	if err := fn(ex); err != nil {
		return err
	}
	return ex.commit()
}
