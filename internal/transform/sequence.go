package transform

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type sequence struct {
	owner    field
	identity string
	name     string
	start    int64
}

func ownedSequences(ctx context.Context, tx pgx.Tx, fields map[field]column) ([]sequence, error) {
	rows, err := tx.Query(ctx, `
		SELECT t.relname, a.attname, a.attidentity::text, s.oid::regclass::text, q.seqstart,
		    q.seqincrement = 1 AND NOT q.seqcycle AND (
		        (d.deptype = 'i' AND a.attidentity <> '') OR
		        (d.deptype = 'a' AND pg_get_expr(def.adbin, def.adrelid) =
		            format('nextval(%L::regclass)', s.oid::regclass::text))
		    )
		FROM pg_class s
		JOIN pg_sequence q ON q.seqrelid = s.oid
		LEFT JOIN pg_depend d ON d.objid = s.oid AND d.classid = 'pg_class'::regclass
		    AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a','i')
		LEFT JOIN pg_class t ON t.oid = d.refobjid AND t.relnamespace = s.relnamespace
		    AND t.relkind = 'r'
		LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
		LEFT JOIN pg_attrdef def ON def.adrelid = t.oid AND def.adnum = a.attnum
		WHERE s.relnamespace = 'public'::regnamespace AND s.relkind = 'S'`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (sequence, error) {
		var seq sequence
		f := &seq.owner
		var supported bool
		err := row.Scan(&f.table, &f.column, &seq.identity, &seq.name, &seq.start, &supported)
		if err != nil {
			return sequence{}, err
		}
		rule := fields[*f]
		if !supported || rule.Action != "keep" || rule.Type == "boolean" {
			return sequence{}, errors.New("expected a retained integer key")
		}
		return seq, nil
	})
}

// Source counters include concurrent allocations and deleted rows. Rebuild
// destination counters from imported IDs instead of reading source sequence state.
func (seq sequence) reset(ctx context.Context, tx pgx.Tx) error {
	table := pgx.Identifier{"public", seq.owner.table}.Sanitize()
	column := pgx.Identifier{seq.owner.column}.Sanitize()
	_, err := tx.Exec(ctx, `
		SELECT setval($1::text::regclass, GREATEST($2::bigint, last_id), COALESCE(last_id >= $2, false))
		FROM (SELECT max(`+column+`) AS last_id FROM `+table+`) AS imported`, seq.name, seq.start)
	return err
}
