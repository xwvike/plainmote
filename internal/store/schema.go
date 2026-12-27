package store

import (
	"context"
	_ "embed"
	"fmt"
)

//go:embed schema.sql
var schema string

//go:embed d2.sql
var d2Schema string

func (d *Store) initializeSchema(ctx context.Context) error {
	if _, err := d.db.Exec(ctx, schema+"\n"+d2Schema); err != nil {
		return fmt.Errorf("initialize PostgreSQL schema: %w", err)
	}
	return nil
}
