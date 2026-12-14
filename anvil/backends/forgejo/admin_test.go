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

	"forgejo.org/modules/setting"
)

// TestRepoRoot checks the sidecar takes the repository root only from an
// absolute [repository] ROOT, since resolving anything else needs settings
// it doesn't load.
func TestRepoRoot(t *testing.T) {
	saved := setting.CfgProvider
	t.Cleanup(func() { setting.CfgProvider = saved })

	for _, tc := range []struct {
		ini, want string
		wantErr   bool
	}{
		{ini: "[repository]\nROOT = /data/git/gitea-repositories/\n", want: "/data/git/gitea-repositories"},
		{ini: "[repository]\nROOT = repos\n", wantErr: true},
		{ini: "[database]\nDB_TYPE = postgres\n", wantErr: true},
	} {
		cfg, err := setting.NewConfigProviderFromData(tc.ini)
		if err != nil {
			t.Fatal(err)
		}
		setting.CfgProvider = cfg
		got, err := repoRoot()
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%q: repoRoot() = %q, %v; want %q, error %t", tc.ini, got, err, tc.want, tc.wantErr)
		}
	}
	setting.CfgProvider = nil
	if _, err := repoRoot(); err == nil {
		t.Error("repoRoot() without app.ini: want an error")
	}
}
