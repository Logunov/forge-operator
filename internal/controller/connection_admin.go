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
	"net/http"

	g "code.gitea.io/sdk/gitea"
	hclient "hyperspike.io/forge-operator/internal/client"
)

// reasonAdminTokenRequired is the Ready reason of a resource that needs a
// site administrator's token when its connection's token isn't one.
const reasonAdminTokenRequired = "AdminTokenRequired" // #nosec G101 -- a condition reason, not a credential

// requireSiteAdmin asks the forge, before anything is created, whether a
// connection's token may use the admin API, for a resource, what, that is
// managed through it. A token that may not is a missingCapability: without
// this, the resource would fail halfway with the forge's 403, and an org
// owner's token reused for a User would leave it unable to be deleted.
//
// It reads one org through the admin API, which both forges refuse with 403
// to a token whose account isn't a site administrator and to one without
// the admin scope. Asking for the token's account (GET /user) would tell
// only the first, and needs a scope an instance-wide Runner doesn't.
func requireSiteAdmin(h *hclient.Client, what string) error {
	_, resp, err := h.AdminListOrgs(g.AdminListOrgsOptions{ListOptions: g.ListOptions{Page: 1, PageSize: 1}})
	switch {
	case err != nil && resp != nil && resp.StatusCode == http.StatusForbidden:
		return &missingCapability{reason: reasonAdminTokenRequired, message: fmt.Sprintf(
			"the forge refused the connection's token its admin API (%v); %s needs a site administrator's "+
				"token with write:admin. Point it at a connection with one, not at an org's", err, what)}
	case err != nil:
		return fmt.Errorf("checking the connection's token may use the admin API: %w", err)
	}
	return nil
}
