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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// applyImagePull applies the Cluster's spec.imagePullSecrets to a pod spec pgop
// writes for it, and spec.imagePullPolicy to its containers and init
// containers: all of them when images is empty (the PostgreSQL pods, whose
// containers all run the Cluster's image or pgop's Postgres+pgBackRest image
// that replaces it), else those running one of images (the Jobs, whose S3
// tools come from elsewhere). Unset, both leave the pod spec as it is, so
// templates of existing Clusters do not change.
func applyImagePull(cluster *postgresv1alpha1.Cluster, spec *corev1.PodSpec, images ...string) {
	if len(cluster.Spec.ImagePullSecrets) > 0 {
		spec.ImagePullSecrets = slices.Clone(cluster.Spec.ImagePullSecrets)
	}
	policy := cluster.Spec.ImagePullPolicy
	if policy == "" {
		return
	}
	for _, list := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range list {
			if len(images) == 0 || slices.Contains(images, list[i].Image) {
				list[i].ImagePullPolicy = policy
			}
		}
	}
}

// applyImagePullToContainers is applyImagePull for the containers of the
// StatefulSet (the pod-level pull secrets are set and converged with the
// rest of the pod spec).
func applyImagePullToContainers(cluster *postgresv1alpha1.Cluster, initContainers, containers []corev1.Container) {
	applyImagePull(cluster, &corev1.PodSpec{InitContainers: initContainers, Containers: containers})
}

// convergeImagePullPolicy records on the StatefulSet the pull policy pgop
// applied to its containers (spec.imagePullPolicy; convergeContainer sets
// it), and once the field is removed resets the containers to the API
// server's default for their image and drops the record. Without the record
// pgop never touches a container's pull policy: a policy that someone else
// set, or that the API server defaulted for an earlier image, stays, so
// installing pgop restarts no Cluster. Returns whether the StatefulSet
// changed.
func convergeImagePullPolicy(sts *appsv1.StatefulSet, policy corev1.PullPolicy) bool {
	applied, recorded := sts.Annotations[AnnotationImagePullPolicy]
	if policy != "" {
		if applied == string(policy) {
			return false
		}
		if sts.Annotations == nil {
			sts.Annotations = map[string]string{}
		}
		sts.Annotations[AnnotationImagePullPolicy] = string(policy)
		return true
	}
	if !recorded {
		return false
	}
	spec := &sts.Spec.Template.Spec
	for _, list := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range list {
			list[i].ImagePullPolicy = defaultPullPolicy(list[i].Image)
		}
	}
	delete(sts.Annotations, AnnotationImagePullPolicy)
	return true
}

// defaultPullPolicy is the imagePullPolicy the API server gives a container
// of image that sets none: Always for the tag "latest", or for no tag and no
// digest; IfNotPresent otherwise, also for a reference it cannot parse (such
// as one with an upper-case repository, which no pod can run anyway).
func defaultPullPolicy(image string) corev1.PullPolicy {
	ref, _, hasDigest := strings.Cut(image, "@")
	repo, tag := ref, ""
	if colon := strings.LastIndex(ref, ":"); colon >= 0 && colon > strings.LastIndex(ref, "/") {
		repo, tag = ref[:colon], ref[colon+1:]
	}
	// The registry host may be upper case; the repository path may not.
	if slash := strings.Index(repo, "/"); slash >= 0 && strings.ToLower(repo[slash:]) != repo[slash:] ||
		slash < 0 && strings.ToLower(repo) != repo {
		return corev1.PullIfNotPresent
	}
	if tag == "latest" || (tag == "" && !hasDigest) {
		return corev1.PullAlways
	}
	return corev1.PullIfNotPresent
}
