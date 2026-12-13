/*
Copyright 2024.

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

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// forgeName is the Forge each flavour creates, in its own namespace.
const forgeName = "e2e"

// The operator's resources by their full names, so kubectl can't confuse
// them with another CRD of the same kind on the cluster.
const (
	forges   = "forges.hyperspike.io"
	users    = "users.hyperspike.io"
	orgs     = "orgs.hyperspike.io"
	repos    = "repos.hyperspike.io"
	auths    = "auths.hyperspike.io"
	forgeObj = forges + "/" + forgeName
	authObj  = auths + "/github"
)

// forgejoImage is the Forgejo the suite runs, the one ../../gitea.yaml uses
// unless E2E_FORGEJO_IMAGE overrides it.
const forgejoImage = "codeberg.org/forgejo/forgejo:17.0.3"

// slimForge is the smallest useful Forge: the forge pod (forge and anvil),
// Zalando Postgres and the operator, three pods and four containers. No
// Valkey, TLS, Prometheus, Ingress or NetworkPolicies, so the cluster needs
// only the Postgres operator make minikube installs.
func slimForge(image string) string {
	m := fmt.Sprintf(`apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: %s
spec:
  valkey: false
  tls: false
  prometheus: false
`, forgeName)
	if image != "" {
		m += "  image: " + image + "\n"
	}
	return m
}

// resources are the User, Org, Repo and their Secret, adapted from
// config/samples.
const resources = `apiVersion: v1
kind: Secret
metadata:
  name: demo-password
type: Opaque
stringData:
  password: e2e-Passw0rd!
---
apiVersion: hyperspike.io/v1
kind: User
metadata:
  name: demo
spec:
  email: demo@e2e.local
  password:
    name: demo-password
    key: password
  tokens:
  - name: ci
    scopes: [read:repository]
  instance:
    name: e2e
---
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: e2e-org
spec:
  description: e2e test org
  instance:
    name: e2e
  teams:
  - name: maintainers
    permission: write
    includeAllRepos: true
    members: [demo]
---
apiVersion: hyperspike.io/v1
kind: Repo
metadata:
  name: e2e-repo
spec:
  private: true
  auto_init: true
  org:
    name: e2e-org
`

// auth is a GitHub login source: a built-in provider, so the forge doesn't
// fetch a discovery document at startup and the cluster needs no network
// access to an identity provider.
func auth(scopes string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: e2e-oauth
type: Opaque
stringData:
  client-id: e2e-client
  client-secret: e2e-secret
---
apiVersion: hyperspike.io/v1
kind: Auth
metadata:
  name: github
spec:
  provider: github
  clientID:
    name: e2e-oauth
    key: client-id
  clientSecret:
    name: e2e-oauth
    key: client-secret
  scopes: [%s]
  instance:
    name: e2e
`, scopes)
}

var _ = Describe("Gitea", Ordered, Label("gitea"), func() {
	forgeSpecs("e2e-gitea", os.Getenv("E2E_GITEA_IMAGE"))
})

var _ = Describe("Forgejo", Ordered, Label("forgejo"), func() {
	img := os.Getenv("E2E_FORGEJO_IMAGE")
	if img == "" {
		img = forgejoImage
	}
	forgeSpecs("e2e-forgejo", img)
})

// forgeSpecs runs a forge from start to finish in its own namespace: it comes
// up, the admin and a managed user can sign in, the User, Org and Repo
// controllers create what they describe, and anvil adds a login source and
// restarts the forge when the source's settings change.
func forgeSpecs(ns, image string) {
	var base string
	var stopForward func()

	BeforeAll(func() {
		// A namespace left by E2E_KEEP or a failed run goes the way AfterAll
		// removes one: the managed resources first, while their forge can
		// still answer their finalizers.
		if _, err := kubectl("get", "namespace", ns); err == nil {
			cleanup(ns)
		}
		_, err := kubectl("create", "namespace", ns)
		Expect(err).NotTo(HaveOccurred(), "namespace %s is still there; is it stuck terminating?", ns)
	})

	AfterAll(func() {
		if stopForward != nil {
			stopForward()
		}
		if keep() {
			_, _ = fmt.Fprintf(GinkgoWriter, "E2E_KEEP is set: leaving namespace %s\n", ns)
			return
		}
		cleanup(ns)
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			dumpNamespace(ns)
		}
	})

	It("becomes Ready", func() {
		Expect(apply(ns, slimForge(image))).To(Succeed())
		Expect(waitReady(ns, forgeObj, 15*time.Minute)).To(Succeed())

		By("running the forge and anvil in one pod")
		containers, err := jsonpath(ns, "pod/"+forgeName+"-0", ".spec.containers[*].name")
		Expect(err).NotTo(HaveOccurred())
		Expect(containers).To(ContainSubstring("anvil"))
	})

	It("lets the admin sign in to the API", func() {
		var err error
		base, stopForward, err = portForward(ns, forgeName, 80)
		Expect(err).NotTo(HaveOccurred())

		user, err := secretValue(ns, forgeName+"-admin", "username")
		Expect(err).NotTo(HaveOccurred())
		password, err := secretValue(ns, forgeName+"-admin", "password")
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			code, body, err := getAs(base, "/api/v1/user", user, password)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(Equal(http.StatusOK), body)
			g.Expect(body).To(ContainSubstring(`"is_admin":true`))
		}, 2*time.Minute, 5*time.Second).Should(Succeed())
	})

	It("creates a User, Org and Repo", func() {
		Expect(apply(ns, resources)).To(Succeed())
		for _, obj := range []string{users + "/demo", orgs + "/e2e-org", repos + "/e2e-repo"} {
			Expect(waitReady(ns, obj, 5*time.Minute)).To(Succeed(), obj)
		}

		By("signing in as the managed user")
		Eventually(func(g Gomega) {
			code, body, err := getAs(base, "/api/v1/user", "demo", "e2e-Passw0rd!")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(Equal(http.StatusOK), body)
			g.Expect(body).To(ContainSubstring(`"login":"demo"`))
		}, time.Minute, 5*time.Second).Should(Succeed())

		By("seeing the org's repository through the team")
		Eventually(func(g Gomega) {
			code, body, err := getAs(base, "/api/v1/repos/e2e-org/e2e-repo", "demo", "e2e-Passw0rd!")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(code).To(Equal(http.StatusOK), body)
		}, time.Minute, 5*time.Second).Should(Succeed())

		By("writing the user's token to a Secret")
		token, err := secretValue(ns, "demo-ci-token", "token")
		Expect(err).NotTo(HaveOccurred())
		Expect(token).NotTo(BeEmpty())
	})

	It("adds a login source through anvil and restarts the forge when it changes", func() {
		Expect(apply(ns, auth("read:user"))).To(Succeed())
		Expect(waitReady(ns, authObj, 5*time.Minute)).To(Succeed())
		id, err := jsonpath(ns, authObj, ".status.sourceID")
		Expect(err).NotTo(HaveOccurred())
		Expect(id).NotTo(BeEmpty())

		uid, err := jsonpath(ns, "pod/"+forgeName+"-0", ".metadata.uid")
		Expect(err).NotTo(HaveOccurred())

		By("changing the scopes, which the forge only reads at startup")
		Expect(apply(ns, auth("read:user, user:email"))).To(Succeed())
		Eventually(func() string {
			now, _ := jsonpath(ns, "pod/"+forgeName+"-0", ".metadata.uid")
			return now
		}, 5*time.Minute, 5*time.Second).ShouldNot(Or(Equal(uid), BeEmpty()))

		// The Forge's Ready condition can still be the old pod's, so wait on
		// the new pod itself before trusting it.
		Expect(waitReady(ns, "pod/"+forgeName+"-0", 10*time.Minute)).To(Succeed())
		Expect(waitReady(ns, forgeObj, 5*time.Minute)).To(Succeed())
		Expect(waitReady(ns, authObj, 5*time.Minute)).To(Succeed())
		Eventually(func() string {
			s, _ := jsonpath(ns, authObj, `.status.conditions[?(@.type=="RestartPending")].status`)
			return s
		}, 5*time.Minute, 5*time.Second).Should(BeEmpty())
	})
}
