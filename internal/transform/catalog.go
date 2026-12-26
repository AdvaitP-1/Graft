package transform

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// information_schema hides columns from readers with limited privileges.
const unsupportedObjects = `
SELECT EXISTS (
	SELECT FROM pg_namespace
	WHERE nspname NOT IN ('public','information_schema') AND nspname !~ '^pg_'
	UNION ALL SELECT FROM pg_class
	WHERE relnamespace = 'public'::regnamespace AND
	    (relkind NOT IN ('r','i','S') OR relrowsecurity OR relhassubclass OR relispartition OR relpersistence <> 'p')
	UNION ALL SELECT FROM pg_type WHERE typnamespace = 'public'::regnamespace
	    AND typtype <> 'c' AND typcategory <> 'A'
	UNION ALL SELECT FROM pg_proc WHERE pronamespace = 'public'::regnamespace
	UNION ALL SELECT FROM pg_trigger WHERE NOT tgisinternal
	UNION ALL SELECT FROM pg_extension WHERE extname <> 'plpgsql'
	UNION ALL SELECT FROM pg_largeobject_metadata
	UNION ALL SELECT FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class
	    WHERE c.relnamespace = 'public'::regnamespace
)`

type field struct{ table, column string }

func (p policy) fields() map[field]column {
	fields := make(map[field]column)
	for _, t := range p.Tables {
		for _, c := range t.Columns {
			fields[field{t.Name, c.Name}] = c
		}
	}
	return fields
}

type catalog struct {
	constraints map[constraint]bool
	sequences   []sequence
}

func (p policy) inspect(ctx context.Context, tx pgx.Tx) (catalog, error) {
	var unsupported bool
	if err := tx.QueryRow(ctx, unsupportedObjects).Scan(&unsupported); err != nil || unsupported {
		return catalog{}, errors.New("unsupported database objects")
	}
	fields := p.fields()
	if err := validateColumns(ctx, tx, fields); err != nil {
		return catalog{}, err
	}
	if err := validateForeignKeys(ctx, tx, fields); err != nil {
		return catalog{}, err
	}
	sequences, err := ownedSequences(ctx, tx, fields)
	if err != nil {
		return catalog{}, errors.New("unsupported sequence configuration")
	}
	keys, err := constraints(ctx, tx)
	if err != nil {
		return catalog{}, errors.New("cannot inspect constraints")
	}
	return catalog{constraints: keys, sequences: sequences}, nil
}

func validateColumns(ctx context.Context, tx pgx.Tx, fields map[field]column) error {
	rows, err := tx.Query(ctx, `
		SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), a.attgenerated <> ''
		FROM pg_class c
		LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'`)
	if err != nil {
		return errors.New("catalog unavailable")
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var f field
		var typ string
		var generated bool
		if err := rows.Scan(&f.table, &f.column, &typ, &generated); err != nil || generated || fields[f].Type != typ {
			return errors.New("unapproved field in database")
		}
		count++
	}
	if rows.Err() != nil || count != len(fields) {
		return errors.New("incomplete database schema")
	}
	return nil
}

// Inspect every key component, even on empty tables where a bad mapping
// would pass constraint checks during COPY.
func validateForeignKeys(ctx context.Context, tx pgx.Tx, fields map[field]column) error {
	rows, err := tx.Query(ctx, `
		SELECT child.relname, c.attname, parent.relname, p.attname
		FROM pg_constraint fk
		JOIN pg_class child ON child.oid = fk.conrelid
		JOIN pg_class parent ON parent.oid = fk.confrelid
		CROSS JOIN LATERAL unnest(fk.conkey, fk.confkey) AS pair(src, dst)
		JOIN pg_attribute c ON c.attrelid = child.oid AND c.attnum = pair.src
		JOIN pg_attribute p ON p.attrelid = parent.oid AND p.attnum = pair.dst
		WHERE fk.contype = 'f' AND child.relnamespace = 'public'::regnamespace`)
	if err != nil {
		return errors.New("cannot inspect foreign keys")
	}
	defer rows.Close()
	for rows.Next() {
		var child, parent field
		if err := rows.Scan(&child.table, &child.column, &parent.table, &parent.column); err != nil {
			return errors.New("cannot inspect foreign keys")
		}
		a, b := fields[child], fields[parent]
		if a.Action == "keep" && b.Action == "keep" {
			continue
		}
		if a.Action != "hmac" || b.Action != "hmac" || a.Type != b.Type || a.Domain != b.Domain {
			return errors.New("incompatible foreign key transformations")
		}
	}
	if rows.Err() != nil {
		return errors.New("incomplete foreign key inventory")
	}
	return nil
}

type constraint struct {
	table, definition string
}

func constraints(ctx context.Context, tx pgx.Tx) (map[constraint]bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.relname, pg_get_constraintdef(k.oid)
		FROM pg_constraint k JOIN pg_class c ON k.conrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND k.contype IN ('p','u','f','c')
		UNION ALL
		SELECT c.relname, format('NOT NULL %I', a.attname)
		FROM pg_attribute a JOIN pg_class c ON a.attrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'
		  AND a.attnum > 0 AND NOT a.attisdropped AND a.attnotnull`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[constraint]bool)
	for rows.Next() {
		var key constraint
		if err := rows.Scan(&key.table, &key.definition); err != nil {
			return nil, err
		}
		result[key] = true
	}
	return result, rows.Err()
}

func (target catalog) covers(source catalog) bool {
	for key := range source.constraints {
		if !target.constraints[key] {
			return false
		}
	}
	owned := make(map[field]string)
	for _, seq := range target.sequences {
		owned[seq.owner] = seq.identity
	}
	for _, seq := range source.sequences {
		if kind, ok := owned[seq.owner]; !ok || kind != seq.identity {
			return false
		}
	}
	return true
}
