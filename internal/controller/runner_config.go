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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	runnerConfigKey  = "config.yaml"
	runnerConfigDir  = "/config"
	runnerConfigVol  = "runner-config"
	runnerConfigHash = "hyperspike.io/runner-config-hash"
)

func runnerConfigName(runner *hyperv1.Runner) string {
	return runner.Name + "-config"
}

// runnerConfigFile is the part of gitea-runner's config.yaml the operator
// writes. gitea-runner fills in defaults for whatever is left out.
type runnerConfigFile struct {
	Runner     runnerConfigSection     `json:"runner"`
	Cache      *runnerConfigCache      `json:"cache,omitempty"`
	Container  *runnerConfigContainers `json:"container,omitempty"`
	Kubernetes *runnerConfigKubernetes `json:"kubernetes,omitempty"`
}

type runnerConfigSection struct {
	Capacity *int32 `json:"capacity,omitempty"`
	Timeout  string `json:"timeout,omitempty"`
	// ShutdownTimeout is how long gitea-runner, on SIGTERM, waits for its
	// running jobs before cancelling them. It stops fetching new jobs
	// either way.
	ShutdownTimeout string `json:"shutdown_timeout"`
	// Labels in config.yaml take precedence over the ones registered in
	// .runner, and gitea-runner declares them to the forge each time it
	// starts, so a change needs no new registration.
	Labels []string `json:"labels,omitempty"`
}

type runnerConfigCache struct {
	Enabled *bool  `json:"enabled,omitempty"`
	Dir     string `json:"dir,omitempty"`
	Host    string `json:"host,omitempty"`
	Port    *int32 `json:"port,omitempty"`
}

type runnerConfigContainers struct {
	Network string `json:"network,omitempty"`
}

// runnerConfigKubernetes configures gitea-runner's Kubernetes backend.
type runnerConfigKubernetes struct {
	// PodTemplate is merged under every job pod the runner starts,
	// metadata included; the runner's own labels win over its labels.
	PodTemplate map[string]any `json:"pod_template,omitempty"`
}

// Labels on the job pods of a Kubernetes-backend Runner. They aren't
// labels(runner.Name): that set is the runner StatefulSet's selector, and
// a StatefulSet adopts orphan pods that match it.
const (
	// runnerNameLabel names the Runner whose runner started the job pod.
	runnerNameLabel = "hyperspike.io/runner"
	// runnerJobLabel marks a pod as a job pod rather than a runner pod.
	runnerJobLabel = "hyperspike.io/runner-job"
)

// labelTrue is the value of a label that marks an object as something.
const labelTrue = "true"

// runnerJobPodLabels are the labels of a Kubernetes-backend Runner's job
// pods. roleLabel lets them reach the forge's HTTP and SSH ports, which the
// forge's NetworkPolicy admits, with forgeLabels, from the namespaces of
// its Runners, as it does the runner pods that check code out for the
// Docker backend.
func runnerJobPodLabels(runner *hyperv1.Runner, forge types.NamespacedName) map[string]any {
	l := map[string]any{
		roleLabel:       roleRunner,
		runnerNameLabel: runner.Name,
		runnerJobLabel:  labelTrue,
	}
	for k, v := range forgeLabels(forge) {
		l[k] = v
	}
	return l
}

// defaultRunnerShutdownMinutes is how long a stopping runner lets its jobs
// finish when spec.config doesn't say. gitea-runner's own default, 0s,
// cancels them, so every scale-down, roll and node drain failed CI.
const defaultRunnerShutdownMinutes = 60

// runnerShutdownTimeout is how long a stopping runner pod waits for its
// running jobs.
func runnerShutdownTimeout(runner *hyperv1.Runner) time.Duration {
	minutes := int32(defaultRunnerShutdownMinutes)
	if cfg := runner.Spec.Config; cfg != nil && cfg.ShutdownTimeoutMinutes != nil {
		minutes = *cfg.ShutdownTimeoutMinutes
	}
	return time.Duration(minutes) * time.Minute
}

// runnerGracePeriod is the runner pods' termination grace period: the
// shutdown timeout plus a minute for gitea-runner to cancel what is left and
// report it to the forge before the kubelet kills it.
func runnerGracePeriod(runner *hyperv1.Runner) int64 {
	return int64((runnerShutdownTimeout(runner) + time.Minute).Seconds())
}

// runnerEnvReference is what gitea-runner expands in config values: ${NAME}
// with NAME an identifier. Anything else, such as ${X:-d} or ${{, it leaves
// as written, along with the $ an escape would add.
var runnerEnvReference = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

// literal escapes v for gitea-runner's config, which expands ${NAME} from
// its environment and fails to load when NAME is unset; $${NAME} is a
// literal ${NAME}.
func literal(v string) string {
	return runnerEnvReference.ReplaceAllStringFunc(v, func(ref string) string { return "$" + ref })
}

// runnerConfigYAML renders gitea-runner's config.yaml from spec.labels and
// spec.config. It is always written, since gitea-runner's default
// shutdown_timeout cancels running jobs.
//
// forgejo renders it for forgejo-runner, which doesn't expand ${NAME}, so
// nothing is escaped.
func runnerConfigYAML(runner *hyperv1.Runner, forge types.NamespacedName, forgejo bool) (string, error) {
	literal := literal
	if forgejo {
		literal = func(v string) string { return v }
	}
	cfg := runner.Spec.Config
	labels := make([]string, len(runner.Spec.Labels))
	for i, l := range runner.Spec.Labels {
		labels[i] = literal(l)
	}
	if len(labels) == 0 {
		labels = nil
	}
	out := runnerConfigFile{Runner: runnerConfigSection{
		Labels:          labels,
		ShutdownTimeout: runnerShutdownTimeout(runner).String(),
	}}
	if cfg != nil {
		out.Runner.Capacity = cfg.Capacity
		if cfg.TimeoutMinutes != nil {
			out.Runner.Timeout = (time.Duration(*cfg.TimeoutMinutes) * time.Minute).String()
		}
		if c := cfg.Cache; c != nil {
			out.Cache = &runnerConfigCache{Enabled: c.Enabled, Dir: literal(c.Dir), Host: literal(c.Host), Port: c.Port}
		}
		if cfg.Network != "" {
			out.Container = &runnerConfigContainers{Network: literal(cfg.Network)}
		}
	}
	// forgejo-runner has no Kubernetes backend; Forgejo's Kubernetes-backend
	// Runners are Persistent, and run gitea-runner.
	if kubernetesBackend(runner) && !forgejo {
		tmpl := map[string]any{"metadata": map[string]any{"labels": runnerJobPodLabels(runner, forge)}}
		if runner.Spec.Agent != nil {
			tmpl["spec"] = agentPodTemplate(runner)
		}
		out.Kubernetes = &runnerConfigKubernetes{PodTemplate: tmpl}
	}
	if runner.Spec.Agent != nil {
		out.Runner.Timeout = (time.Duration(agentJobTimeoutMinutes(runner)) * time.Minute).String()
		// The egress policy names the cache server's port, so it can't be
		// the random one gitea-runner picks.
		if agentCacheOn(runner) {
			if out.Cache == nil {
				out.Cache = &runnerConfigCache{}
			}
			out.Cache.Port = new(agentCachePortOf(runner))
		}
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// applyRunnerConfig mounts config.yaml into the runner container, points
// gitea-runner at it, and stamps its hash on the pod template so a change
// rolls the pods.
func applyRunnerConfig(runner *hyperv1.Runner, tmpl *corev1.PodTemplateSpec, forge types.NamespacedName, forgejo bool) error {
	cfg, err := runnerConfigYAML(runner, forge, forgejo)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(cfg))
	if tmpl.Annotations == nil {
		tmpl.Annotations = map[string]string{}
	}
	tmpl.Annotations[runnerConfigHash] = hex.EncodeToString(sum[:8])
	pod := &tmpl.Spec
	pod.Volumes = append(pod.Volumes, corev1.Volume{
		Name: runnerConfigVol,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: runnerConfigName(runner)},
			},
		},
	})
	c := &pod.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: runnerConfigVol, MountPath: runnerConfigDir, ReadOnly: true})
	// The images' run.sh passes CONFIG_FILE to both register and daemon.
	c.Env = append(c.Env, corev1.EnvVar{Name: "CONFIG_FILE", Value: runnerConfigDir + "/" + runnerConfigKey})
	return nil
}

// upsertRunnerConfig writes the ConfigMap holding config.yaml. It runs
// before the StatefulSet is updated, so the pods never mount a ConfigMap
// that doesn't exist yet.
func (r *RunnerReconciler) upsertRunnerConfig(ctx context.Context, runner *hyperv1.Runner,
	forge types.NamespacedName, forgejo bool) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: runnerConfigName(runner), Namespace: runner.Namespace}}
	cfg, err := runnerConfigYAML(runner, forge, forgejo)
	if err != nil {
		return err
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = labels(runner.Name)
		cm.Data = map[string]string{runnerConfigKey: cfg}
		return controllerutil.SetControllerReference(runner, cm, r.Scheme)
	})
	return err
}

// runnerRolledOut reports whether every pod of the Runner's StatefulSet runs
// its current template; true when there is no StatefulSet.
func (r *RunnerReconciler) runnerRolledOut(ctx context.Context, runner *hyperv1.Runner) (bool, error) {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Name: runner.Name, Namespace: runner.Namespace}, sts); err != nil {
		return errors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	return statefulSetRolledOut(sts), nil
}

// statefulSetRolledOut reports whether every pod of sts runs its current
// template.
func statefulSetRolledOut(sts *appsv1.StatefulSet) bool {
	st := sts.Status
	replicas := int32(1)
	if sts.Spec.Replicas != nil {
		replicas = *sts.Spec.Replicas
	}
	return st.ObservedGeneration >= sts.Generation &&
		st.UpdateRevision != "" && st.CurrentRevision == st.UpdateRevision &&
		st.UpdatedReplicas >= replicas
}

// applyRunnerResources sets spec.resources on the runner container and
// spec.daemonResources on the Docker daemon sidecar, when there is one.
func applyRunnerResources(runner *hyperv1.Runner, pod *corev1.PodSpec) {
	if runner.Spec.Resources != nil {
		for i := range pod.Containers {
			if pod.Containers[i].Name == "runner" {
				pod.Containers[i].Resources = *runner.Spec.Resources.DeepCopy()
			}
		}
	}
	if runner.Spec.DaemonResources != nil {
		for i := range pod.InitContainers {
			if pod.InitContainers[i].Name == "daemon" {
				pod.InitContainers[i].Resources = *runner.Spec.DaemonResources.DeepCopy()
			}
		}
	}
}
