package transform

import (
	"context"
	"crypto/rand"
	"errors"
	"hash"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Import streams one consistent source snapshot into a fresh, trusted database.
// Driver errors can contain credentials and row values, so return only stage errors.
func Import(ctx context.Context, source, destination *pgx.Conn, rules, schema []byte) error {
	p, err := parsePolicy(rules)
	if err != nil {
		return err
	}
	read, err := source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return errors.New("cannot open source snapshot")
	}
	defer read.Rollback(ctx)
	if _, err := read.Exec(ctx, "SET LOCAL search_path = pg_catalog; SET LOCAL row_security = off"); err != nil {
		return errors.New("cannot initialize source snapshot")
	}
	for _, t := range p.Tables {
		name := pgx.Identifier{"public", t.Name}.Sanitize()
		if _, err := read.Exec(ctx, "LOCK TABLE ONLY "+name+" IN ACCESS SHARE MODE"); err != nil {
			return errors.New("cannot lock approved table")
		}
	}
	if err := p.validateCatalog(ctx, read); err != nil {
		return err
	}

	write, err := destination.Begin(ctx)
	if err != nil {
		return errors.New("cannot start destination transaction")
	}
	defer write.Rollback(ctx)
	if err := (policy{}).validateCatalog(ctx, write); err != nil {
		return errors.New("destination must be empty")
	}
	if _, err := write.Exec(ctx, string(schema)); err != nil {
		return errors.New("cannot create destination schema")
	}
	if _, err := write.Exec(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
		return errors.New("cannot configure destination search path")
	}
	if err := p.validateCatalog(ctx, write); err != nil {
		return errors.New("destination does not match policy")
	}

	required, err := constraints(ctx, read)
	if err != nil {
		return errors.New("cannot inspect source constraints")
	}
	actual, err := constraints(ctx, write)
	if err != nil {
		return errors.New("cannot inspect destination constraints")
	}
	for key := range required {
		if !actual[key] {
			return errors.New("destination missing required constraint")
		}
	}
	var key [32]byte
	rand.Read(key[:])
	mac := newMAC(key[:])
	for _, t := range p.Tables {
		if err := t.copy(ctx, read, write, mac); err != nil {
			return errors.New("copy or constraint validation failed")
		}
	}
	if err := read.Commit(ctx); err != nil {
		return errors.New("source snapshot did not complete")
	}
	if _, err := write.Exec(ctx, `
		SET CONSTRAINTS ALL IMMEDIATE;
		CREATE TABLE public.graft_marker (id integer PRIMARY KEY);
		INSERT INTO public.graft_marker VALUES (1);
		ANALYZE`); err != nil {
		return errors.New("cannot finalize destination")
	}
	var valid bool
	if err := write.QueryRow(ctx, "SELECT array_agg(id) = ARRAY[1] FROM public.graft_marker").Scan(&valid); err != nil || !valid {
		return errors.New("invalid destination marker")
	}
	if err := write.Commit(ctx); err != nil {
		return errors.New("destination commit failed")
	}
	return nil
}

func (t table) copy(ctx context.Context, read, write pgx.Tx, mac hash.Hash) error {
	tableName := pgx.Identifier{"public", t.Name}
	names := make([]string, len(t.Columns))
	quoted := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		names[i] = c.Name
		quoted[i] = pgx.Identifier{c.Name}.Sanitize()
	}
	query := "SELECT " + strings.Join(quoted, ", ") + " FROM ONLY " + tableName.Sanitize()
	rows, err := read.Query(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	source := pgx.CopyFromFunc(func() ([]any, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		row, err := rows.Values()
		if err != nil {
			return nil, err
		}
		if err := t.mask(row, mac); err != nil {
			return nil, err
		}
		return row, nil
	})
	written, err := write.CopyFrom(ctx, tableName, names, source)
	if err != nil {
		return err
	}
	if written != rows.CommandTag().RowsAffected() {
		return errors.New("incomplete copy")
	}
	return nil
}
