package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// The queries in this file serve the unused-function report. Each is one
// short read, so that the report never holds one of the two pooled
// connections for its whole run: editors keep their answers while it runs.

// FileRow is one indexed file.
type FileRow struct {
	ID   int64
	Path string
}

// AllFiles returns every indexed file.
func (s *Store) AllFiles(ctx context.Context) ([]FileRow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, path FROM files")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FileRow
	for rows.Next() {
		var f FileRow
		if err := rows.Scan(&f.ID, &f.Path); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DefRow is one definition row that the report reads.
type DefRow struct {
	Module     string
	Function   string
	Arity      int
	Kind       string
	Line       int
	FileID     int64
	DelegateTo string
	DelegateAs string
}

// ReportDefinitions returns the modules, public functions, delegates,
// callbacks, protocol implementations, and __using__ macros of the index: what the report needs to find the
// candidates and the callers that the refs table does not show.
func (s *Store) ReportDefinitions(ctx context.Context) ([]DefRow, error) {
	// No index leads with kind, and none is worth adding for a report: a scan
	// of the table is one sequential read. Each row comes as one text value:
	// the driver pays a cgo call for every column of every row, which cost
	// four times as much as the scan itself for 330k rows.
	rows, err := s.db.QueryContext(ctx,
		"SELECT module || char(31) || function || char(31) || arity || char(31) || kind || char(31) || line || char(31) || file_id || char(31) || delegate_to || char(31) || delegate_as FROM definitions "+
			"WHERE kind IN ('module', 'def', 'defdelegate', 'callback', 'macrocallback', 'defimpl') OR function = '__using__'")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DefRow
	var fields [8]string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			return nil, err
		}
		for i := 0; i < 7; i++ {
			j := strings.IndexByte(row, 31)
			if j < 0 {
				return nil, fmt.Errorf("malformed definition row %q", row)
			}
			fields[i], row = row[:j], row[j+1:]
		}
		fields[7] = row
		arity, err1 := strconv.Atoi(fields[2])
		line, err2 := strconv.Atoi(fields[4])
		fileID, err3 := strconv.ParseInt(fields[5], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			return nil, fmt.Errorf("malformed definition row %q", fields)
		}
		out = append(out, DefRow{
			Module: fields[0], Function: fields[1], Arity: arity, Kind: fields[3],
			Line: line, FileID: fileID, DelegateTo: fields[6], DelegateAs: fields[7],
		})
	}
	return out, rows.Err()
}

// ModuleRef is one reference to a module: Function is empty for a reference
// to the module itself (an alias, a call target, a use).
type ModuleRef struct {
	Function string
	FileID   int64
}

// ModuleRefsStmt reads the references to one module at a time. Close it when
// done.
type ModuleRefsStmt struct{ stmt *sql.Stmt }

// PrepareModuleRefs prepares the query of ModuleRefsStmt.
func (s *Store) PrepareModuleRefs(ctx context.Context) (*ModuleRefsStmt, error) {
	// idx_refs_module_function covers (module, function, file_id): this reads
	// the index alone.
	// DISTINCT drops the other calls from the same file, about half of the
	// rows on a large project; the index order makes it a streaming step.
	stmt, err := s.db.PrepareContext(ctx, "SELECT DISTINCT function, file_id FROM refs WHERE module = ?")
	if err != nil {
		return nil, err
	}
	return &ModuleRefsStmt{stmt: stmt}, nil
}

// Close releases the statement.
func (m *ModuleRefsStmt) Close() error { return m.stmt.Close() }

// Refs calls fn for each reference to module.
func (m *ModuleRefsStmt) Refs(ctx context.Context, module string, fn func(ModuleRef)) error {
	rows, err := m.stmt.QueryContext(ctx, module)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r ModuleRef
		if err := rows.Scan(&r.Function, &r.FileID); err != nil {
			return err
		}
		fn(r)
	}
	return rows.Err()
}

// ModuleUsers returns the files that use module, name it in @behaviour, or
// use it inside a quote.
func (s *Store) ModuleUsers(ctx context.Context, module string) ([]int64, error) {
	// idx_refs_module_function covers (module, function, file_id, line, kind):
	// this reads the index alone.
	rows, err := s.db.QueryContext(ctx,
		"SELECT DISTINCT file_id FROM refs WHERE module = ? AND function = '' AND kind IN ('use', 'behaviour', 'quoted_use')", module)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
