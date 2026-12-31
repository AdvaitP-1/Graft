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
	original, err := p.prepareSource(ctx, read)
	if err != nil {
		return err
	}

	write, err := destination.Begin(ctx)
	if err != nil {
		return errors.New("cannot start destination transaction")
	}
	defer write.Rollback(ctx)
	target, err := p.prepareDestination(ctx, write, schema, original)
	if err != nil {
		return err
	}

	var key [32]byte
	rand.Read(key[:])
	mac := newMAC(key[:])
	for _, t := range p.Tables {
		if err := t.copy(ctx, read, write, mac); err != nil {
			return errors.New("copy or constraint validation failed")
		}
	}
	for _, seq := range target.sequences {
		if err := seq.reset(ctx, write); err != nil {
			return errors.New("cannot reset destination sequences")
		}
	}
	if err := read.Commit(ctx); err != nil {
		return errors.New("source snapshot did not complete")
	}
	return finalizeDestination(ctx, write)
}

func (p policy) prepareSource(ctx context.Context, read pgx.Tx) (catalog, error) {
	if _, err := read.Exec(ctx, "SET LOCAL search_path = pg_catalog; SET LOCAL row_security = off"); err != nil {
		return catalog{}, errors.New("cannot initialize source snapshot")
	}
	for _, t := range p.Tables {
		name := pgx.Identifier{"public", t.Name}.Sanitize()
		if _, err := read.Exec(ctx, "LOCK TABLE ONLY "+name+" IN ACCESS SHARE MODE"); err != nil {
			return catalog{}, errors.New("cannot lock approved table")
		}
	}
	return p.inspect(ctx, read)
}

func (p policy) prepareDestination(ctx context.Context, write pgx.Tx, schema []byte, original catalog) (catalog, error) {
	if _, err := (policy{}).inspect(ctx, write); err != nil {
		return catalog{}, errors.New("destination must be empty")
	}
	if _, err := write.Exec(ctx, string(schema)); err != nil {
		return catalog{}, errors.New("cannot create destination schema")
	}
	if _, err := write.Exec(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
		return catalog{}, errors.New("cannot configure destination search path")
	}
	target, err := p.inspect(ctx, write)
	if err != nil {
		return catalog{}, errors.New("destination does not match policy")
	}
	if !target.covers(original) {
		return catalog{}, errors.New("destination missing required constraint or sequence")
	}
	return target, nil
}

func finalizeDestination(ctx context.Context, write pgx.Tx) error {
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
		id := pgx.Identifier{c.Name}.Sanitize()
		switch c.Action {
		case "constant":
			// Cast against the exact approved destination type before reading rows.
			var value string
			if err := write.QueryRow(ctx, "SELECT ($1::text::"+c.Type+")::text", *c.Value).Scan(&value); err != nil {
				return err
			}
			t.Columns[i].Value = &value
			quoted[i] = "CASE WHEN " + id + " IS NOT NULL THEN true END"
		case "nullify":
			quoted[i] = "NULL::boolean"
		default:
			quoted[i] = id
		}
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
