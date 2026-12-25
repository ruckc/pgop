package controller

import (
	"context"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// tokenRolloutWait is how long the removal of the ServiceAccount token waits
// for the previous Cluster's rollout before moving on anyway, so one Cluster
// whose pods never get ready does not hold up the others for good.
const tokenRolloutWait = 15 * time.Minute

// tokenRolloutRecheck is how often a Cluster waiting for its turn is
// reconciled again.
const tokenRolloutRecheck = 30 * time.Second

// tokenRollout serialises the one-off rollout that removes the
// ServiceAccount token from StatefulSets created before v1.8.0: on its own,
// that change restarts one Cluster at a time, each once the previous one's
// pods are all updated and ready. The state is in memory (one operator
// leader); after an operator restart the next Cluster goes at once. It
// relies on one reconcile worker (MaxConcurrentReconciles 1, the default):
// with more, a grant whose Update has not landed yet would make the previous
// StatefulSet look rolled out, and two Clusters could restart at once.
type tokenRollout struct {
	mu   sync.Mutex
	last types.NamespacedName
	at   time.Time
}

// mayRemoveToken reports whether the StatefulSet sts may now roll out the
// token removal on its own, and if so records it as the one rolling out.
func (r *ClusterReconciler) mayRemoveToken(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
	t := &r.tokenRollout
	t.mu.Lock()
	defer t.mu.Unlock()
	key := client.ObjectKeyFromObject(sts)
	now := r.now()
	if t.last.Name != "" && t.last != key && now.Sub(t.at) < tokenRolloutWait {
		var reader client.Reader = r.Client
		if r.APIReader != nil {
			reader = r.APIReader
		}
		prev := &appsv1.StatefulSet{}
		err := reader.Get(ctx, t.last, prev)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return false, err
		case !rolledOut(prev):
			logf.FromContext(ctx).Info("Waiting for another Cluster's rollout before removing the ServiceAccount token",
				"waitingFor", t.last.String())
			return false, nil
		}
	}
	t.last, t.at = key, now
	return true, nil
}

// rolledOut reports whether every pod of the StatefulSet runs its current
// template and is ready. pgop never sets an update strategy: a StatefulSet
// someone switched to OnDelete or partitioned never looks rolled out, and
// the next Cluster waits tokenRolloutWait.
func rolledOut(sts *appsv1.StatefulSet) bool {
	replicas := int32(1)
	if sts.Spec.Replicas != nil {
		replicas = *sts.Spec.Replicas
	}
	s := sts.Status
	return s.ObservedGeneration >= sts.Generation &&
		s.UpdateRevision == s.CurrentRevision &&
		s.UpdatedReplicas == replicas && s.ReadyReplicas == replicas
}

// removeToken sets automountServiceAccountToken: false on the pod template
// of sts: nothing in the pod uses the Kubernetes API. StatefulSets created
// before v1.8.0 get the change once, a rolling restart. Along with another
// change of the template (templateBefore is the template before this
// reconcile) it costs nothing extra; on its own it waits for its turn (see
// mayRemoveToken) and sets *waiting meanwhile. It reports whether it changed
// the template.
func (r *ClusterReconciler) removeToken(ctx context.Context, sts *appsv1.StatefulSet,
	templateBefore *corev1.PodTemplateSpec, waiting *bool) (bool, error) {
	if t := sts.Spec.Template.Spec.AutomountServiceAccountToken; t != nil && !*t {
		return false, nil
	}
	if apiequality.Semantic.DeepEqual(templateBefore, &sts.Spec.Template) {
		may, err := r.mayRemoveToken(ctx, sts)
		if err != nil || !may {
			*waiting = err == nil
			return false, err
		}
	}
	sts.Spec.Template.Spec.AutomountServiceAccountToken = new(false)
	return true, nil
}

// tokenRecheck is when a Cluster waiting for its turn to lose the token is
// reconciled again (0: not waiting).
func tokenRecheck(waiting bool) time.Duration {
	if waiting {
		return tokenRolloutRecheck
	}
	return 0
}

// dropToken sets automountServiceAccountToken: false on a pod template that
// is changed anyway (a restart patch), so the token removal rides along
// instead of costing a second restart later.
func dropToken(spec *corev1.PodSpec) {
	spec.AutomountServiceAccountToken = new(false)
}
