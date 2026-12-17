/*
Copyright 2026 Dan Molik.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"code.forgejo.org/xorm/xorm"
	"code.forgejo.org/xorm/xorm/schemas"
	"context"
	"fmt"
	"io"
	"slices"
)

// dumpPostgres preserves foreign keys and repairs duplicate column metadata
// returned by the Forgejo XORM PostgreSQL dialect.
func dumpPostgres(ctx context.Context, e *xorm.Engine, present []*schemas.Table, w io.Writer) error {
	// Read the original definitions rather than XORM's limited FK metadata.
	schema := e.Dialect().URI().Schema
	if schema == "" {
		schema = "public"
	}
	rows, err := e.DB().DB.QueryContext(ctx, `SELECT format('ALTER TABLE %I.%I ADD CONSTRAINT %I %s;', n.nspname, t.relname, c.conname, pg_get_constraintdef(c.oid))
 FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace
 WHERE c.contype = 'f' AND n.nspname = $1 ORDER BY t.relname, c.conname`, schema)
	if err != nil {
		return err
	}
	var constraints []string
	for rows.Next() {
		var ddl string
		if err := rows.Scan(&ddl); err != nil {
			rows.Close()
			return err
		}
		constraints = append(constraints, ddl)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// XORM's PostgreSQL GetColumns joins every constraint on a column,
	// duplicating columns and potentially overwriting their primary-key flag.
	// Rebuild column metadata with authoritative primary-key membership.
	pkRows, err := e.DB().DB.QueryContext(ctx, `SELECT t.relname, a.attname FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid JOIN pg_namespace n ON n.oid=t.relnamespace CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord) JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=k.attnum WHERE c.contype='p' AND n.nspname=$1 ORDER BY t.relname, k.ord`, schema)
	if err != nil {
		return err
	}
	primary := map[string][]string{}
	for pkRows.Next() {
		var table, column string
		if err := pkRows.Scan(&table, &column); err != nil {
			pkRows.Close()
			return err
		}
		primary[table] = append(primary[table], column)
	}
	if err := pkRows.Err(); err != nil {
		pkRows.Close()
		return err
	}
	if err := pkRows.Close(); err != nil {
		return err
	}
	for i, table := range present {
		clean := schemas.NewEmptyTable()
		clean.Name, clean.Comment, clean.Indexes = table.Name, table.Comment, table.Indexes
		seen := map[string]bool{}
		for _, column := range table.Columns() {
			if seen[column.Name] {
				continue
			}
			seen[column.Name] = true
			copy := *column
			copy.IsPrimaryKey = slices.Contains(primary[table.Name], column.Name)
			clean.AddColumn(&copy)
		}
		clean.PrimaryKeys = primary[table.Name]
		present[i] = clean
	}
	if err := e.DumpTables(present, w); err != nil {
		return err
	}
	for _, ddl := range constraints {
		if _, err := fmt.Fprintln(w, ddl); err != nil {
			return err
		}
	}
	return nil
}
