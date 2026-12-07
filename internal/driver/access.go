package driver

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type AccessReconciler struct {
	client.Client
	Reader    client.Reader
	Factory   Factory
	Namespace string
}

// Only this Secret contains the authoritative cleanup target. It lives in the driver
// namespace, outside application writers' control. It contains no administrator credentials.
type accessState struct {
	UID       string  `json:"uid"`
	Namespace string  `json:"namespace"`
	Name      string  `json:"name"`
	AccessKey string  `json:"accessKey"`
	SecretKey string  `json:"secretKey"`
	Grants    []grant `json:"grants"`
}

func (r *AccessReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&cosi.BucketAccess{}).WithEventFilter(accessEvents()).Named("silo-access").Complete(r)
}

func (r *AccessReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var a cosi.BucketAccess
	if err := r.Get(ctx, req.NamespacedName, &a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if a.Status.DriverName != Name {
		return ctrl.Result{}, nil
	}
	if _, ok := a.Annotations[cosi.ControllerManagementOverrideAnnotation]; ok {
		return ctrl.Result{}, nil
	}
	if _, ok := a.Annotations[cosi.SidecarCleanupFinishedAnnotation]; ok {
		return ctrl.Result{}, nil
	}
	err := r.reconcile(ctx, &a)
	if err != nil {
		before := a.DeepCopy()
		a.Status.ReadyToUse = boolPtr(false)
		a.Status.Error = cosi.NewTimestampedError(time.Now(), err.Error())
		if patchErr := r.Status().Patch(ctx, &a, client.MergeFrom(before)); patchErr != nil {
			return ctrl.Result{}, fmt.Errorf("%w (record status: %v)", err, patchErr)
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

func (r *AccessReconciler) reconcile(ctx context.Context, a *cosi.BucketAccess) error {
	if !a.DeletionTimestamp.IsZero() {
		return r.cleanup(ctx, a)
	}
	if a.Spec.Protocol != cosi.ObjectProtocolS3 || a.Status.AuthenticationType != cosi.BucketAccessAuthenticationTypeKey {
		return fmt.Errorf("only S3 with Key authentication is supported")
	}
	if len(a.Status.Parameters) != 0 {
		return fmt.Errorf("BucketAccessClass parameters must be empty; the backend comes from each Bucket")
	}
	if len(a.Status.AccessedBuckets) == 0 {
		return fmt.Errorf("waiting for COSI controller to resolve buckets")
	}
	if !ctrlutil.ContainsFinalizer(a, finalizer) {
		before := a.DeepCopy()
		ctrlutil.AddFinalizer(a, finalizer)
		if err := r.Patch(ctx, a, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	state, _, err := r.loadState(ctx, a)
	if apierrors.IsNotFound(err) {
		// Once bound, losing the private state requires administrator recovery. Never
		// silently replace a credential that was already handed out.
		if a.Status.AccountID != "" {
			return fmt.Errorf("private credential state is missing; restore it from backup")
		}
		state, err = r.reserveState(ctx, a)
	}
	if err != nil {
		return err
	}
	if a.Status.AccountID != "" && a.Status.AccountID != state.AccessKey {
		return fmt.Errorf("account ID disagrees with private credential state")
	}
	policy, err := accessPolicy(state.Grants)
	if err != nil {
		return err
	}
	// Reserve every output before creating remote access. Never overwrite another owner.
	for _, g := range state.Grants {
		if err := r.outputSecret(ctx, a, g, state, false); err != nil {
			return err
		}
	}
	if a.Status.AccountID == "" {
		before := a.DeepCopy()
		a.Status.AccountID = state.AccessKey
		a.Status.ReadyToUse = boolPtr(false)
		if err := r.Status().Patch(ctx, a, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	backend, err := r.Factory(ctx, state.Grants[0].Config)
	if err != nil {
		return err
	}
	if err := backend.EnsureAccess(ctx, state.AccessKey, state.SecretKey, state.UID, policy); err != nil {
		return err
	}
	for _, g := range state.Grants {
		if err := r.outputSecret(ctx, a, g, state, true); err != nil {
			return err
		}
	}
	before := a.DeepCopy()
	a.Status.ReadyToUse = boolPtr(true)
	a.Status.Error = nil
	if reflect.DeepEqual(before.Status, a.Status) {
		return nil
	}
	return r.Status().Patch(ctx, a, client.MergeFrom(before))
}

func (r *AccessReconciler) reserveState(ctx context.Context, a *cosi.BucketAccess) (*accessState, error) {
	state := &accessState{UID: string(a.UID), Namespace: a.Namespace, Name: a.Name, AccessKey: accountName(string(a.UID))}
	seen := map[string]bool{}
	for _, requested := range a.Spec.BucketClaims {
		if seen[requested.AccessSecretName] {
			return nil, fmt.Errorf("accessSecretName must be unique per bucket")
		}
		seen[requested.AccessSecretName] = true
		var resolved *cosi.AccessedBucket
		for i := range a.Status.AccessedBuckets {
			if a.Status.AccessedBuckets[i].BucketClaimName == requested.BucketClaimName {
				resolved = &a.Status.AccessedBuckets[i]
				break
			}
		}
		if resolved == nil {
			return nil, fmt.Errorf("COSI status has no bucket for claim %s", requested.BucketClaimName)
		}
		var b cosi.Bucket
		if err := r.Reader.Get(ctx, types.NamespacedName{Name: resolved.BucketName}, &b); err != nil {
			return nil, err
		}
		if b.Spec.DriverName != Name || b.Status.BucketID != resolved.BucketID || !ready(b.Status.ReadyToUse) || !b.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("referenced bucket is not ready or belongs to a different driver")
		}
		// Revalidate the binding instead of trusting namespace-writable access status.
		var claim cosi.BucketClaim
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: requested.BucketClaimName}, &claim); err != nil {
			return nil, err
		}
		if !claim.DeletionTimestamp.IsZero() || claim.Status.BoundBucketName != b.Name || b.Spec.BucketClaimRef.Namespace != a.Namespace || b.Spec.BucketClaimRef.Name != claim.Name || b.Spec.BucketClaimRef.UID != claim.UID {
			return nil, fmt.Errorf("bucket binding does not match this namespace and claim UID")
		}
		c, err := ParseConfig(b.Spec.Parameters)
		if err != nil {
			return nil, err
		}
		if len(state.Grants) != 0 && !c.sameBackend(state.Grants[0].Config) {
			return nil, fmt.Errorf("one BucketAccess cannot span different SILO installations")
		}
		state.Grants = append(state.Grants, grant{Bucket: b.Status.BucketID, Modes: requested.AccessModes, SecretName: requested.AccessSecretName, Config: c})
	}
	if _, err := accessPolicy(state.Grants); err != nil {
		return nil, err
	}
	// 30 random bytes encode to 40 characters, SILO's service-account limit.
	var random [30]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	state.SecretKey = base64.RawURLEncoding.EncodeToString(random[:])
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: stateName(state.UID), Namespace: r.Namespace, Labels: map[string]string{Name + "/access-uid": state.UID}}, Data: map[string][]byte{"state.json": data}}
	// No cross-namespace owner reference: the BucketAccess finalizer owns cleanup.
	if err := r.Create(ctx, s); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		stored, _, err := r.loadState(ctx, a)
		return stored, err
	}
	return state, nil
}

func (r *AccessReconciler) loadState(ctx context.Context, a *cosi.BucketAccess) (*accessState, *corev1.Secret, error) {
	var secret corev1.Secret
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: stateName(string(a.UID))}, &secret); err != nil {
		return nil, nil, err
	}
	var state accessState
	if err := json.Unmarshal(secret.Data["state.json"], &state); err != nil {
		return nil, nil, fmt.Errorf("private credential state is invalid")
	}
	if state.UID != string(a.UID) || state.Name != a.Name || state.Namespace != a.Namespace || secret.Labels[Name+"/access-uid"] != string(a.UID) || state.AccessKey != accountName(state.UID) || state.SecretKey == "" || len(state.Grants) == 0 {
		return nil, nil, fmt.Errorf("private credential state ownership or content mismatch")
	}
	return &state, &secret, nil
}

func outputOwned(s *corev1.Secret, a *cosi.BucketAccess) bool {
	owner := metav1.GetControllerOf(s)
	return owner != nil && owner.UID == a.UID && owner.Name == a.Name && owner.Kind == "BucketAccess" && owner.APIVersion == cosi.GroupVersion.String()
}

func (r *AccessReconciler) outputSecret(ctx context.Context, a *cosi.BucketAccess, g grant, state *accessState, populate bool) error {
	var secret corev1.Secret
	key := types.NamespacedName{Namespace: a.Namespace, Name: g.SecretName}
	err := r.Reader.Get(ctx, key, &secret)
	if apierrors.IsNotFound(err) {
		secret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(a, cosi.GroupVersion.WithKind("BucketAccess"))}}}
		// The initial reservation is always empty. A retry rereads its owner before publication.
		if err := r.Create(ctx, &secret); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !outputOwned(&secret, a) {
		return fmt.Errorf("output Secret %s is not owned by this BucketAccess", g.SecretName)
	}
	if !populate {
		return nil
	}
	before := secret.DeepCopy()
	data := bucketInfo(g.Config, g.Bucket)
	data["AWS_ACCESS_KEY_ID"] = state.AccessKey
	data["AWS_SECRET_ACCESS_KEY"] = state.SecretKey
	secret.Data = map[string][]byte{}
	for k, v := range data {
		secret.Data[k] = []byte(v)
	}
	if reflect.DeepEqual(before.Data, secret.Data) {
		return nil
	}
	// Update includes resourceVersion: a delete/recreate race cannot publish into another owner.
	return r.Update(ctx, &secret)
}

func (r *AccessReconciler) cleanup(ctx context.Context, a *cosi.BucketAccess) error {
	state, secret, err := r.loadState(ctx, a)
	if apierrors.IsNotFound(err) {
		if a.Status.AccountID != "" {
			return fmt.Errorf("private credential state missing; cannot prove access cleanup target")
		}
	} else if err != nil {
		return err
	} else {
		if err := r.revokeAndDeleteOutputs(ctx, a, state); err != nil {
			return err
		}
		// Finish the handoff before removing state. If interrupted after handoff, the
		// orphan-state janitor removes it after the parent disappears.
		if err := r.finishCleanup(ctx, a); err != nil {
			return err
		}
		return client.IgnoreNotFound(r.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}))
	}
	return r.finishCleanup(ctx, a)
}

func (r *AccessReconciler) revokeAndDeleteOutputs(ctx context.Context, a *cosi.BucketAccess, state *accessState) error {
	backend, err := r.Factory(ctx, state.Grants[0].Config)
	if err != nil {
		return err
	}
	if err := backend.RevokeAccess(ctx, state.AccessKey, state.UID); err != nil {
		return err
	}
	for _, g := range state.Grants {
		var output corev1.Secret
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: g.SecretName}, &output); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if outputOwned(&output, a) {
			if err := r.Delete(ctx, &output, client.Preconditions{UID: &output.UID, ResourceVersion: &output.ResourceVersion}); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

func (r *AccessReconciler) finishCleanup(ctx context.Context, a *cosi.BucketAccess) error {
	before := a.DeepCopy()
	if a.Annotations == nil {
		a.Annotations = map[string]string{}
	}
	a.Annotations[cosi.SidecarCleanupFinishedAnnotation] = "true"
	ctrlutil.RemoveFinalizer(a, finalizer)
	return r.Patch(ctx, a, client.MergeFrom(before))
}

func ready(v *bool) bool { return v != nil && *v }
