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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// proxySection is app.ini's egress proxy section. PROXY_ENABLED without a
// PROXY_URL makes the forge use Go's proxy from the environment for its own
// requests, so NO_PROXY applies to them too; git, which mirrors and
// migrations run, reads the same variables.
const proxySection = "proxy"

func proxyConfig(gitea *hyperv1.Forge) (string, bool) {
	if gitea.Spec.Proxy == nil {
		return "", false
	}
	return "PROXY_ENABLED=true", true
}

// proxyEnv is the environment that sends a container's outbound HTTP
// through spec.proxy, nil without one. Each variable is set in both cases:
// Go reads either, but curl, and so git, reads only http_proxy in lower
// case.
func proxyEnv(gitea *hyperv1.Forge, clusterDomain string) []corev1.EnvVar {
	p := gitea.Spec.Proxy
	if p == nil {
		return nil
	}
	var env []corev1.EnvVar
	add := func(name, value string) {
		if value == "" {
			return
		}
		env = append(env, corev1.EnvVar{Name: name, Value: value}, corev1.EnvVar{Name: strings.ToLower(name), Value: value})
	}
	add("HTTP_PROXY", p.HTTP)
	add("HTTPS_PROXY", p.HTTPS)
	add("NO_PROXY", noProxy(p, clusterDomain))
	return env
}

// noProxy lists the hosts reached directly: localhost, the cluster's
// Services by name, and the Kubernetes API, which anvil reaches by the IP
// the kubelet puts in KUBERNETES_SERVICE_HOST (expanded from the Service
// environment variables when the container starts), followed by
// spec.proxy.noProxy. The databases and caches aren't HTTP, so no proxy
// variable reaches them.
func noProxy(p *hyperv1.ProxySpec, clusterDomain string) string {
	hosts := []string{"localhost", "127.0.0.1", "::1", ".svc", "." + clusterDomain, "$(KUBERNETES_SERVICE_HOST)"}
	for _, h := range p.NoProxy {
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return strings.Join(hosts, ",")
}
