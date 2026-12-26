# PostgreSQL masking policy

Supply a reviewed JSON policy and a separate SQL schema for an empty destination.
The schema runs with destination administrator privileges. Keep both inputs under
operator control. Never build either input from a pull request.

List every table and column in `public` exactly once. Put parent tables first so
immediate foreign keys can be checked during import. Names are case sensitive.
Use the type returned by PostgreSQL's `format_type(atttypid, atttypmod)` on
`pg_attribute` for each column. For example, use `integer` for a `serial` and
`timestamp with time zone` for a `timestamptz`.

| Action | Approved types | Effect on non-null values |
| --- | --- | --- |
| `keep` | `smallint`, `integer`, `bigint`, `boolean` | Retain the original value. Review each field for identifying information. |
| `hmac` | `text`, `uuid` | Replace each value with a keyed pseudonym, encoded as 64 lowercase hexadecimal characters or a UUIDv8. Requires a `domain`. |
| `constant` | All supported types | Replace the entire value with the supplied `value`, a JSON string in PostgreSQL input syntax. |
| `nullify` | All supported types | Replace the entire value with SQL NULL. |

All actions preserve SQL NULL. The importer also accepts `numeric` with or without
precision and scale, `date`, timestamps with and without time zones including
fractional precision, `jsonb`, and arrays of supported types. Use one `[]` suffix
for arrays. These types require `constant` or `nullify`. The source query reads
only nullness for replacements and no column value for nullification. A JSON
`null` is a non-null SQL value and gets replaced. Use ISO dates and an explicit
UTC offset for timestamps with a time zone. PostgreSQL validates constants even
for empty tables and applies the declared precision and scale.

## Example

For a customer table with a generated bigint key, a public identifier, contact
data and a balance, a policy could look like this.

```json
{
  "tables": [
    {
      "name": "customer",
      "columns": [
        {"name": "id", "type": "bigint", "action": "keep"},
        {"name": "external_id", "type": "uuid", "action": "hmac", "domain": "customer"},
        {"name": "email", "type": "text", "action": "hmac", "domain": "email"},
        {"name": "details", "type": "jsonb", "action": "constant", "value": "{}"},
        {"name": "tags", "type": "text[]", "action": "constant", "value": "{}"},
        {"name": "balance", "type": "numeric(12,2)", "action": "constant", "value": "0.00"},
        {"name": "born", "type": "date", "action": "nullify"}
      ]
    }
  ]
}
```

## Relationships and sequences

Use the same action on each pair of foreign key columns, including each
component of a composite key. Both sides must use `keep`, or both must use
`hmac` with the same type and domain. The importer checks this even on empty
tables. Use matching domains for application joins too. A domain is 1 to 63
ASCII letters, digits, underscores or hyphens. HMAC-SHA256 uses a fresh random
key for each import. Equal inputs in the same domain and type remain linkable
within a refresh. Frequency patterns, nulls and retained keys can identify
people. Have a data owner review the resulting dataset.

Recreate primary keys, unique constraints, foreign keys, check constraints and
non-null requirements in the destination. Imports abort on missing constraints,
collisions or invalid rows. For serial and identity columns, retain the integer
key and recreate its owned sequence with unit increment and no cycling. The
next value is at least the configured start and greater than the maximum imported
key. Deleted IDs and unused allocations from the source may be reused.

Only plain persistent tables in `public` are supported. The importer rejects
standalone sequences, generated expressions, row-level security, views,
partitions, user triggers, large objects and unapproved fields. Reserve
`graft_marker` for the importer. Review all other schema semantics independently,
including defaults, collations and indexes. Run `make test-postgres` with
`initdb` and `pg_ctl` on your path to exercise the
[typed import fixture](../internal/transform/import_test.go).
