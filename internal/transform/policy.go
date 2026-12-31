package transform

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"regexp"
	"strings"
	"unicode/utf8"

	"sigs.k8s.io/json"
)

type policy struct {
	Tables []table `json:"tables"`
}

type table struct {
	Name    string   `json:"name"`
	Columns []column `json:"columns"`
}

type column struct {
	Name   string  `json:"name"`
	Type   string  `json:"type"`
	Action string  `json:"action"`
	Domain string  `json:"domain,omitempty"`
	Value  *string `json:"value,omitempty"`
}

// Type names must match PostgreSQL format_type exactly, including modifiers.
var supportedType = regexp.MustCompile(`^(smallint|integer|bigint|boolean|text|uuid|jsonb|date|numeric(\([0-9]{1,4},-?[0-9]{1,4}\))?|timestamp(\([0-6]\))? (with|without) time zone)(\[\])?$`)

var domainName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,63}$`)

func parsePolicy(data []byte) (policy, error) {
	var p policy
	strict, err := json.UnmarshalStrict(data, &p)
	if err != nil || len(strict) > 0 || !utf8.Valid(data) || len(p.Tables) == 0 {
		return policy{}, errors.New("invalid policy document")
	}
	tables := make(map[string]bool)
	for _, t := range p.Tables {
		if !identifier(t.Name) || t.Name == "graft_marker" || tables[t.Name] || len(t.Columns) == 0 {
			return policy{}, errors.New("invalid policy table")
		}
		tables[t.Name] = true
		if !t.validColumns() {
			return policy{}, errors.New("invalid column rule")
		}
	}
	return p, nil
}

func (t table) validColumns() bool {
	seen := make(map[string]bool, len(t.Columns))
	for _, c := range t.Columns {
		if !identifier(c.Name) || seen[c.Name] || !c.valid() {
			return false
		}
		seen[c.Name] = true
	}
	return true
}

func identifier(s string) bool {
	return s != "" && len(s) <= 63 && !strings.ContainsRune(s, 0)
}

func (c column) valid() bool {
	if !supportedType.MatchString(c.Type) {
		return false
	}
	switch c.Action {
	case "keep":
		return c.keepable() && c.Value == nil && c.Domain == ""
	case "nullify":
		return c.Value == nil && c.Domain == ""
	case "constant":
		return c.Domain == "" && c.Value != nil && !strings.ContainsRune(*c.Value, 0)
	case "hmac":
		return c.validPseudonym()
	default:
		return false
	}
}

func (c column) keepable() bool {
	switch c.Type {
	case "smallint", "integer", "bigint", "boolean":
		return true
	default:
		return false
	}
}

func (c column) validPseudonym() bool {
	return c.Value == nil && (c.Type == "text" || c.Type == "uuid") && domainName.MatchString(c.Domain)
}

func (t table) mask(row []any, mac hash.Hash) error {
	if len(row) != len(t.Columns) {
		return errors.New("unexpected row width")
	}
	for i, c := range t.Columns {
		if row[i] == nil {
			continue
		}
		switch c.Action {
		case "keep":
			if !c.matches(row[i]) {
				return errors.New("unexpected scalar type")
			}
		case "hmac":
			value, err := c.pseudonym(mac, row[i])
			if err != nil {
				return err
			}
			row[i] = value
		case "nullify":
			row[i] = nil
		case "constant":
			row[i] = *c.Value
		default:
			return errors.New("unsupported transformation")
		}
	}
	return nil
}

func (c column) matches(value any) bool {
	switch value.(type) {
	case int16:
		return c.Type == "smallint"
	case int32:
		return c.Type == "integer"
	case int64:
		return c.Type == "bigint"
	case bool:
		return c.Type == "boolean"
	}
	return false
}

func (c column) pseudonym(mac hash.Hash, value any) (any, error) {
	mac.Reset()
	mac.Write([]byte(c.Domain))
	mac.Write([]byte{0})
	switch c.Type {
	case "text":
		s, ok := value.(string)
		if !ok {
			return nil, errors.New("expected text")
		}
		mac.Write([]byte(s))
		return hex.EncodeToString(mac.Sum(nil)), nil
	case "uuid":
		id, ok := value.([16]byte)
		if !ok {
			return nil, errors.New("expected UUID")
		}
		mac.Write([]byte{0})
		mac.Write(id[:])
		// Use the custom UUIDv8 layout with RFC variant bits.
		masked := [16]byte(mac.Sum(nil)[:16])
		masked[6] = masked[6]&0x0f | 0x80
		masked[8] = masked[8]&0x3f | 0x80
		return masked, nil
	}
	return nil, errors.New("unsupported pseudonym type")
}

func newMAC(key []byte) hash.Hash {
	return hmac.New(sha256.New, key)
}
