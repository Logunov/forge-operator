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
	corev1 "k8s.io/api/core/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	// issuerCAVolume holds only the ca.crt of the forge's TLS Secret. The
	// Secret itself is mounted at /certs too, but trusting that directory
	// would trust the forge's own certificate as a root.
	issuerCAVolume = "issuer-ca"
	issuerCADir    = "/etc/forge/issuer-ca"
	caCrtKey       = "ca.crt"
)

// applyIssuerTrust, with spec.trustCertIssuer, mounts the CA of the forge's
// TLS certificate into the forge container and adds it to the CAs Go
// trusts. SSL_CERT_DIR replaces the directories searched, while the system
// bundle file is still read, so public CAs stay trusted. The key is
// optional: an issuer that doesn't set ca.crt leaves the directory empty
// rather than the pod unable to start.
func applyIssuerTrust(gitea *hyperv1.Forge, pod *corev1.PodSpec) {
	if !gitea.Spec.TLS || !gitea.Spec.TrustCertIssuer {
		return
	}
	optional := true
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: issuerCAVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: gitea.Name + "-tls",
			Items:      []corev1.KeyToPath{{Key: caCrtKey, Path: caCrtKey}},
			Optional:   &optional,
		}},
	})
	forge := containerNamed(pod.Containers, Gitea)
	if forge == nil {
		return
	}
	forge.VolumeMounts = append(forge.VolumeMounts, corev1.VolumeMount{Name: issuerCAVolume, MountPath: issuerCADir, ReadOnly: true})
	forge.Env = append(forge.Env, corev1.EnvVar{Name: "SSL_CERT_DIR", Value: "/etc/ssl/certs:" + issuerCADir})
}
