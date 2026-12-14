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

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// templateHashKey is a pod template annotation holding a hash of the template
// the operator rendered. Comparing hashes, rather than the live template the
// API server has filled defaults into, tells whether the operator's intent
// changed, e.g. a new image, rootless mode or scheduling settings.
const templateHashKey = "hyperspike.io/template-hash"

// configHashKey is a pod template annotation holding a hash of the config
// Secrets the pod mounts. Secret contents aren't part of the template, so
// without it a config change would never roll the pod.
const configHashKey = "hyperspike.io/config-hash"

// operatorAnnotationPrefix is the prefix of annotations the operator owns,
// which spec.podAnnotations and spec.serviceAccountAnnotations can't set.
const operatorAnnotationPrefix = "hyperspike.io/"

// configHash hashes the data of the given Secrets, in order.
func configHash(secrets ...map[string]string) string {
	// json.Marshal sorts map keys, so the encoding is stable.
	b, err := json.Marshal(secrets)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

// setTemplateHash records the hash of t in t's annotations.
func setTemplateHash(t *corev1.PodTemplateSpec) error {
	delete(t.Annotations, templateHashKey)
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	if t.Annotations == nil {
		t.Annotations = map[string]string{}
	}
	t.Annotations[templateHashKey] = hex.EncodeToString(sum[:])[:16]
	return nil
}

// templateChanged reports whether the desired template differs from the one
// the live object was last rendered from. Objects created before the hash
// existed count as changed, so they are brought up to date once.
func templateChanged(live, desired *corev1.PodTemplateSpec) bool {
	return live.Annotations[templateHashKey] != desired.Annotations[templateHashKey]
}

// nonRootID returns the UID and GID 1000 that the rootless Gitea and runner
// images run as.
func nonRootID() *int64 {
	id := int64(1000)
	return &id
}

// applyRestricted makes a pod meet the "restricted" Pod Security Standard:
// every container runs as UID 1000 with no privilege escalation, no
// capabilities and a read-only root filesystem. Writable paths must be
// volumes.
//
// On OpenShift the UID, GID and fsGroup are left unset: the restricted-v2 SCC
// rejects UID 1000 and assigns IDs from the namespace's range instead. The
// rootless Gitea image runs fine as an arbitrary UID: with no passwd entry,
// Gitea takes its user name from $USER (git), which matches RUN_USER.
func applyRestricted(pod *corev1.PodSpec, openShift bool) {
	pod.SecurityContext = &corev1.PodSecurityContext{
		RunAsUser:           nonRootID(),
		RunAsGroup:          nonRootID(),
		FSGroup:             nonRootID(),
		RunAsNonRoot:        new(true),
		FSGroupChangePolicy: new(corev1.FSGroupChangeOnRootMismatch),
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if openShift {
		pod.SecurityContext.RunAsUser = nil
		pod.SecurityContext.RunAsGroup = nil
		pod.SecurityContext.FSGroup = nil
		pod.SecurityContext.FSGroupChangePolicy = nil
	}
	for _, list := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
		for i := range list {
			list[i].SecurityContext = restrictedContainer()
		}
	}
}

// restrictedContainer is the security context applyRestricted gives each
// container.
func restrictedContainer() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             new(true),
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
	}
}

// reasonPodSpecInvalid is Ready's reason while the Gitea's extra volumes,
// mounts or containers collide with the operator's own.
const reasonPodSpecInvalid = "PodSpecInvalid"

// podSpecInvalid is a Gitea spec the pod can't be built from. It isn't
// retried: the Gitea waits for its spec to change.
type podSpecInvalid struct{ msg string }

func (e *podSpecInvalid) Error() string { return e.msg }

// applyExtras adds the Gitea spec's extra volumes, forge container mounts,
// and init and sidecar containers to the forge pod, after the operator's own
// and after applyRestricted, so their resources and any securityContext they
// set are their own. With rootless, a container without a securityContext
// gets the restricted one. claims are the StatefulSet's volumeClaimTemplate
// names, which the pod's volumes share a namespace with.
func applyExtras(gitea *hyperv1.Forge, pod *corev1.PodSpec, claims []string) error {
	spec := &gitea.Spec
	volumes := map[string]bool{}
	for _, c := range claims {
		volumes[c] = true
	}
	for _, v := range pod.Volumes {
		volumes[v.Name] = true
	}
	for _, v := range spec.ExtraVolumes {
		if volumes[v.Name] {
			return &podSpecInvalid{fmt.Sprintf("extraVolumes: the pod already has a volume named %q", v.Name)}
		}
		volumes[v.Name] = true
	}

	forge := containerNamed(pod.Containers, Gitea)
	if forge == nil {
		return fmt.Errorf("the pod has no %s container", Gitea)
	}
	paths := map[string]bool{}
	for _, m := range forge.VolumeMounts {
		paths[path.Clean(m.MountPath)] = true
	}
	for _, m := range spec.ExtraVolumeMounts {
		if !volumes[m.Name] {
			return &podSpecInvalid{fmt.Sprintf("extraVolumeMounts: the pod has no volume named %q", m.Name)}
		}
		p := path.Clean(m.MountPath)
		if paths[p] {
			return &podSpecInvalid{fmt.Sprintf("extraVolumeMounts: the forge container already mounts something at %s", p)}
		}
		paths[p] = true
	}

	names := map[string]bool{}
	for _, list := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
		for _, c := range list {
			names[c.Name] = true
		}
	}
	extra := func(field string, list []corev1.Container) ([]corev1.Container, error) {
		out := make([]corev1.Container, 0, len(list))
		for _, c := range list {
			if names[c.Name] {
				return nil, &podSpecInvalid{fmt.Sprintf("%s: the pod already has a container named %q", field, c.Name)}
			}
			names[c.Name] = true
			c = *c.DeepCopy()
			if spec.Rootless && c.SecurityContext == nil {
				c.SecurityContext = restrictedContainer()
			}
			out = append(out, c)
		}
		return out, nil
	}
	inits, err := extra("extraInitContainers", spec.ExtraInitContainers)
	if err != nil {
		return err
	}
	sidecars, err := extra("extraContainers", spec.ExtraContainers)
	if err != nil {
		return err
	}

	for _, v := range spec.ExtraVolumes {
		pod.Volumes = append(pod.Volumes, *v.DeepCopy())
	}
	forge.VolumeMounts = append(forge.VolumeMounts, spec.ExtraVolumeMounts...)
	pod.InitContainers = append(pod.InitContainers, inits...)
	pod.Containers = append(pod.Containers, sidecars...)
	return nil
}

// applyPodOptions copies the Gitea spec's pod metadata, image pull Secrets and
// container resources onto the forge pod template. selector is the labels the
// StatefulSet selects the pod by; they win over spec.podLabels. It runs
// before the config and template hashes are recorded, so those win over
// spec.podAnnotations, whose keys under hyperspike.io/ are dropped.
func applyPodOptions(gitea *hyperv1.Forge, t *corev1.PodTemplateSpec, selector map[string]string) {
	t.Labels = maps.Clone(gitea.Spec.PodLabels)
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	maps.Copy(t.Labels, selector)
	t.Annotations = map[string]string{}
	for k, v := range gitea.Spec.PodAnnotations {
		// Annotations under hyperspike.io/ are the operator's.
		if !strings.HasPrefix(k, operatorAnnotationPrefix) {
			t.Annotations[k] = v
		}
	}
	t.Spec.ImagePullSecrets = gitea.Spec.ImagePullSecrets
	for _, list := range [][]corev1.Container{t.Spec.InitContainers, t.Spec.Containers} {
		for i := range list {
			// The forge's binary runs in the forge container and migrate;
			// every other container runs anvil's image.
			res := gitea.Spec.AnvilResources
			if list[i].Name == Gitea || list[i].Name == migrateContainer {
				res = gitea.Spec.Resources
			}
			if res != nil {
				list[i].Resources = *res.DeepCopy()
			}
		}
	}
}

// statefulSetPodName names a StatefulSet's pod for one replica.
func statefulSetPodName(sts string, ordinal int) string {
	return sts + "-" + strconv.Itoa(ordinal)
}
