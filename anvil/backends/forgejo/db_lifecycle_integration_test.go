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
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"code.forgejo.org/xorm/xorm"
	"forgejo.org/models/db"
	"hyperspike.io/forge-operator/anvil/internal/forgetest"
)

func TestDBConnectionLifecycle(t *testing.T) {
	t.Setenv("GITEA_APP_INI", forgetest.MigratedDB(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), ""))
	resetDBOnCleanup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var baseline int
	engines := make(chan any, 20)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := (backend{}).InitDB(ctx); err != nil {
				t.Error(err)
				return
			}
			e, err := lifecycleEngine(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			engines <- e
		})
	}
	wg.Wait()
	close(engines)
	var first any
	for e := range engines {
		if first == nil {
			first = e
		}
		if e != first {
			t.Fatal("engine replaced")
		}
	}
	cancel()
	ctx = t.Context()
	if t.Failed() {
		t.FailNow()
	}
	b := backend{}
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
		n, err := strconv.Atoi(string(rows[0]["n"]))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			baseline = n
			if n != 1 {
				t.Fatalf("expected one connection, got %d", n)
			}
		}
		if n != baseline {
			t.Fatalf("connections changed from %d to %d", baseline, n)
		}
		e, err := lifecycleEngine(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if e != first {
			t.Fatal("engine replaced")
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
	resetDBOnCleanup(t)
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

func lifecycleEngine(ctx context.Context) (*sql.DB, error) {
	e := db.GetEngine(ctx)
	if session, ok := e.(interface{ Engine() *xorm.Engine }); ok {
		return session.Engine().DB().DB, nil
	}
	master, err := db.GetMasterEngine(e)
	if err != nil {
		return nil, err
	}
	return master.DB().DB, nil
}

func resetDBOnCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { dbInit.Lock(); defer dbInit.Unlock(); db.UnsetDefaultEngine(); dbInit.ready = false })
}

type cancelWriter struct{ cancel context.CancelFunc }

func (w cancelWriter) Write(p []byte) (int, error) { w.cancel(); return len(p), nil }
func TestDumpCancellation(t *testing.T) {
	t.Setenv("GITEA_APP_INI", forgetest.MigratedDB(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), ""))
	resetDBOnCleanup(t)
	b := backend{}
	if err := b.InitDB(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := b.DumpDatabase(ctx, cancelWriter{cancel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if err := b.DumpDatabase(ctx, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestDBReconnect(t *testing.T) {
	path, pg := forgetest.MigratedDBContainer(t, forgetest.Image("FORGEJO_IMAGE", defaultImage), "")
	t.Setenv("GITEA_APP_INI", path)
	resetDBOnCleanup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	b := backend{}
	if err := b.InitDB(ctx); err != nil {
		t.Fatal(err)
	}
	e, err := lifecycleEngine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	// Terminate server-side sessions while preserving the database endpoint.
	code, output, err := pg.Exec(ctx, []string{"psql", "-U", "forge", "-d", "forge", "-v", "ON_ERROR_STOP=1", "-c", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()"})
	if err != nil || code != 0 {
		t.Fatalf("terminate sessions: exit=%d err=%v output=%v", code, err, output)
	}
	for {
		err = e.PingContext(ctx)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("reconnect: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
	if err := b.InitDB(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := lifecycleEngine(ctx)
	if err != nil || after != e {
		t.Fatalf("engine changed: %v", err)
	}
}
