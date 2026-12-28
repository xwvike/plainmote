package store

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/jackc/pgx/v5"
)

//go:embed schema.sql
var schema string

//go:embed d2.sql
var d2Schema string

const activateD2 = "INSERT INTO d2_activation(active) VALUES(true) ON CONFLICT DO NOTHING"

func (d *Store) initializeSchema(ctx context.Context) error {
	var active bool
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, schema+"\n"+d2Schema); err != nil {
			return err
		}
		if err := upgradeFlatD2(ctx, tx); err != nil {
			return err
		}
		if d.d2 {
			if _, err := tx.Exec(ctx, activateD2); err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM d2_activation)").Scan(&active)
	})
	if err != nil {
		return fmt.Errorf("initialize PostgreSQL schema: %w", err)
	}
	d.d2 = active
	return nil
}
