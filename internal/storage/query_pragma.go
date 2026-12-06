package storage

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// errNotReadOnlyPragma rejects any PRAGMA-leading query that is not one
// allowlisted read-only form. SQLite silently ignores unknown pragmas and
// treats the parenthesized form of a setting pragma as an assignment, so the
// gate must refuse explicitly instead of letting the engine answer with an
// empty success or a write.
var errNotReadOnlyPragma = errors.New("only allowlisted read-only PRAGMA statements are allowed")

// pragmaArgShape is the argument grammar one allowlisted pragma accepts.
type pragmaArgShape int

const (
	// pragmaNoArg accepts the bare `PRAGMA name` only. It covers the no-arg
	// row sets (collation_list, compile_options, function_list, module_list,
	// pragma_list, table_list) and the single-value reads (journal_mode,
	// user_version, page_count, ...). For a single-value read the
	// parenthesized form is an ASSIGNMENT - journal_mode(WAL) is exactly
	// journal_mode = WAL - so the read form must carry no argument at all.
	pragmaNoArg pragmaArgShape = iota
	// pragmaNameArg accepts `PRAGMA name(<single bare identifier or
	// single-quoted literal>)` only. The row-returning schema pragmas
	// (table_info, index_list, ...) need their table or index name; without
	// it they answer nothing, so the argument is required.
	pragmaNameArg
)

// readOnlyPragmas is the one allowlist of pragmas the query gate accepts,
// classified against https://www.sqlite.org/pragma.html as pure reads.
// database_list is deliberately absent: it discloses the absolute database
// path, the same reason the SELECT arm denies the pragma_ table-valued
// family. wal_checkpoint, optimize, shrink_memory, incremental_vacuum and
// the integrity/quick/foreign-key checks are absent because even their
// unassigned forms checkpoint, write statistics, truncate or scan the whole
// database. Every assignment form is refused by the shape grammar below,
// and a pragma absent from this table is refused rather than silently
// ignored by the engine.
var readOnlyPragmas = map[string]pragmaArgShape{
	// Row-returning schema reads, one required table/index name argument.
	"table_info":       pragmaNameArg,
	"table_xinfo":      pragmaNameArg,
	"index_list":       pragmaNameArg,
	"index_info":       pragmaNameArg,
	"index_xinfo":      pragmaNameArg,
	"foreign_key_list": pragmaNameArg,
	// No-arg row sets: engine and schema metadata.
	"collation_list":  pragmaNoArg,
	"compile_options": pragmaNoArg,
	"function_list":   pragmaNoArg,
	"module_list":     pragmaNoArg,
	"pragma_list":     pragmaNoArg,
	"table_list":      pragmaNoArg,
	// Single-value reads. The read forms of journal_mode and locking_mode
	// only query the current mode; the assigning forms are refused by the
	// no-arg shape.
	"schema_version":     pragmaNoArg,
	"user_version":       pragmaNoArg,
	"application_id":     pragmaNoArg,
	"page_count":         pragmaNoArg,
	"page_size":          pragmaNoArg,
	"freelist_count":     pragmaNoArg,
	"encoding":           pragmaNoArg,
	"data_version":       pragmaNoArg,
	"journal_mode":       pragmaNoArg,
	"locking_mode":       pragmaNoArg,
	"auto_vacuum":        pragmaNoArg,
	"secure_delete":      pragmaNoArg,
	"synchronous":        pragmaNoArg,
	"journal_size_limit": pragmaNoArg,
	"wal_autocheckpoint": pragmaNoArg,
	"max_page_count":     pragmaNoArg,
	"query_only":         pragmaNoArg,
	"threads":            pragmaNoArg,
	"busy_timeout":       pragmaNoArg,
	"cache_size":         pragmaNoArg,
	"mmap_size":          pragmaNoArg,
	"temp_store":         pragmaNoArg,
}

// pragmaForm is the one strict form grammar: `PRAGMA <name>` or
// `PRAGMA <name>(<single bare identifier or single-quoted literal>)`,
// case-insensitive and anchored at both ends. No schema qualifier, no `=`,
// no second argument and no trailing text can match, so assignment forms,
// comment smuggling and multi-statement strings fail the form itself.
var pragmaForm = regexp.MustCompile(`(?i)^PRAGMA\s+([a-z_][a-z0-9_]*)(?:\(\s*([a-z_][a-z0-9_]*|'[^']*')\s*\))?$`)

// validatePragmaStatement owns the PRAGMA-leading query boundary. t is
// already trimmed and PRAGMA-leading. The gate stays pre-prepare: an accepted
// statement is a pure read, so execution reuses the same bounded queryScan
// the SELECT arm uses, on the same mode=ro read pool.
func validatePragmaStatement(t string) error {
	// The grammar is ASCII-only: a non-ASCII byte anywhere refuses the
	// statement. Without this the case-insensitive name class would fold a
	// Unicode lookalike into an allowlisted spelling - the Kelvin sign
	// U+212A folds to k, so a name spelled with it would pass the allowlist
	// and the engine would then silently ignore the pragma it does not
	// recognize. A non-ASCII argument literal is refused with the statement,
	// the accepted cost of a deny-by-default grammar, like the SELECT arm's
	// ASCII word boundary.
	if strings.IndexFunc(t, func(r rune) bool { return r >= utf8.RuneSelf }) >= 0 {
		return errNotReadOnlyPragma
	}
	// Lexical refusals over the raw text, string literals included - the
	// same stance the SELECT arm takes. A terminator or comment marker
	// anywhere is a refused statement, never a parsed one, so a literal
	// cannot smuggle a second statement or hide an assignment behind a
	// comment.
	if strings.Contains(t, ";") || strings.Contains(t, "--") || strings.Contains(t, "/*") {
		return errNotReadOnlyPragma
	}
	match := pragmaForm.FindStringSubmatch(t)
	if match == nil {
		return errNotReadOnlyPragma
	}
	shape, ok := readOnlyPragmas[strings.ToLower(match[1])]
	if !ok {
		return errNotReadOnlyPragma
	}
	// An empty captured argument means the parenthesized form was absent;
	// a present argument is at least the two quotes of an empty literal.
	if shape == pragmaNoArg && match[2] != "" {
		return errNotReadOnlyPragma
	}
	if shape == pragmaNameArg && match[2] == "" {
		return errNotReadOnlyPragma
	}
	return nil
}
