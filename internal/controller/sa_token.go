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

// tokenRolloutWait is how long the rollout of an operator upgrade's template
// changes (see rollOutUpgrade) waits for the previous Cluster's rollout before
// moving on anyway, so one Cluster whose pods never get ready does not hold
// up the others for good.
const tokenRolloutWait = 15 * time.Minute

// tokenRolloutRecheck is how often a Cluster waiting for its turn is
// reconciled again.
const tokenRolloutRecheck = 30 * time.Second

// tokenRollout serialises the rollout of an operator upgrade's template
// changes (see rollOutUpgrade): on their own, they restart one Cluster at a
// time, each once the previous one's pods are all updated and ready. The state is in memory (one operator
// leader); after an operator restart the next Cluster goes at once. It
// relies on one reconcile worker (MaxConcurrentReconciles 1, the default):
// with more, a grant whose Update has not landed yet would make the previous
// StatefulSet look rolled out, and two Clusters could restart at once.
type tokenRollout struct {
	mu   sync.Mutex
	last types.NamespacedName
	at   time.Time
}

// mayRollOut reports whether the StatefulSet sts may now roll out the
// upgrade's template changes on their own, and if so records it as the one
// rolling out.
func (r *ClusterReconciler) mayRollOut(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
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
			logf.FromContext(ctx).Info("Waiting for another Cluster's rollout before rolling out the operator upgrade",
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

// rollOutUpgrade sets automountServiceAccountToken: false on the pod
// template of sts (nothing in the pod uses the Kubernetes API) and decides
// when the template changes an operator upgrade makes to every Cluster roll
// out: the token setting and the containers' lifecycle hooks (the
// password-sync hook). Along with any other change of the template
// (templateBefore is the template before this reconcile) they go out at
// once, in the same restart. On their own they wait for their turn (see
// mayRollOut), so the Clusters restart one at a time: meanwhile the
// template is put back as it was and *waiting is set. It reports whether
// it changed the template.
func (r *ClusterReconciler) rollOutUpgrade(ctx context.Context, sts *appsv1.StatefulSet,
	templateBefore *corev1.PodTemplateSpec, waiting *bool) (bool, error) {
	sts.Spec.Template.Spec.AutomountServiceAccountToken = new(false)
	if apiequality.Semantic.DeepEqual(templateBefore, &sts.Spec.Template) {
		return false, nil
	}
	if !upgradeOnly(templateBefore, &sts.Spec.Template) {
		return true, nil
	}
	may, err := r.mayRollOut(ctx, sts)
	if err != nil || !may {
		sts.Spec.Template = *templateBefore.DeepCopy()
		*waiting = err == nil
		return false, err
	}
	return true, nil
}

// upgradeOnly reports whether the pod templates differ only in what an
// operator upgrade changes in every Cluster: the ServiceAccount token
// setting and the containers' lifecycle hooks.
func upgradeOnly(before, after *corev1.PodTemplateSpec) bool {
	b := before.DeepCopy()
	b.Spec.AutomountServiceAccountToken = after.Spec.AutomountServiceAccountToken
	if len(b.Spec.Containers) == len(after.Spec.Containers) {
		for i := range b.Spec.Containers {
			if b.Spec.Containers[i].Name == after.Spec.Containers[i].Name {
				b.Spec.Containers[i].Lifecycle = after.Spec.Containers[i].Lifecycle
			}
		}
	}
	return apiequality.Semantic.DeepEqual(b, after)
}

// applyUpgrade makes an operator upgrade's template changes (see
// rollOutUpgrade) to a pod template that is changed anyway (a restart
// patch), so they ride along instead of costing a second restart later: no
// ServiceAccount token, and the current password-sync hook on the postgres
// container (the first).
func applyUpgrade(spec *corev1.PodSpec) {
	spec.AutomountServiceAccountToken = new(false)
	if len(spec.Containers) > 0 {
		spec.Containers[0].Lifecycle = operatorPasswordSyncLifecycle()
	}
}

// tokenRecheck is when a Cluster waiting for its turn (see rollOutUpgrade)
// is reconciled again (0: not waiting).
func tokenRecheck(waiting bool) time.Duration {
	if waiting {
		return tokenRolloutRecheck
	}
	return 0
}
