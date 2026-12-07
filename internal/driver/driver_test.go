package driver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	madmin "github.com/minio/madmin-go/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

type fakeBackend struct {
	buckets                  map[string]bool
	accounts                 map[string]string
	ensureCalls, revokeCalls int
	failAfterCreate          bool
	nonEmpty                 bool
}

func testBucketName(t *testing.T, class, uid string) string {
	t.Helper()
	name, err := bucketName(class, uid)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func TestBucketNameReusesClassAndFullClaimUUID(t *testing.T) {
	uid := "11111111-1111-4111-8111-111111111111"
	if name := testBucketName(t, "standard", uid); name != "standard-"+uid {
		t.Fatal(name)
	}
	if name := testBucketName(t, strings.Repeat("regional-", 8)+"storage", uid); len(name) > 63 || !strings.HasSuffix(name, "-"+uid) {
		t.Fatal(name)
	}
	if name := testBucketName(t, "standard.eu", uid); name != "standard-eu-"+uid {
		t.Fatal(name)
	}
	if _, err := bucketName("standard", "not-a-uuid"); err == nil {
		t.Fatal("invalid claim UUID accepted")
	}
}

func (b *fakeBackend) EnsureBucket(_ context.Context, name, _ string, _ bool) error {
	b.buckets[name] = true
	return nil
}
func (b *fakeBackend) DeleteBucket(_ context.Context, name, _ string) error {
	if b.nonEmpty {
		return errors.New("BucketNotEmpty")
	}
	delete(b.buckets, name)
	return nil
}
func (b *fakeBackend) EnsureAccess(_ context.Context, key, secret, _ string, _ []byte) error {
	b.ensureCalls++
	b.accounts[key] = secret
	if b.failAfterCreate {
		b.failAfterCreate = false
		return errors.New("connection lost after remote commit")
	}
	return nil
}
func (b *fakeBackend) RevokeAccess(_ context.Context, key, _ string) error {
	b.revokeCalls++
	delete(b.accounts, key)
	return nil
}

type fixture struct {
	ctx     context.Context
	c       client.Client
	backend *fakeBackend
	br      *BucketReconciler
	ar      *AccessReconciler
	b       *cosi.Bucket
	a       *cosi.BucketAccess
}

func newFixture(t *testing.T, wrap func(*fake.ClientBuilder) *fake.ClientBuilder) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = cosi.AddToScheme(scheme)
	claim := &cosi.BucketClaim{ObjectMeta: metav1.ObjectMeta{Name: "uploads", Namespace: "app", UID: "11111111-1111-4111-8111-111111111111"}, Spec: cosi.BucketClaimSpec{BucketClassName: "standard"}, Status: cosi.BucketClaimStatus{BoundBucketName: "bucket-uploads", ReadyToUse: boolPtr(true)}}
	b := &cosi.Bucket{ObjectMeta: metav1.ObjectMeta{Name: "bucket-uploads", UID: "22222222-2222-4222-8222-222222222222"}, Spec: cosi.BucketSpec{DriverName: Name, DeletionPolicy: cosi.BucketDeletionPolicyDelete, Parameters: map[string]string{"endpoint": "https://s3.example.ee", "region": "eu-tallinn-1", "adminSecretName": "silo-admin"}, BucketClaimRef: cosi.BucketClaimReference{Name: claim.Name, Namespace: claim.Namespace, UID: claim.UID}}}
	a := &cosi.BucketAccess{ObjectMeta: metav1.ObjectMeta{Name: "writer", Namespace: "app", UID: "33333333-3333-4333-8333-333333333333", Finalizers: []string{cosi.ProtectionFinalizer}}, Spec: cosi.BucketAccessSpec{Protocol: cosi.ObjectProtocolS3, BucketAccessClassName: "standard", BucketClaims: []cosi.BucketClaimAccess{{BucketClaimName: claim.Name, AccessSecretName: "uploads-creds", AccessModes: cosi.BucketAccessModes{ObjectData: cosi.BucketAccessModeReadWrite}}}}, Status: cosi.BucketAccessStatus{DriverName: Name, AuthenticationType: cosi.BucketAccessAuthenticationTypeKey, AccessedBuckets: []cosi.AccessedBucket{{BucketClaimName: claim.Name, BucketName: b.Name, BucketID: testBucketName(t, "standard", string(claim.UID))}}}}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&cosi.Bucket{}, &cosi.BucketAccess{}, &cosi.BucketClaim{}).WithObjects(claim, b, a)
	if wrap != nil {
		builder = wrap(builder)
	}
	c := builder.Build()
	backend := &fakeBackend{buckets: map[string]bool{}, accounts: map[string]string{}}
	factory := func(context.Context, Config) (Backend, error) { return backend, nil }
	f := &fixture{ctx: context.Background(), c: c, backend: backend, b: b, a: a}
	f.br = &BucketReconciler{Client: c, Factory: factory}
	f.ar = &AccessReconciler{Client: c, Reader: c, Factory: factory, Namespace: "silo-cosi-system"}
	if _, err := f.br.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)}); err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *fixture) access() error {
	_, err := f.ar.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.a)})
	return err
}
func (f *fixture) getAccess(t *testing.T) *cosi.BucketAccess {
	t.Helper()
	var a cosi.BucketAccess
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(f.a), &a); err != nil {
		t.Fatal(err)
	}
	return &a
}

func TestAccessRetryUsesDurableCredentialsAndCleanupSnapshot(t *testing.T) {
	f := newFixture(t, nil)
	f.backend.failAfterCreate = true
	if err := f.access(); err == nil {
		t.Fatal("expected simulated remote-commit failure")
	}
	first := f.getAccess(t)
	key := first.Status.AccountID
	password := f.backend.accounts[key]
	if key == "" || password == "" {
		t.Fatal("identity was not reserved before remote mutation")
	}
	var output corev1.Secret
	if err := f.c.Get(f.ctx, types.NamespacedName{Namespace: "app", Name: "uploads-creds"}, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Data) != 0 {
		t.Fatal("credentials published before backend succeeded")
	}
	if err := f.access(); err != nil {
		t.Fatal(err)
	}
	if len(f.backend.accounts) != 1 || f.backend.accounts[key] != password {
		t.Fatal("retry changed identity or password")
	}
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(&output), &output); err != nil {
		t.Fatal(err)
	}
	if string(output.Data["AWS_SECRET_ACCESS_KEY"]) != password {
		t.Fatal("wrong output credentials")
	}
	// Lose the claim and Bucket entirely. Revoke must still use the original backend.
	for _, obj := range []client.Object{&cosi.BucketClaim{ObjectMeta: metav1.ObjectMeta{Name: "uploads", Namespace: "app"}}, &cosi.Bucket{ObjectMeta: metav1.ObjectMeta{Name: f.b.Name}}} {
		if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		obj.SetFinalizers(nil)
		if err := f.c.Update(f.ctx, obj); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Delete(f.ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	a := f.getAccess(t)
	if err := f.c.Delete(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := f.access(); err != nil {
		t.Fatal(err)
	}
	if len(f.backend.accounts) != 0 {
		t.Fatal("account not revoked")
	}
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(&output), &output); !apierrors.IsNotFound(err) {
		t.Fatalf("output Secret not deleted: %v", err)
	}
}

func TestOutputSecretCollisionDoesNotGrantOrOverwrite(t *testing.T) {
	f := newFixture(t, nil)
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "uploads-creds", Namespace: "app"}, Data: map[string][]byte{"keep": []byte("original")}}
	if err := f.c.Create(f.ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := f.access(); err == nil {
		t.Fatal("expected ownership conflict")
	}
	if f.backend.ensureCalls != 0 {
		t.Fatal("backend access granted before output ownership check")
	}
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(other), other); err != nil {
		t.Fatal(err)
	}
	if string(other.Data["keep"]) != "original" {
		t.Fatal("unrelated Secret overwritten")
	}
}

func TestOutputSecretReplacementDuringPublicationIsRejected(t *testing.T) {
	replaced := false
	f := newFixture(t, func(b *fake.ClientBuilder) *fake.ClientBuilder {
		return b.WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if s, ok := obj.(*corev1.Secret); ok && s.Namespace == "app" && len(s.Data) > 0 && !replaced {
				replaced = true
				if err := c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace}}); err != nil {
					return err
				}
				if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace}, Data: map[string][]byte{"keep": []byte("replacement")}}); err != nil {
					return err
				}
				return apierrors.NewConflict(corev1.Resource("secrets"), s.Name, errors.New("replaced"))
			}
			return c.Update(ctx, obj, opts...)
		}})
	})
	if err := f.access(); err == nil {
		t.Fatal("expected publication conflict")
	}
	if err := f.access(); err == nil {
		t.Fatal("replacement Secret was adopted")
	}
	var s corev1.Secret
	if err := f.c.Get(f.ctx, types.NamespacedName{Namespace: "app", Name: "uploads-creds"}, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Data) != 1 || string(s.Data["keep"]) != "replacement" {
		t.Fatal("replacement received credentials")
	}
}

func TestWrongNamespaceBindingDoesNotGrantAccess(t *testing.T) {
	f := newFixture(t, nil)
	var b cosi.Bucket
	_ = f.c.Get(f.ctx, client.ObjectKeyFromObject(f.b), &b)
	b.Spec.BucketClaimRef.Namespace = "other-team"
	if err := f.c.Update(f.ctx, &b); err != nil {
		t.Fatal(err)
	}
	if err := f.access(); err == nil {
		t.Fatal("expected binding rejection")
	}
	if f.backend.ensureCalls != 0 {
		t.Fatal("cross-namespace access granted")
	}
}

func TestMissingPrivateStateDoesNotReissueCredentials(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.access(); err != nil {
		t.Fatal(err)
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: stateName(string(f.a.UID)), Namespace: f.ar.Namespace}}
	if err := f.c.Delete(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	calls := f.backend.ensureCalls
	if err := f.access(); err == nil {
		t.Fatal("expected explicit recovery requirement")
	}
	if f.backend.ensureCalls != calls {
		t.Fatal("missing state caused remote mutation")
	}
}

func TestRetainAndNonEmptyDeletion(t *testing.T) {
	for _, policy := range []cosi.BucketDeletionPolicy{cosi.BucketDeletionPolicyDelete, cosi.BucketDeletionPolicyRetain} {
		t.Run(string(policy), func(t *testing.T) {
			f := newFixture(t, nil)
			var b cosi.Bucket
			_ = f.c.Get(f.ctx, client.ObjectKeyFromObject(f.b), &b)
			b.Spec.DeletionPolicy = policy
			b.Annotations = map[string]string{cosi.BucketClaimBeingDeletedAnnotation: "true"}
			if err := f.c.Update(f.ctx, &b); err != nil {
				t.Fatal(err)
			}
			if err := f.c.Delete(f.ctx, &b); err != nil {
				t.Fatal(err)
			}
			f.backend.nonEmpty = true
			_, err := f.br.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&b)})
			if policy == cosi.BucketDeletionPolicyDelete {
				if err == nil {
					t.Fatal("nonempty bucket deletion succeeded")
				}
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(&b), &b); err != nil {
					t.Fatal("bucket protection lost", err)
				}
				f.backend.nonEmpty = false
				if _, err := f.br.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&b)}); err != nil {
					t.Fatal(err)
				}
				if len(f.backend.buckets) != 0 {
					t.Fatal("empty bucket not removed")
				}
			} else if err != nil || len(f.backend.buckets) != 1 {
				t.Fatal("retain removed remote bucket", err)
			}
		})
	}
}

func TestOrphanStateCleanupDoesNotTouchReplacementSecret(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.access(); err != nil {
		t.Fatal(err)
	}
	a := f.getAccess(t)
	a.Finalizers = nil
	if err := f.c.Update(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "uploads-creds", Namespace: "app"}}
	if err := f.c.Delete(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	s.Data = map[string][]byte{"keep": []byte("replacement")}
	if err := f.c.Create(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := f.ar.sweep(f.ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.backend.accounts) != 0 {
		t.Fatal("orphaned account not revoked")
	}
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(s), s); err != nil || string(s.Data["keep"]) != "replacement" {
		t.Fatal("replacement Secret removed", err)
	}
}

func TestPolicySeparatesBucketsAndAccessModes(t *testing.T) {
	data, err := accessPolicy([]grant{{Bucket: "reader-bucket", Modes: cosi.BucketAccessModes{ObjectData: cosi.BucketAccessModeReadOnly}}, {Bucket: "writer-bucket", Modes: cosi.BucketAccessModes{ObjectData: cosi.BucketAccessModeWriteOnly}}})
	if err != nil {
		t.Fatal(err)
	}
	var policy struct{ Statement []statement }
	if err := json.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}
	for _, s := range policy.Statement {
		for _, action := range s.Action {
			if strings.Contains(action, "*") || action == "s3:ListAllMyBuckets" {
				t.Fatal("overbroad policy", action)
			}
			if strings.Contains(s.Resource[0], "reader-bucket") && (strings.Contains(action, "Put") || strings.Contains(action, "Delete") || strings.Contains(action, "Abort")) {
				t.Fatal("reader can write", action)
			}
			if strings.Contains(s.Resource[0], "writer-bucket") && (action == "s3:GetObject" || action == "s3:ListBucket") {
				t.Fatal("writer can read", action)
			}
		}
	}
}

func TestConfigRequiresExplicitRegionAndRejectsCredentialURLs(t *testing.T) {
	for _, params := range []map[string]string{
		{"endpoint": "https://s3.example.ee", "adminSecretName": "admin"},
		{"endpoint": "https://user:password@s3.example.ee", "adminSecretName": "admin", "region": "eu-tallinn-1"},
		{"endpoint": "https://s3.example.ee/path", "adminSecretName": "admin", "region": "eu-tallinn-1"},
		{"endpoint": "https://s3.example.ee", "adminSecretName": "admin", "region": "eu-tallinn-1", "adminSecretNamespace": "app"},
	} {
		if _, err := ParseConfig(params); err == nil {
			t.Fatal("invalid parameters accepted")
		}
	}
}

func TestErrorStatusDoesNotBypassReconcileBackoff(t *testing.T) {
	b := &cosi.Bucket{ObjectMeta: metav1.ObjectMeta{Name: "bucket", Generation: 1}}
	failed := b.DeepCopy()
	failed.Status.Error = cosi.NewTimestampedError(time.Now(), "server unavailable")
	if bucketEvents().Update(event.UpdateEvent{ObjectOld: b, ObjectNew: failed}) {
		t.Fatal("bucket error status immediately requeued")
	}
	a := &cosi.BucketAccess{ObjectMeta: metav1.ObjectMeta{Name: "access", Generation: 1}}
	accessFailed := a.DeepCopy()
	accessFailed.Status.Error = cosi.NewTimestampedError(time.Now(), "server unavailable")
	if accessEvents().Update(event.UpdateEvent{ObjectOld: a, ObjectNew: accessFailed}) {
		t.Fatal("access error status immediately requeued")
	}
	initialized := a.DeepCopy()
	initialized.Status.DriverName = Name
	if !accessEvents().Update(event.UpdateEvent{ObjectOld: a, ObjectNew: initialized}) {
		t.Fatal("upstream initialization did not hand off to driver")
	}
}

func TestMissingServiceAccountIsDistinctFromBadAdminCredentials(t *testing.T) {
	if !missingAccount(madmin.ErrorResponse{Code: "XMinioInvalidIAMCredentials", Message: "The specified service account is not found (Specified service account does not exist)"}) {
		t.Fatal("SILO's missing-account response was not recognized")
	}
	if missingAccount(madmin.ErrorResponse{Code: "XMinioInvalidIAMCredentials", Message: "Invalid administrator credentials"}) {
		t.Fatal("invalid administrator credentials were mistaken for missing service account")
	}
	if len(accountName("test-uid")) > 20 {
		t.Fatal("access key exceeds SILO's limit")
	}
}
