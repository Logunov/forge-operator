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

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	hyperspikeClient "hyperspike.io/forge-operator/internal/client"
)

// forgeInfo is which forge, at which version, a controller is talking to,
// and what that release can do. Controllers check these capabilities rather
// than versions, and report a condition when one they need is missing.
type forgeInfo struct {
	forgejo bool
	// version is the version as the forge reports it, for messages.
	version string

	// ephemeral: the forge runs ephemeral runners. Gitea from 1.26.2, the
	// oldest the gitea/runner image registers with (1.25 lists queued jobs);
	// Forgejo from 15, which creates ephemeral runners over REST.
	ephemeral bool
	// botType: an account can be made a bot. Gitea 28 sets "type": "Bot"
	// through PATCH /admin/users/{name}; Forgejo 18 sets "is_bot".
	botType bool
	// repoLimitedTokens: an access token can be limited to repositories
	// (CreateAccessTokenOption.repositories). Forgejo from 15; Gitea has none.
	repoLimitedTokens bool
	// adminTokenAPI: an admin token can mint another user's tokens through
	// POST /admin/users/{name}/tokens. Forgejo from 16; Gitea mints them
	// only over basic auth as the admin.
	adminTokenAPI bool
	// audit: the forge keeps an audit log of its own. Gitea from 28;
	// Forgejo has none, and anvil derives one.
	audit bool
	// actionsOIDC: Actions jobs can request an OIDC token signed by the
	// forge. Forgejo from 15; Gitea from 29.
	actionsOIDC bool
}

// Releases that bring a capability, as the forges number them. Gitea
// numbered its releases 1.x until 1.27, then 28 and on.
var (
	giteaEphemeralRunners = forgeVersion{1, 26, 2}
	giteaBotType          = forgeVersion{28, 0, 0}
	giteaAudit            = forgeVersion{28, 0, 0}
	giteaActionsOIDC      = forgeVersion{29, 0, 0}

	forgejoEphemeralRunners = forgeVersion{15, 0, 0}
	forgejoRepoLimitedToken = forgeVersion{15, 0, 0}
	forgejoActionsOIDC      = forgeVersion{15, 0, 0}
	forgejoAdminTokenAPI    = forgeVersion{16, 0, 0}
	forgejoBotType          = forgeVersion{18, 0, 0}
)

// newForgeInfo works out the forge and its capabilities from the version
// its API reports. Forgejo reports its own version with the Gitea version
// it is compatible with appended, as "17.0.2+gitea-1.22.0".
//
// The forge is told apart by that suffix rather than by isForgejo on
// spec.image: a Runner holds only an API client for the forge it registers
// with, and the version it reports is what that forge can actually do.
//
// A version with more than it should after major.minor.patch, such as
// "1.27.3_hs" or "1.27.3.1" from a custom build, counts as the release its
// leading numbers name. One with no leading number has no capabilities, so
// controllers fail closed.
//
// A release candidate counts as the release it leads to: 28.0.0-rc1 has
// Gitea 28's capabilities, since features are frozen by then. A development
// build doesn't: Gitea's main reports "1.28.0+dev-40-gabc" and Forgejo's
// "16.0.0-dev-5-gabc" from the first day of the cycle, before that release's
// features land, so such a build counts as the release before it. Only a
// main build names a .0 release; a patch-level dev build, such as
// "1.26.2+dev", is from a release branch, whose features are already out,
// and counts as the release it names.
func newForgeInfo(version string) forgeInfo {
	f := forgeInfo{forgejo: strings.Contains(version, "+gitea-"), version: version}
	v, ok := parseForgeVersion(version)
	if !ok {
		return f
	}
	dev := v.patch == 0 && devBuild.MatchString(version)
	atLeast := func(min forgeVersion) bool {
		if dev {
			return min.less(v)
		}
		return !v.less(min)
	}
	if f.forgejo {
		f.ephemeral = atLeast(forgejoEphemeralRunners)
		f.repoLimitedTokens = atLeast(forgejoRepoLimitedToken)
		f.actionsOIDC = atLeast(forgejoActionsOIDC)
		f.adminTokenAPI = atLeast(forgejoAdminTokenAPI)
		f.botType = atLeast(forgejoBotType)
		return f
	}
	f.ephemeral = atLeast(giteaEphemeralRunners)
	f.botType = atLeast(giteaBotType)
	f.audit = atLeast(giteaAudit)
	f.actionsOIDC = atLeast(giteaActionsOIDC)
	return f
}

// devBuild matches a development build of the release a version names:
// Gitea's 1.28.0+dev-40-gabc and Forgejo's 16.0.0-dev-5-gabc+gitea-1.22.0.
var devBuild = regexp.MustCompile(`^v?\d+(?:\.\d+){0,2}[-+]dev\b`)

// leadingVersion matches the major[.minor[.patch]] a version starts with.
var leadingVersion = regexp.MustCompile(`^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?`)

// parseForgeVersion parses the version a forge's API reports. It takes what
// parseVersion takes and, failing that, the leading numbers of a version
// from a custom build that parseVersion rejects.
func parseForgeVersion(s string) (forgeVersion, bool) {
	if v, ok := parseVersion(s); ok {
		return v, true
	}
	m := leadingVersion.FindStringSubmatch(s)
	if m == nil {
		return forgeVersion{}, false
	}
	var v forgeVersion
	v.major, _ = strconv.Atoi(m[1])
	if m[2] != "" {
		v.minor, _ = strconv.Atoi(m[2])
	}
	if m[3] != "" {
		v.patch, _ = strconv.Atoi(m[3])
	}
	return v, true
}

// detectForge asks the forge for its version and works out what it can do.
func detectForge(h *hyperspikeClient.Client) (forgeInfo, error) {
	v, _, err := h.ServerVersion()
	if err != nil {
		return forgeInfo{}, fmt.Errorf("reading the forge's version: %w", err)
	}
	return newForgeInfo(v), nil
}
