package driver

import (
	"reflect"

	cosi "sigs.k8s.io/container-object-storage-interface/client/apis/objectstorage/v1alpha2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

func metadataChanged(old, current client.Object) bool {
	return old.GetGeneration() != current.GetGeneration() ||
		!reflect.DeepEqual(old.GetDeletionTimestamp(), current.GetDeletionTimestamp()) ||
		!reflect.DeepEqual(old.GetFinalizers(), current.GetFinalizers()) ||
		!reflect.DeepEqual(old.GetAnnotations(), current.GetAnnotations())
}

// Ignore our own status writes: error timestamps must not bypass the workqueue's
// backoff by enqueueing another immediate reconciliation on every failure.
func bucketEvents() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool { return metadataChanged(e.ObjectOld, e.ObjectNew) }}
}
func accessEvents() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		if metadataChanged(e.ObjectOld, e.ObjectNew) {
			return true
		}
		old, current := e.ObjectOld.(*cosi.BucketAccess), e.ObjectNew.(*cosi.BucketAccess)
		return old.Status.DriverName != current.Status.DriverName ||
			old.Status.AuthenticationType != current.Status.AuthenticationType ||
			!reflect.DeepEqual(old.Status.AccessedBuckets, current.Status.AccessedBuckets) ||
			!reflect.DeepEqual(old.Status.Parameters, current.Status.Parameters)
	}}
}
