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
	"regexp"
	"strconv"
	"strings"
	"time"

	g "code.gitea.io/sdk/gitea"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// defaultTokenGracePeriod is how long a rotated token stays valid when
// gracePeriodMinutes is unset.
const defaultTokenGracePeriod = 60 * time.Minute

// tokenTimeSuffix is the "-<unix seconds>" a versioned token's name in the
// forge ends with. At least ten digits, so a token someone named "ci-2" by
// hand isn't taken for one of the operator's.
var tokenTimeSuffix = regexp.MustCompile(`^-([0-9]{10,})$`)

// versionedToken reports whether t's tokens are named with the time they
// were created, which lets a new one exist beside the one it replaces: a
// token's name must be unique for its user.
func versionedToken(t *hyperv1.AccessToken) bool {
	return t.RotateAfterHours != nil || t.GracePeriodMinutes != nil
}

// tokenGracePeriod is how long a token t replaced stays valid.
func tokenGracePeriod(t *hyperv1.AccessToken) time.Duration {
	switch {
	case t.GracePeriodMinutes != nil:
		return time.Duration(*t.GracePeriodMinutes) * time.Minute
	case t.RotateAfterHours != nil:
		return defaultTokenGracePeriod
	default:
		return 0
	}
}

// versionedTokenName is the forge name of t's token created at now.
func versionedTokenName(t *hyperv1.AccessToken, now time.Time) string {
	return t.Name + "-" + strconv.FormatInt(now.Unix(), 10)
}

// tokenCreated is when a versioned token of spec token name was created, by
// its forge name; false for the plain name.
func tokenCreated(forgeName, name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(forgeName, name)
	if !ok {
		return time.Time{}, false
	}
	m := tokenTimeSuffix.FindStringSubmatch(rest)
	if m == nil {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// tokenFamily returns the forge's tokens that belong to spec token name: the
// plain name and every versioned one, except names that are spec tokens of
// their own (other).
func tokenFamily(existing map[string]*g.AccessToken, name string, other map[string]bool) []*g.AccessToken {
	var family []*g.AccessToken
	for forgeName, tok := range existing {
		if other[forgeName] && forgeName != name {
			continue
		}
		if _, ok := tokenCreated(forgeName, name); ok || forgeName == name {
			family = append(family, tok)
		}
	}
	return family
}

// tokenPlan is what syncing one spec token does with the forge's tokens.
type tokenPlan struct {
	// keep is the token the Secret holds, kept as it is.
	keep *g.AccessToken
	// keepCreated is when keep was created, if its name says.
	keepCreated time.Time
	// revoke are tokens revoked before anything is created: replaced ones
	// whose grace period is over, all of them when the Secret is gone, and
	// one whose name the new token needs.
	revoke []int64
	// create is the forge name of a new token to create and write to the
	// Secret; empty to create none.
	create string
	// retire are tokens the new one replaces with no grace period, revoked
	// once the Secret holds the new one.
	retire []int64
	// wake is when the token needs syncing again, to rotate it or revoke a
	// replaced one; zero for never.
	wake time.Time
}

// planToken decides what to do with spec token t at now, given its family
// of tokens in the forge and the token its Secret holds.
//
// The Secret's token is current, and kept while its scopes and repositories
// match and it is younger than rotateAfterHours. A token it replaced stays
// for the grace period, measured from the current token's creation, which
// is when it was replaced. A deleted Secret means the token may have
// leaked, so every token goes at once. Tokens that aren't versioned keep
// the plain name and have no grace period.
func planToken(now time.Time, t *hyperv1.AccessToken, family []*g.AccessToken, held heldToken) tokenPlan {
	var plan tokenPlan
	grace := tokenGracePeriod(t)
	wakeAt := func(at time.Time) {
		if plan.wake.IsZero() || at.Before(plan.wake) {
			plan.wake = at
		}
	}

	var current *g.AccessToken
	if held.ok {
		for _, tok := range family {
			if tok.ID == held.id {
				current = tok
			}
		}
	}
	created, named := time.Time{}, false
	if current != nil {
		created, named = tokenCreated(current.Name, t.Name)
	}
	fresh := current != nil && sameSet(held.scopes, t.Scopes) && sameSet(held.repos, t.Repositories)
	if fresh && t.RotateAfterHours != nil {
		// A plain-named token's age is unknown, so turning rotation on
		// replaces it.
		fresh = named && now.Before(created.Add(time.Duration(*t.RotateAfterHours)*time.Hour))
	}

	if fresh {
		plan.keep, plan.keepCreated = current, created
		for _, tok := range family {
			if tok.ID == current.ID {
				continue
			}
			if !named || grace == 0 || !now.Before(created.Add(grace)) {
				plan.revoke = append(plan.revoke, tok.ID)
			} else {
				wakeAt(created.Add(grace))
			}
		}
		if t.RotateAfterHours != nil {
			wakeAt(created.Add(time.Duration(*t.RotateAfterHours) * time.Hour))
		}
		return plan
	}

	if !versionedToken(t) {
		plan.create = t.Name
	} else {
		plan.create = versionedTokenName(t, now)
	}
	for _, tok := range family {
		// Replaced tokens whose grace has run out since the current token
		// was created; the current one and any younger ones retire from now.
		retiring := held.ok && versionedToken(t) && tok.Name != plan.create &&
			(current == nil || tok.ID == current.ID || !named || now.Before(created.Add(grace)))
		switch {
		case !retiring:
			plan.revoke = append(plan.revoke, tok.ID)
		case grace == 0:
			plan.retire = append(plan.retire, tok.ID)
		default:
			wakeAt(now.Add(grace))
		}
	}
	if t.RotateAfterHours != nil {
		wakeAt(now.Add(time.Duration(*t.RotateAfterHours) * time.Hour))
	}
	return plan
}
