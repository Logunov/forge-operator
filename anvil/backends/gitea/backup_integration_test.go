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

	"gitea.dev/models/db"
	"hyperspike.io/forge-operator/anvil/internal/forgetest"
)

func TestBackupRestoreRoundTrip(t *testing.T) {
	t.Setenv("GITEA_APP_INI", forgetest.MigratedDB(t, forgetest.Image("GITEA_IMAGE", defaultImage), ""))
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
	forgetest.CheckDatabaseRoundTrip(t, conn, e.Quote, b.DumpDatabase, b.RestoreDatabase)
}
