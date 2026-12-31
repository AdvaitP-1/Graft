package transform

import (
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const sample = `{"tables":[{"name":"table \"α","columns":[
	{"name":"id","type":"integer","action":"keep"},
	{"name":"a","type":"text","action":"hmac","domain":"email"},
	{"name":"b","type":"text","action":"hmac","domain":"email"},
	{"name":"c","type":"text","action":"hmac","domain":"username"},
	{"name":"d","type":"text","action":"constant","value":"hidden"},
	{"name":"e","type":"text","action":"nullify"}
]}]}`

func TestMask(t *testing.T) {
	p, err := parsePolicy([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	table := p.Tables[0]
	transform := func(key, value string) []any {
		t.Helper()
		row := []any{int32(10), value, value, value, value, value}
		if err := table.mask(row, newMAC([]byte(key))); err != nil {
			t.Fatal(err)
		}
		if row[0] != int32(10) || row[4] != "hidden" || row[5] != nil {
			t.Fatal("incorrect keep, constant or nullification")
		}
		digest, err := hex.DecodeString(row[1].(string))
		if err != nil || len(digest) != 32 || row[1] != row[2] || row[1] == row[3] {
			t.Fatal("incorrect domain mapping")
		}
		return row
	}
	for _, value := range []string{"", "敏感📧", "alpha\nbeta", strings.Repeat("a", 10000)} {
		first := transform("key1", value)
		if first[1] != transform("key1", value)[1] || first[1] == transform("key2", value)[1] ||
			first[1] == transform("key1", value+"x")[1] {
			t.Fatal("incorrect refresh or value mapping")
		}
	}
	nulls := make([]any, len(table.Columns))
	if err := table.mask(nulls, newMAC(nil)); err != nil || !reflect.DeepEqual(nulls, make([]any, len(nulls))) {
		t.Fatal("SQL nulls must be preserved")
	}
	for _, invalid := range [][]any{{}, {"text", nil, nil, nil, nil, nil}, {nil, 7, nil, nil, nil, nil}} {
		if err := table.mask(invalid, newMAC(nil)); err == nil {
			t.Fatal("accepted malformed row")
		}
	}
}

func TestRejectInvalidRules(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{`"tables"`, `"Tables"`},
		{`"tables"`, `"tables": [], "tables"`},
		{`"tables"`, `"unknown":true, "tables"`},
		{`"name":"id"`, `"name":"id","name":"a"`},
		{`"name":"id"`, `"name":"a"`},
		{`table \"α`, `graft_marker`},
		{`table \"α`, `bad\u0000name`},
		{`table \"α`, strings.Repeat("é", 32)},
		{`"integer"`, `"text"`},
		{`"integer"`, `"json"`},
		{`"keep"`, `"KEEP"`},
		{`"keep"`, `"keep","value":""`},
		{`"integer"`, `"integer[]"`},
		{`"value":"hidden"`, `"value":"bad\u0000constant"`},
		{`"constant"`, `"constant","domain":"extra"`},
		{`"nullify"`, `"nullify","domain":"extra"`},
		{`"keep"`, `"keep","domain":"a"`},
		{`"email"`, `""`},
		{`"email"`, `"a\u0000b"`},
		{`"email"`, `"email","value":"x"`},
		{`,"value":"hidden"`, ``},
		{`"nullify"`, `"nullify","value":"foo"`},
	} {
		bad := strings.Replace(sample, tc.from, tc.to, 1)
		if _, err := parsePolicy([]byte(bad)); err == nil {
			t.Errorf("accepted replacement of %q with %q", tc.from, tc.to)
		}
	}
}

func FuzzPolicy(f *testing.F) {
	f.Add([]byte(sample))
	f.Add([]byte(`{"tables":[]}`))
	f.Add([]byte(`{"tables":[{"name":"a","columns":null}]}`))
	f.Fuzz(func(t *testing.T, input []byte) {
		p, err := parsePolicy(input)
		if err != nil {
			return
		}
		encoded, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := parsePolicy(encoded)
		if err != nil || !reflect.DeepEqual(p, decoded) {
			t.Fatal("unstable policy after round trip")
		}
	})
}

func TestUUIDMapping(t *testing.T) {
	id := [16]byte{1, 2, 3}
	transform := func(key, domain string) [16]byte {
		t.Helper()
		c := column{Type: "uuid", Action: "hmac", Domain: domain}
		result, err := c.pseudonym(newMAC([]byte(key)), id)
		if err != nil {
			t.Fatal(err)
		}
		return result.([16]byte)
	}
	masked := transform("key", "owner")
	if masked == id || masked[6]>>4 != 8 || masked[8]>>6 != 2 {
		t.Fatal("expected a pseudonymous UUIDv8")
	}
	if masked != transform("key", "owner") || masked == transform("fresh", "owner") || masked == transform("key", "customer") {
		t.Fatal("incorrect refresh or domain mapping")
	}
}

func TestTypedRules(t *testing.T) {
	value := "{}"
	for _, typ := range []string{"jsonb", "text[]", "integer[]", "uuid[]", "jsonb[]", "numeric(8,2)[]", "date", "timestamp with time zone"} {
		if (column{Type: typ, Action: "keep"}).valid() || (column{Type: typ, Action: "hmac", Domain: "x"}).valid() {
			t.Errorf("allowed retention or hashing of %q", typ)
		}
		if !(column{Type: typ, Action: "nullify"}).valid() || !(column{Type: typ, Action: "constant", Value: &value}).valid() {
			t.Errorf("rejected replacement rule for %q", typ)
		}
	}
	for _, typ := range []string{"json", "text[][]", "decimal", "timestamp(7) with time zone", "numeric(2,2))", "text); SELECT 1 --", "pg_catalog.text"} {
		if (column{Type: typ, Action: "constant", Value: &value}).valid() {
			t.Errorf("accepted unsupported type %q", typ)
		}
	}
}
