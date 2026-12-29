package types

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
)

// AccountStatus is a typed string enum mapped to accounts.status.
type AccountStatus string

const (
	AccountStatusUnverified AccountStatus = "unverified"
	AccountStatusVerified   AccountStatus = "verified"
)

func (s AccountStatus) Value() (driver.Value, error) { return string(s), nil }

// Tags is a PostgreSQL text[] column represented as a custom Go slice type
// (zero external dependencies, preserving 1D array operators in sqlc-gen-dyn).
type Tags []string

func (t Tags) Value() (driver.Value, error) {
	if len(t) == 0 {
		return "{}", nil
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i, elem := range t {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('"')
		sb.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(elem))
		sb.WriteByte('"')
	}
	sb.WriteByte('}')
	return sb.String(), nil
}

func (t *Tags) Scan(src any) error {
	if src == nil {
		*t = nil
		return nil
	}
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("types.Tags: unsupported scan source %T", src)
	}
	s = strings.TrimSpace(s)
	if s == "" || s == "{}" {
		*t = Tags{}
		return nil
	}
	s = strings.TrimPrefix(strings.TrimSuffix(s, "}"), "{")
	parts := strings.Split(s, ",")
	out := make(Tags, len(parts))
	for i, p := range parts {
		out[i] = strings.Trim(p, `"`)
	}
	*t = out
	return nil
}

// StringMap is a JSONB map[string]string column.
type StringMap map[string]string

func (m StringMap) Value() (driver.Value, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(map[string]string(m))
}

func (m *StringMap) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}
	var data []byte
	switch v := src.(type) {
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		return fmt.Errorf("types.StringMap: unsupported scan source %T", src)
	}
	var out map[string]string
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	*m = out
	return nil
}
