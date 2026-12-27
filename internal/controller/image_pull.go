/*
Copyright 2026.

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

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// applyImagePull applies the Cluster's spec.imagePullSecrets to a pod spec pgop
// writes for it, and spec.imagePullPolicy to every container and init
// container of that spec that runs image (the Cluster's image). Unset, both
// leave the pod spec as it is, so templates of existing Clusters do not
// change.
func applyImagePull(cluster *postgresv1alpha1.Cluster, spec *corev1.PodSpec, image string) {
	if len(cluster.Spec.ImagePullSecrets) > 0 {
		spec.ImagePullSecrets = slices.Clone(cluster.Spec.ImagePullSecrets)
	}
	policy := cluster.Spec.ImagePullPolicy
	if policy == "" {
		return
	}
	for _, list := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range list {
			if list[i].Image == image {
				list[i].ImagePullPolicy = policy
			}
		}
	}
}

// applyImagePullToContainers is applyImagePull for the containers of a
// StatefulSet before they are converged (the pod-level pull secrets are
// converged separately).
func applyImagePullToContainers(cluster *postgresv1alpha1.Cluster, initContainers, containers []corev1.Container) {
	applyImagePull(cluster, &corev1.PodSpec{InitContainers: initContainers, Containers: containers}, effectiveImage(cluster))
}

// defaultPullPolicy is the imagePullPolicy the API server gives a container
// of image that sets none: Always for the tag "latest" or no tag and no
// digest, IfNotPresent otherwise.
func defaultPullPolicy(image string) corev1.PullPolicy {
	ref, _, hasDigest := strings.Cut(image, "@")
	tag := ""
	if colon := strings.LastIndex(ref, ":"); colon >= 0 && colon > strings.LastIndex(ref, "/") {
		tag = ref[colon+1:]
	}
	if tag == "latest" || (tag == "" && !hasDigest) {
		return corev1.PullAlways
	}
	return corev1.PullIfNotPresent
}
