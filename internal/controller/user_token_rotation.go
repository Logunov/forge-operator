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

// replacedAt is when tok was replaced: when the next of spec token name's
// versioned tokens after it was created. A plain-named token predates every
// versioned one. False when no token in family replaced it.
func replacedAt(tok *g.AccessToken, family []*g.AccessToken, name string) (time.Time, bool) {
	created, named := tokenCreated(tok.Name, name)
	var at time.Time
	for _, other := range family {
		c, ok := tokenCreated(other.Name, name)
		if !ok || (named && !c.After(created)) {
			continue
		}
		if at.IsZero() || c.Before(at) {
			at = c
		}
	}
	return at, !at.IsZero()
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
// for the grace period, measured from when that token was replaced: the
// creation of the next token after it. A deleted Secret means the token may have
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
			at, replaced := replacedAt(tok, family, t.Name)
			if !named || grace == 0 || !replaced || !now.Before(at.Add(grace)) {
				plan.revoke = append(plan.revoke, tok.ID)
			} else {
				wakeAt(at.Add(grace))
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
	plan.replace(now, t, family, held, current, named, wakeAt)
	if t.RotateAfterHours != nil {
		wakeAt(now.Add(time.Duration(*t.RotateAfterHours) * time.Hour))
	}
	return plan
}

// replace plans what becomes of t's tokens in family when a new one,
// plan.create, replaces the Secret's token, current (nil when the forge
// doesn't have it; named when its name records its creation). The current
// token, and any younger ones, are replaced now. An older one was replaced
// by the next token after it, and keeps only what is left of its own grace
// period. A deleted Secret, or a token that isn't versioned, has none.
func (plan *tokenPlan) replace(now time.Time, t *hyperv1.AccessToken, family []*g.AccessToken, held heldToken,
	current *g.AccessToken, named bool, wakeAt func(time.Time)) {
	grace := tokenGracePeriod(t)
	for _, tok := range family {
		if !held.ok || !versionedToken(t) || tok.Name == plan.create {
			plan.revoke = append(plan.revoke, tok.ID)
			continue
		}
		until := now.Add(grace)
		replacedNow := current == nil || tok.ID == current.ID || !named
		if !replacedNow {
			if at, ok := replacedAt(tok, family, t.Name); ok {
				until = at.Add(grace)
			}
		}
		switch {
		case !replacedNow && !now.Before(until):
			plan.revoke = append(plan.revoke, tok.ID)
		case grace == 0:
			plan.retire = append(plan.retire, tok.ID)
		default:
			wakeAt(until)
		}
	}
}
