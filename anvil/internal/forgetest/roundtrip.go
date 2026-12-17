//go:build integration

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

package forgetest

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"iter"
	"reflect"
	"strings"
	"testing"

	"hyperspike.io/forge-operator/anvil/internal/backup"
)

// CheckDatabaseRoundTrip verifies a disposable PostgreSQL fixture.
// The caller must seed version with ID 10000 before invoking it.
func CheckDatabaseRoundTrip(t *testing.T, conn *sql.DB, quote func(string) string, dump func(context.Context, io.Writer) error, restore func(context.Context, iter.Seq2[string, error]) error) {
	t.Helper()
	ctx := t.Context()
	// Snapshot every table, including migration metadata and empty tables.
	snapshot := func() map[string]string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = current_schema()`)
		if err != nil {
			t.Fatal(err)
		}
		var tables []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			tables = append(tables, name)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		result := make(map[string]string, len(tables))
		for _, table := range tables {
			var data string
			query := `SELECT COALESCE(jsonb_agg(to_jsonb(t) ORDER BY to_jsonb(t)::text), '[]'::jsonb)::text FROM ` + quote(table) + ` AS t`
			if err := conn.QueryRowContext(ctx, query).Scan(&data); err != nil {
				t.Fatal(err)
			}
			result[table] = data
		}
		return result
	}
	constraints := func() map[string]string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT t.relname || '.' || c.conname, pg_get_constraintdef(c.oid) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid JOIN pg_namespace n ON n.oid=t.relnamespace WHERE n.nspname='public' AND c.contype='f'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		result := map[string]string{}
		for rows.Next() {
			var key, value string
			if err := rows.Scan(&key, &value); err != nil {
				t.Fatal(err)
			}
			result[key] = value
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	indexes := func() map[string]int {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT t.relname, i.indisunique, i.indisprimary, pg_get_indexdef(i.indexrelid) FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid JOIN pg_namespace n ON n.oid = t.relnamespace WHERE n.nspname = 'public'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		result := map[string]int{}
		for rows.Next() {
			var table, definition string
			var unique, primary bool
			if err := rows.Scan(&table, &unique, &primary, &definition); err != nil {
				t.Fatal(err)
			}
			// Index names can differ across versions; compare index semantics instead.
			// Keep uniqueness and primary-key properties, unlike pg_indexes substring matching.
			definition = definition[strings.Index(definition, " ON "):]
			result[fmt.Sprintf("%s|unique=%t|primary=%t|%s", table, unique, primary, definition)]++
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	columns := func() map[string]string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT table_name || '.' || column_name,
			jsonb_build_object(
				'type', data_type, 'udt', udt_name,
				'length', character_maximum_length,
				'precision', numeric_precision, 'scale', numeric_scale,
				'nullable', is_nullable, 'default', column_default)::text
			FROM information_schema.columns WHERE table_schema = current_schema()`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		result := map[string]string{}
		for rows.Next() {
			var key, definition string
			if err := rows.Scan(&key, &definition); err != nil {
				t.Fatal(err)
			}
			result[key] = definition
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	beforeColumns := columns()
	beforeIndexes := indexes()
	beforeFK := constraints()
	before := snapshot()
	if len(before) == 0 {
		t.Fatal("empty migrated database")
	}
	var buf bytes.Buffer
	if err := dump(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	// Restore into an empty schema in this disposable testcontainer only.
	if _, err := conn.ExecContext(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
	if err := restore(ctx, backup.SplitSQL(bytes.NewReader(buf.Bytes()))); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeFK, constraints()) {
		t.Fatal("foreign keys differ after restore")
	}
	if !reflect.DeepEqual(beforeIndexes, indexes()) {
		t.Error("index definitions differ after restore")
	}
	afterColumns := columns()
	for key, definition := range beforeColumns {
		if after := afterColumns[key]; after != definition {
			t.Errorf("column %s differs after restore: before=%s after=%s", key, definition, after)
		}
	}
	if len(beforeColumns) != len(afterColumns) {
		t.Errorf("column count differs: before=%d after=%d", len(beforeColumns), len(afterColumns))
	}
	after := snapshot()
	if !reflect.DeepEqual(before, after) {
		for table, data := range before {
			if after[table] != data {
				t.Errorf("table %s differs after restore", table)
			}
		}
		t.Fatalf("restored table count %d, want %d", len(after), len(before))
	}
	var nextID int64
	if err := conn.QueryRowContext(ctx, `INSERT INTO version (version) VALUES (124) RETURNING id`).Scan(&nextID); err != nil {
		t.Fatal(err)
	}
	if nextID <= 10000 {
		t.Fatalf("sequence not advanced: %d", nextID)
	}
	// Unknown tables must still fail closed.
	if _, err := conn.ExecContext(ctx, "CREATE TABLE anvil_unknown_test (id integer)"); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := dump(ctx, &buf); err == nil || !strings.Contains(err.Error(), "anvil_unknown_test") {
		t.Fatalf("expected unknown table error, got %v", err)
	}
}
