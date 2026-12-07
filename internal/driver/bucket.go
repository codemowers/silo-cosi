package driver

import (
	"context"
	"fmt"
	"k8s.io/apimachinery/pkg/types"
	"reflect"
	"time"

	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type BucketReconciler struct {
	client.Client
	Factory Factory
}

func (r *BucketReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&cosi.Bucket{}).WithEventFilter(bucketEvents()).Named("silo-bucket").Complete(r)
}

func (r *BucketReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var b cosi.Bucket
	if err := r.Get(ctx, req.NamespacedName, &b); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if b.Spec.DriverName != Name {
		return ctrl.Result{}, nil
	}
	err := r.reconcile(ctx, &b)
	if err != nil {
		before := b.DeepCopy()
		b.Status.ReadyToUse = boolPtr(false)
		b.Status.Error = cosi.NewTimestampedError(time.Now(), err.Error())
		if patchErr := r.Status().Patch(ctx, &b, client.MergeFrom(before)); patchErr != nil {
			return ctrl.Result{}, fmt.Errorf("%w (record status: %v)", err, patchErr)
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

func (r *BucketReconciler) reconcile(ctx context.Context, b *cosi.Bucket) error {
	if b.Spec.ExistingBucketID != "" {
		return fmt.Errorf("static bucket adoption is not supported")
	}
	for _, p := range b.Spec.Protocols {
		if p != cosi.ObjectProtocolS3 {
			return fmt.Errorf("only S3 is supported")
		}
	}
	c, err := ParseConfig(b.Spec.Parameters)
	if err != nil {
		return err
	}
	if b.Spec.DeletionPolicy != cosi.BucketDeletionPolicyDelete && b.Spec.DeletionPolicy != cosi.BucketDeletionPolicyRetain {
		return fmt.Errorf("deletionPolicy must be Delete or Retain")
	}
	class := b.Annotations[bucketClassAnnotation]
	if class == "" {
		// COSI's immutable Bucket spec snapshots parameters but not the class name.
		// Record it before any backend mutation so cleanup can outlive the claim/class.
		var claim cosi.BucketClaim
		if err := r.Get(ctx, types.NamespacedName{Namespace: b.Spec.BucketClaimRef.Namespace, Name: b.Spec.BucketClaimRef.Name}, &claim); err != nil {
			return fmt.Errorf("resolve bucket naming class: %w", err)
		}
		if claim.UID != b.Spec.BucketClaimRef.UID {
			return fmt.Errorf("BucketClaim UID does not match the Bucket binding")
		}
		class = claim.Spec.BucketClassName
		if _, err := bucketName(class, string(claim.UID)); err != nil {
			return err
		}
		before := b.DeepCopy()
		if b.Annotations == nil {
			b.Annotations = map[string]string{}
		}
		b.Annotations[bucketClassAnnotation] = class
		if err := r.Patch(ctx, b, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	claimUID := string(b.Spec.BucketClaimRef.UID)
	name, err := bucketName(class, claimUID)
	if err != nil {
		return err
	}
	if b.Status.BucketID != "" && b.Status.BucketID != name {
		return fmt.Errorf("bucket ID does not match its saved class and BucketClaim UUID")
	}
	if !b.DeletionTimestamp.IsZero() {
		if !ctrlutil.ContainsFinalizer(b, finalizer) {
			return nil
		}
		// The upstream controller marks the Bucket after access references have drained.
		if _, ok := b.Annotations[cosi.BucketClaimBeingDeletedAnnotation]; !ok {
			return fmt.Errorf("delete the bound BucketClaim first; waiting for COSI claim cleanup")
		}
		if b.Spec.DeletionPolicy == cosi.BucketDeletionPolicyDelete && b.Status.BucketID != "" {
			backend, err := r.Factory(ctx, c)
			if err != nil {
				return err
			}
			if err := backend.DeleteBucket(ctx, name, claimUID); err != nil {
				return err
			}
		}
		before := b.DeepCopy()
		ctrlutil.RemoveFinalizer(b, finalizer)
		return r.Patch(ctx, b, client.MergeFrom(before))
	}
	if !ctrlutil.ContainsFinalizer(b, finalizer) {
		before := b.DeepCopy()
		ctrlutil.AddFinalizer(b, finalizer)
		if err := r.Patch(ctx, b, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	// Persist identity before contacting the backend, including the create/status crash window.
	if b.Status.BucketID == "" {
		before := b.DeepCopy()
		b.Status.BucketID = name
		b.Status.ReadyToUse = boolPtr(false)
		if err := r.Status().Patch(ctx, b, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	backend, err := r.Factory(ctx, c)
	if err != nil {
		return err
	}
	if err := backend.EnsureBucket(ctx, name, claimUID, c.Versioning); err != nil {
		return err
	}
	before := b.DeepCopy()
	b.Status.ReadyToUse = boolPtr(true)
	b.Status.Error = nil
	b.Status.Protocols = []cosi.ObjectProtocol{cosi.ObjectProtocolS3}
	b.Status.BucketInfo = bucketInfo(c, name)
	if reflect.DeepEqual(before.Status, b.Status) {
		return nil
	}
	return r.Status().Patch(ctx, b, client.MergeFrom(before))
}

func boolPtr(v bool) *bool { return &v }
