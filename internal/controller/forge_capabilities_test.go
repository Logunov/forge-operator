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

package controller

import "testing"

func TestNewForgeInfo(t *testing.T) {
	for version, want := range map[string]forgeInfo{
		// Gitea, before and after each capability's release.
		"1.20.0":             {},
		"1.26.1":             {},
		"1.26.2":             {ephemeral: true},
		"v1.27.3":            {ephemeral: true},
		"1.27.3+dev-12-gabc": {ephemeral: true},
		"28.0.0-rc1":         {ephemeral: true, botType: true, audit: true},
		// A main build names a .0 release and counts as the one before;
		// a patch-level dev build is from a release branch and counts as
		// the release it names.
		"28.0.0+dev-40-gabc": {ephemeral: true},
		"1.26.2+dev-3-gabc":  {ephemeral: true},
		"1.27.0+dev-3-gabc":  {ephemeral: true},
		// A custom build's version counts as its leading numbers.
		"1.27.3_hs":          {ephemeral: true},
		"1.27.3.1":           {ephemeral: true},
		"1.27.3 (build abc)": {ephemeral: true},
		"28.4.0":             {ephemeral: true, botType: true, audit: true},
		"29":                 {ephemeral: true, botType: true, audit: true, actionsOIDC: true},
		// Forgejo reports the Gitea version it is compatible with too,
		// which must not count as Gitea's.
		"11.0.1+gitea-1.22.0":                 {forgejo: true},
		"15.0.0+gitea-1.22.0":                 {forgejo: true, ephemeral: true, repoLimitedTokens: true, actionsOIDC: true},
		"16.0.0+gitea-1.22.0":                 {forgejo: true, ephemeral: true, repoLimitedTokens: true, actionsOIDC: true, adminTokenAPI: true},
		"17.0.2+gitea-1.22.0":                 {forgejo: true, ephemeral: true, repoLimitedTokens: true, actionsOIDC: true, adminTokenAPI: true},
		"18.0.0-dev-123-gabcdef+gitea-1.22.0": {forgejo: true, ephemeral: true, repoLimitedTokens: true, actionsOIDC: true, adminTokenAPI: true},
		"18.0.0-rc1+gitea-1.22.0":             {forgejo: true, ephemeral: true, repoLimitedTokens: true, actionsOIDC: true, adminTokenAPI: true, botType: true},
		// A development build counts as the release before the one it names.
		"16.0.0-dev-5-gabc+gitea-1.22.0": {forgejo: true, ephemeral: true, repoLimitedTokens: true, actionsOIDC: true},
		// An unparsable version has no capabilities.
		"main":             {},
		"dev+gitea-1.22.0": {forgejo: true},
	} {
		want.version = version
		if got := newForgeInfo(version); got != want {
			t.Errorf("newForgeInfo(%q) = %+v, want %+v", version, got, want)
		}
	}
}
