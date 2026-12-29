package dyn

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sqlc-dev/plugin-sdk-go/plugin"
)

// Options configures the sqlc dynamic companion plugin.
// Field names mirror sqlc's built-in Go plugin options so users can pass matching
// settings in sqlc.yaml's codegen[].options block.
type Options struct {
	Package                      string            `json:"package"`
	SQLPackage                   string            `json:"sql_package"`
	FilterPrefix                 string            `json:"filter_prefix"`
	OutputFilesSuffix            string            `json:"output_files_suffix"`
	EmitPointersForNullTypes     bool              `json:"emit_pointers_for_null_types"`
	EmitPointersForNullEnumTypes *bool             `json:"emit_pointers_for_null_enum_types"`
	EmitExactTableNames          bool              `json:"emit_exact_table_names"`
	EmitEmptySlices              bool              `json:"emit_empty_slices"`
	EmitResultStructPointers     bool              `json:"emit_result_struct_pointers"`
	EmitParamsStructPointers     bool              `json:"emit_params_struct_pointers"`
	EmitMethodsWithDBArgument    bool              `json:"emit_methods_with_db_argument"`
	EmitPreparedQueries          bool              `json:"emit_prepared_queries"`
	InflectionExcludeTableNames  []string          `json:"inflection_exclude_table_names"`
	Initialisms                  []string          `json:"initialisms"`
	Rename                       map[string]string `json:"rename"`
	Overrides                    []Override        `json:"overrides"`
	WrapErrors                   bool              `json:"wrap_errors"`

	initialismsMap map[string]struct{}
}

// Override mirrors sqlc's Go type override configuration.
type Override struct {
	Engine   string     `json:"engine"`
	DBType   string     `json:"db_type"`
	Column   string     `json:"column"`
	Nullable bool       `json:"nullable"`
	Unsigned bool       `json:"unsigned"`
	GoType   GoTypeSpec `json:"go_type"`
}

// GoTypeSpec handles sqlc's string or object form for go_type overrides.
type GoTypeSpec struct {
	ImportPath      string `json:"import"`
	Package         string `json:"package"`
	TypeName        string `json:"type"`
	Pointer         bool   `json:"pointer"`
	Slice           bool   `json:"slice"`
	SliceDims       int    `json:"-"` // number of leading [] dimensions (e.g. 2 for [][]T)
	pointerOuter    bool   // true when string syntax is "*[]T" (pointer to slice) rather than "[]*T"
	explicitPackage bool   // true when package alias was explicitly set or sanitized from import path
}

func sanitizePkgIdent(name string) string {
	if name == "" {
		return ""
	}
	var sb strings.Builder
	for i, r := range name {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if isLetter || (isDigit && i > 0) {
			sb.WriteRune(r)
		} else if isDigit && i == 0 {
			sb.WriteByte('_')
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	out := sb.String()
	if out == "" || out == "_" {
		return "pkg"
	}
	return out
}

func defaultPackageName(importPath string) string {
	base := filepath.Base(importPath)
	if len(base) >= 2 && base[0] == 'v' {
		allDigits := true
		for i := 1; i < len(base); i++ {
			if base[i] < '0' || base[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			dir := filepath.Dir(importPath)
			if dir != "" && dir != "." && dir != "/" {
				base = filepath.Base(dir)
			}
		}
	}
	return sanitizePkgIdent(base)
}

func (g *GoTypeSpec) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		// Parse leading pointer/slice modifiers in order:
		// e.g. "*[]T", "[]*T", "[][]T", "*[][]T", "*T", "[]T".
		if strings.HasPrefix(s, "*") {
			g.Pointer = true
			s = strings.TrimPrefix(s, "*")
			if strings.HasPrefix(s, "[]") {
				g.pointerOuter = true
			}
		}
		for strings.HasPrefix(s, "[]") {
			g.Slice = true
			g.SliceDims++
			s = strings.TrimPrefix(s, "[]")
		}
		if strings.HasPrefix(s, "*") {
			g.Pointer = true
			s = strings.TrimPrefix(s, "*")
		}

		if idx := strings.LastIndex(s, "."); idx != -1 {
			pkgPath := s[:idx]
			g.TypeName = s[idx+1:]
			g.ImportPath = pkgPath
			g.Package = defaultPackageName(pkgPath)
			if g.Package != filepath.Base(pkgPath) {
				g.explicitPackage = true
			}
		} else {
			g.TypeName = s
		}
		return nil
	}
	type alias GoTypeSpec
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*g = GoTypeSpec(a)
	if g.Slice && g.SliceDims == 0 {
		g.SliceDims = 1
	}
	if g.Package != "" {
		g.explicitPackage = true
	} else if g.ImportPath != "" {
		g.Package = defaultPackageName(g.ImportPath)
		if g.Package != filepath.Base(g.ImportPath) {
			g.explicitPackage = true
		}
	}
	return nil
}

// ParseOptions merges req.GlobalOptions and req.PluginOptions with sensible defaults.
func ParseOptions(req *plugin.GenerateRequest) (*Options, error) {
	opts := &Options{
		SQLPackage:        "database/sql",
		FilterPrefix:      "__",
		OutputFilesSuffix: "_dyn",
		Initialisms:       []string{"id"},
		Rename:            map[string]string{},
	}

	var globalOverrides []Override
	var globalExcludes []string
	var globalRename map[string]string

	if len(req.GetGlobalOptions()) > 0 {
		if err := json.Unmarshal(req.GetGlobalOptions(), opts); err != nil {
			return nil, fmt.Errorf("parse global_options: %w", err)
		}
		globalOverrides = append([]Override(nil), opts.Overrides...)
		globalExcludes = append([]string(nil), opts.InflectionExcludeTableNames...)
		if len(opts.Rename) > 0 {
			globalRename = make(map[string]string, len(opts.Rename))
			for k, v := range opts.Rename {
				globalRename[k] = v
			}
		}
	}
	if len(req.GetPluginOptions()) > 0 {
		// Clear mergeable slices before unmarshaling plugin options so we can
		// combine global + plugin entries with sqlc's precedence (global overrides first,
		// matching sqlc internal/codegen/golang/opts/options.go).
		opts.Overrides = nil
		opts.InflectionExcludeTableNames = nil
		opts.Rename = nil
		if err := json.Unmarshal(req.GetPluginOptions(), opts); err != nil {
			return nil, fmt.Errorf("parse plugin_options: %w", err)
		}
		if len(globalOverrides) > 0 {
			opts.Overrides = append(globalOverrides, opts.Overrides...)
		}
		if len(globalExcludes) > 0 {
			opts.InflectionExcludeTableNames = dedupeStrings(append(opts.InflectionExcludeTableNames, globalExcludes...))
		}
		if len(globalRename) > 0 {
			if opts.Rename == nil {
				opts.Rename = map[string]string{}
			}
			for k, v := range globalRename {
				if _, exists := opts.Rename[k]; !exists {
					opts.Rename[k] = v
				}
			}
		}
	}

	if opts.Package == "" {
		if out := req.GetSettings().GetCodegen().GetOut(); out != "" {
			opts.Package = filepath.Base(out)
		} else {
			opts.Package = "db"
		}
	}
	if opts.SQLPackage == "" {
		opts.SQLPackage = "database/sql"
	}
	switch opts.SQLPackage {
	case "database/sql", "pgx/v5":
	default:
		return nil, fmt.Errorf("unsupported sql_package %q: only \"database/sql\" and \"pgx/v5\" are supported", opts.SQLPackage)
	}
	if opts.FilterPrefix == "" {
		opts.FilterPrefix = "__"
	}
	if opts.OutputFilesSuffix == "" {
		opts.OutputFilesSuffix = "_dyn"
	}
	if opts.Rename == nil {
		opts.Rename = map[string]string{}
	}

	opts.initialismsMap = make(map[string]struct{}, len(opts.Initialisms))
	for _, init := range opts.Initialisms {
		opts.initialismsMap[init] = struct{}{}
	}
	return opts, nil
}

func (o *Options) isPGX() bool {
	return o.SQLPackage == "pgx/v5"
}

func (o *Options) emitPointersForNull() bool {
	return o.isPGX() && o.EmitPointersForNullTypes
}

func (o *Options) emitPointersForNullEnums() bool {
	if o.EmitPointersForNullEnumTypes != nil {
		return o.isPGX() && *o.EmitPointersForNullEnumTypes
	}
	return o.emitPointersForNull()
}
