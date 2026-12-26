package transform

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Only plain public tables and their indexes are supported. Never discover
// columns through information_schema, which omits fields a reader cannot see.
const unsupportedObjects = `
SELECT EXISTS (
	SELECT FROM pg_namespace
	WHERE nspname NOT IN ('public','information_schema') AND nspname !~ '^pg_'
	UNION ALL SELECT FROM pg_class
	WHERE relnamespace = 'public'::regnamespace AND
	    (relkind NOT IN ('r','i') OR relrowsecurity OR relhassubclass OR relispartition OR relpersistence <> 'p')
	UNION ALL SELECT FROM pg_type WHERE typnamespace = 'public'::regnamespace
	    AND typtype <> 'c' AND typcategory <> 'A'
	UNION ALL SELECT FROM pg_proc WHERE pronamespace = 'public'::regnamespace
	UNION ALL SELECT FROM pg_trigger WHERE NOT tgisinternal
	UNION ALL SELECT FROM pg_extension WHERE extname <> 'plpgsql'
	UNION ALL SELECT FROM pg_largeobject_metadata
	UNION ALL SELECT FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class
	    WHERE c.relnamespace = 'public'::regnamespace
)`

const columns = `
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attgenerated <> ''
FROM pg_class c
LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'`

func (p policy) validateCatalog(ctx context.Context, tx pgx.Tx) error {
	var unsupported bool
	if err := tx.QueryRow(ctx, unsupportedObjects).Scan(&unsupported); err != nil || unsupported {
		return errors.New("unsupported database objects")
	}

	type field struct{ table, column string }
	expected := make(map[field]string)
	for _, t := range p.Tables {
		for _, c := range t.Columns {
			expected[field{t.Name, c.Name}] = c.Type
		}
	}
	rows, err := tx.Query(ctx, columns)
	if err != nil {
		return errors.New("catalog unavailable")
	}
	defer rows.Close()
	for rows.Next() {
		var f field
		var typ string
		var generated bool
		if err := rows.Scan(&f.table, &f.column, &typ, &generated); err != nil || generated || expected[f] != typ {
			return errors.New("unapproved field in database")
		}
		delete(expected, f)
	}
	if rows.Err() != nil || len(expected) > 0 {
		return errors.New("incomplete database schema")
	}
	return nil
}

type constraint struct {
	Table      string
	Definition string
}

func constraints(ctx context.Context, tx pgx.Tx) (map[constraint]bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.relname, pg_get_constraintdef(k.oid)
		FROM pg_constraint k JOIN pg_class c ON k.conrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND k.contype IN ('p','u','f')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[constraint]bool)
	for rows.Next() {
		var key constraint
		if err := rows.Scan(&key.Table, &key.Definition); err != nil {
			return nil, err
		}
		result[key] = true
	}
	return result, rows.Err()
}
