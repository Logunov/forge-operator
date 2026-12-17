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
	"testing"

	"forgejo.org/models/db"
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
	// Exercise populated serial rows and, on Forgejo, cyclic references.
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
	forgetest.CheckDatabaseRoundTrip(t, conn, e.Quote, b.DumpDatabase, b.RestoreDatabase)
}
