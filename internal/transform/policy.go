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
		columns := make(map[string]bool)
		for _, c := range t.Columns {
			if !identifier(c.Name) || columns[c.Name] || !c.valid() {
				return policy{}, errors.New("invalid column rule")
			}
			columns[c.Name] = true
		}
	}
	return p, nil
}

func identifier(s string) bool {
	return s != "" && len(s) <= 63 && !strings.ContainsRune(s, 0)
}

func (c column) valid() bool {
	if c.Type != "integer" && c.Type != "text" {
		return false
	}
	switch c.Action {
	case "keep":
		return c.Type == "integer" && c.Value == nil && c.Domain == ""
	case "nullify":
		return c.Value == nil && c.Domain == ""
	case "constant":
		return c.Type == "text" && c.Value != nil && !strings.ContainsRune(*c.Value, 0) && c.Domain == ""
	case "hmac":
		return c.Type == "text" && c.Value == nil && domainName.MatchString(c.Domain)
	default:
		return false
	}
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
			if _, ok := row[i].(int32); !ok {
				return errors.New("expected integer")
			}
		case "hmac":
			value, ok := row[i].(string)
			if !ok {
				return errors.New("expected text")
			}
			mac.Reset()
			mac.Write([]byte(c.Domain))
			mac.Write([]byte{0})
			mac.Write([]byte(value))
			row[i] = hex.EncodeToString(mac.Sum(nil))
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

func newMAC(key []byte) hash.Hash {
	return hmac.New(sha256.New, key)
}
