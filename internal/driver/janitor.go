package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Janitor completes cleanup if an access disappears after its handoff or is force-deleted.
// Parent existence is checked through the API reader, never a possibly stale cache.
type janitor struct{ r *AccessReconciler }

func (j *janitor) NeedLeaderElection() bool                   { return true }
func (r *AccessReconciler) AddJanitor(mgr ctrl.Manager) error { return mgr.Add(&janitor{r: r}) }
func (j *janitor) Start(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := j.r.sweep(ctx); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "private credential cleanup failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (r *AccessReconciler) sweep(ctx context.Context) error {
	var secrets corev1.SecretList
	if err := r.Reader.List(ctx, &secrets, client.InNamespace(r.Namespace), client.HasLabels{Name + "/access-uid"}); err != nil {
		return err
	}
	var failures []error
	for i := range secrets.Items {
		if err := r.cleanOrphan(ctx, &secrets.Items[i]); err != nil {
			failures = append(failures, fmt.Errorf("state %s: %w", secrets.Items[i].Name, err))
		}
	}
	return errors.Join(failures...)
}

func (r *AccessReconciler) cleanOrphan(ctx context.Context, secret *corev1.Secret) error {
	var state accessState
	if err := json.Unmarshal(secret.Data["state.json"], &state); err != nil {
		return fmt.Errorf("invalid private state JSON")
	}
	var parent cosi.BucketAccess
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: state.Namespace, Name: state.Name}, &parent)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && string(parent.UID) == state.UID {
		return nil
	}
	orphan := &cosi.BucketAccess{ObjectMeta: metav1.ObjectMeta{Namespace: state.Namespace, Name: state.Name, UID: types.UID(state.UID)}}
	trusted, current, err := r.loadState(ctx, orphan)
	if err != nil {
		return err
	}
	opctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := r.revokeAndDeleteOutputs(opctx, orphan, trusted); err != nil {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, current, client.Preconditions{UID: &current.UID}))
}
