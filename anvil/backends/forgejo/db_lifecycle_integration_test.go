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
	"os"
	"path/filepath"
	"sync"
	"testing"

	"forgejo.org/models/db"
	"hyperspike.io/forge-operator/anvil/internal/forgetest"
)

func TestDBConnectionLifecycle(t *testing.T) {
	t.Setenv("GITEA_APP_INI", forgetest.MigratedDB(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), ""))
	ctx := t.Context()
	var baseline string
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := (backend{}).InitDB(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	b := backend{}
	t.Cleanup(func() { db.UnsetDefaultEngine(); dbInit.ready = false })
	for i := 0; i < 20; i++ {
		if err := b.InitDB(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db.GetEngine(ctx).Ping(); err != nil {
			t.Fatal(err)
		}
		rows, err := db.GetEngine(ctx).Query("SELECT count(*) AS n FROM pg_stat_activity WHERE datname = current_database()")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("iteration %d: connections=%s", i+1, string(rows[0]["n"]))
		if i == 0 {
			baseline = string(rows[0]["n"])
		}
		if i > 0 && string(rows[0]["n"]) != baseline {
			t.Fatalf("connections grew from %s to %s", baseline, rows[0]["n"])
		}
	}
}

func TestDBInitRetry(t *testing.T) {
	path := forgetest.MigratedDB(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), "")
	bad := filepath.Join(t.TempDir(), "app.ini")
	if err := os.WriteFile(bad, []byte("[database]\nDB_TYPE = invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITEA_APP_INI", bad)
	t.Cleanup(func() { db.UnsetDefaultEngine(); dbInit.ready = false })
	b := backend{}
	if err := b.InitDB(t.Context()); err == nil {
		t.Fatal("expected invalid database configuration to fail")
	}
	t.Setenv("GITEA_APP_INI", path)
	if err := b.InitDB(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := db.GetEngine(t.Context()).Ping(); err != nil {
		t.Fatal(err)
	}
}
