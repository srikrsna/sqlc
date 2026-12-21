package dyn

import (
	"fmt"
	"strings"
)

// Directives holds parsed `-- dynamic: ...` header annotations for a single query.
type Directives struct {
	Select            bool
	Order             bool
	Update            bool
	UpdateAll         bool
	FilterPrefix      string
	HasCustomPrefix   bool
	HasAnyDirective   bool
}

// ParseDirectives extracts `-- dynamic: ...` annotations from query comments.
// Syntax: `-- dynamic: select, order, update, update(*), filter_prefix=<prefix>`
func ParseDirectives(queryName string, comments []string, defaultFilterPrefix string) (Directives, error) {
	d := Directives{
		FilterPrefix: defaultFilterPrefix,
	}

	for _, raw := range comments {
		line := strings.TrimSpace(raw)
		lower := strings.ToLower(line)
		if !strings.HasPrefix(lower, "dynamic:") {
			continue
		}
		d.HasAnyDirective = true
		body := strings.TrimSpace(line[len("dynamic:"):])
		if body == "" {
			return d, fmt.Errorf("query %q: empty dynamic directive", queryName)
		}

		parts := strings.Split(body, ",")
		for _, part := range parts {
			tok := strings.TrimSpace(part)
			if tok == "" {
				continue
			}
			ltok := strings.ToLower(tok)
			switch {
			case ltok == "select":
				d.Select = true
			case ltok == "order":
				d.Order = true
			case ltok == "update":
				d.Update = true
			case ltok == "update(*)":
				d.Update = true
				d.UpdateAll = true
			case strings.HasPrefix(ltok, "filter_prefix="):
				prefix := strings.TrimSpace(tok[len("filter_prefix="):])
				if prefix == "" {
					return d, fmt.Errorf("query %q: filter_prefix cannot be empty", queryName)
				}
				d.FilterPrefix = prefix
				d.HasCustomPrefix = true
			default:
				return d, fmt.Errorf("query %q: unknown dynamic directive %q", queryName, tok)
			}
		}
	}

	return d, nil
}
