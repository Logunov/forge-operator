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

package main

import (
	"bytes"
	"database/sql"
	"io"
	"sync"
	"testing"

	"forgejo.org/models/db"
	"hyperspike.io/forge-operator/anvil/internal/backup"
	"hyperspike.io/forge-operator/anvil/internal/forgetest"
)

func TestBackupRestoreRoundTrip(t *testing.T) {
	t.Setenv("GITEA_APP_INI", forgetest.MigratedDB(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), ""))
	t.Cleanup(db.UnsetDefaultEngine)
	b := backend{}
	ctx := t.Context()
	if err := b.InitDB(ctx); err != nil {
		t.Fatal(err)
	}
	e, err := engine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := e.DB().DB
	seedForgejoRoundTrip(t, conn)
	if _, err := conn.ExecContext(ctx, `ALTER TABLE version ADD COLUMN anvil_binary bytea;
 ALTER TABLE version ADD COLUMN anvil_text text;
 ALTER TABLE version ADD COLUMN anvil_json jsonb;
 ALTER TABLE version ADD COLUMN anvil_flag boolean NOT NULL DEFAULT false;
 UPDATE version SET
   anvil_binary = decode('0001ff5c27', 'hex'),
   anvil_text = $content$It's a backslash and a semicolon; -- not a comment$content$,
   anvil_json = $json${"message":"it's valid"}$json$::jsonb,
   anvil_flag = true WHERE id = 10000`); err != nil {
		t.Fatal(err)
	}
	forgetest.CheckDatabaseRoundTrip(t, conn, e.Quote, b.DumpDatabase, b.RestoreDatabase)
}

func seedForgejoRoundTrip(t *testing.T, conn *sql.DB) {
	t.Helper()
	ctx := t.Context()
	// Exercise populated serial rows and cyclic/composite foreign keys.
	if _, err := conn.ExecContext(ctx, `INSERT INTO version (id, version) VALUES (10000, 123)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `ALTER TABLE version ADD CONSTRAINT anvil_cycle FOREIGN KEY (id) REFERENCES version(id)`); err != nil {
		t.Fatal(err)
	}
	// Use existing allowlisted migration table names only in the disposable fixture.
	if _, err := conn.ExecContext(ctx, `ALTER TABLE version ADD COLUMN anvil_peer bigint NOT NULL DEFAULT 10000;
 CREATE TABLE IF NOT EXISTS forgejo_version (id bigint PRIMARY KEY, version bigint);
 DELETE FROM forgejo_version;
 INSERT INTO forgejo_version (id, version) VALUES (10000, 123);
 ALTER TABLE forgejo_version DROP CONSTRAINT forgejo_version_pkey;
 ALTER TABLE forgejo_version ADD PRIMARY KEY (version, id);
 ALTER TABLE forgejo_version ADD CONSTRAINT anvil_back FOREIGN KEY (id) REFERENCES version(id);
 ALTER TABLE version ADD COLUMN anvil_peer_version bigint NOT NULL DEFAULT 123;
 ALTER TABLE version ADD CONSTRAINT anvil_forward FOREIGN KEY (anvil_peer_version, anvil_peer) REFERENCES forgejo_version(version, id)`); err != nil {
		t.Fatal(err)
	}
}

type concurrentInsertWriter struct {
	io.Writer
	once   sync.Once
	insert func() error
}

func (w *concurrentInsertWriter) Write(p []byte) (int, error) {
	var err error
	if bytes.Contains(p, []byte("INSERT INTO ")) {
		w.once.Do(func() { err = w.insert() })
	}
	if err != nil {
		return 0, err
	}
	return w.Writer.Write(p)
}

// TestBackupSnapshotUnderConcurrentWrites ensures parent and child rows
// committed during a dump cannot appear in only one of its tables.
func TestBackupSnapshotUnderConcurrentWrites(t *testing.T) {
	t.Setenv("GITEA_APP_INI", forgetest.MigratedDB(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), ""))
	t.Cleanup(db.UnsetDefaultEngine)
	b := backend{}
	ctx := t.Context()
	if err := b.InitDB(ctx); err != nil {
		t.Fatal(err)
	}
	e, err := engine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := e.DB().DB
	seedForgejoRoundTrip(t, conn)

	var dump bytes.Buffer
	writer := &concurrentInsertWriter{Writer: &dump}
	writer.insert = func() error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `INSERT INTO version
			(id, version, anvil_peer, anvil_peer_version)
			VALUES (20000, 124, 10000, 123)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO forgejo_version
			(id, version) VALUES (20000, 124)`); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := b.DumpDatabase(ctx, writer); err != nil {
		t.Fatal(err)
	}
	// The concurrent transaction must have committed before the dump finished.
	var count int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM forgejo_version WHERE id = 20000`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("concurrent insert did not run")
	}
	if _, err := conn.ExecContext(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
	if err := b.RestoreDatabase(ctx, backup.SplitSQL(bytes.NewReader(dump.Bytes()))); err != nil {
		t.Fatalf("restore of live backup failed: %v", err)
	}
	for _, table := range []string{"version", "forgejo_version"} {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+e.Quote(table)+` WHERE id = 20000`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("table %s contains rows created after the snapshot", table)
		}
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+e.Quote(table)+` WHERE id = 10000`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("table %s lost the snapshot's original row", table)
		}
	}
}
