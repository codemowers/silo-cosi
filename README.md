# SILO COSI

A small COSI v1alpha2 driver for existing PGSTY SILO and MinIO deployments, inside
or outside Kubernetes. Each `BucketClass` selects an endpoint, S3 region and
administrator Secret. Use the same class name, such as `standard`, across clusters
and configure each cluster's class to point at its regional storage installation.

No Tenant integration, backend CRD, shadow bucket CRD, or shadow identity CRD.
The driver reconciles COSI `Bucket` and `BucketAccess` resources directly against
SILO's APIs. It does not install or upgrade storage servers.

## Architecture

```text
BucketClass (regional configuration)
    ↓
BucketClaim → COSI Bucket → SILO bucket
                  ↑
BucketAccess ──────┘ → restricted SILO service account
                    → application credentials Secret
```

The binary links the pinned COSI v1alpha2 claim/access initialization controllers.
They are opt-in with `mode: bundled`; the default `mode: driver` uses an external
controller. There is no gRPC sidecar. Replicas use leader election.

In a namespace with default-deny networking, enable `networkPolicy.enabled` and
configure `networkPolicy.egress` for DNS and the selected SILO endpoint. If Cilium's
API is available, the chart also grants this release access to the Kubernetes API
and permits node health probes. On other CNIs, include the API-server destinations
and probe rules in your platform policies. Policies select only this release's Pods.

The S3 implementation is **PGSTY's `silo-go/v7 v7.3.1`**, selected through a Go
`replace` because the fork retains MinIO's import path. Admin operations use
`madmin-go/v3 v3.0.110`, the same admin SDK required by PGSTY's `mc` fork. This
project does not link the SILO server or invoke the `mc` CLI. The driver is licensed
under AGPLv3; dependency provenance is recorded below and in `go.sum`.

## Deployment modes

Both Codemowers SILO and Ceph charts use `mode: driver` (default) or
`mode: bundled`. Helm rejects other modes. `bundled` runs the cluster-wide COSI
claim/access initialization controllers in the same process as the driver.
`driver` runs only the backend-specific reconcilers and requires an existing COSI
controller. There is one container in either mode, not a second controller Pod.

All components and CRDs are pinned to COSI v1alpha2 commit
`561f6cef30820bdcd11dac619c154268053f642c`. The Ceph migration builds on
[upstream PR #53](https://github.com/ceph/ceph-cosi/pull/53), updated to this revision.
The Codemowers COSI fork's `codemowers/release-0.2` fixes target v1alpha1 and are
**not included**: that branch cannot serve these v1alpha2 drivers. Port and test
those fixes before replacing this common pin; update both drivers together.

Install exactly one cluster-wide controller: either a standalone controller or
one bundled driver. When running SILO and Ceph together, use a standalone
controller with both in driver mode, or bundle the controller in one driver and
leave the other in driver mode. Their leader-election locks are independent;
enabling bundled mode in both releases does not coordinate them.

CRD installation is independent of mode. `crds.install: false` is the default.
The optional `cosi-crds` subchart installs the five standard CRDs once per cluster.
Helm preserves these on uninstall and does not upgrade existing CRDs. Administrators
must apply CRD upgrades explicitly, after reviewing API compatibility. Do not apply
these CRDs over a v1alpha1 installation as a migration strategy.

### Driver only

With the matching v1alpha2 controller and CRDs already installed:

```sh
helm upgrade --install silo-cosi ./chart --namespace minio --create-namespace \
  --set image=YOUR_BUILT_IMAGE --set mode=driver -f values.yaml
```

### Controller and driver installed separately

Build the standalone controller from the exact same source revision (the source
manifest's default image can lag behind its code):

```sh
git clone https://github.com/kubernetes-sigs/container-object-storage-interface.git cosi
git -C cosi checkout 561f6cef30820bdcd11dac619c154268053f642c
docker build -f cosi/controller/Dockerfile -t YOUR_CONTROLLER_IMAGE cosi
docker push YOUR_CONTROLLER_IMAGE
kubectl apply --server-side -f chart/charts/cosi-crds/crds/
(cd cosi/controller && kustomize edit set image \
  gcr.io/k8s-staging-sig-storage/objectstorage-controller=YOUR_CONTROLLER_IMAGE)
kubectl apply -k cosi/controller
helm upgrade --install silo-cosi ./chart --namespace minio --create-namespace \
  --set image=YOUR_BUILT_IMAGE --set mode=driver -f values.yaml
```

### Bundled controller and driver (2-in-1)

For a cluster without a COSI controller:

```sh
helm upgrade --install silo-cosi ./chart --namespace minio --create-namespace \
  --set image=YOUR_BUILT_IMAGE --set mode=bundled --set crds.install=true -f values.yaml
```

If the CRDs are already managed by the platform, omit `--set crds.install=true`.
When switching to an external controller, stop the bundled controller before
starting the external one. When switching the other way, stop the external
controller first. Existing claims and buckets remain; reconciliation pauses during
that handover.

## Deploy with registryless

This follows the `../anafarg` Skaffold/Docker BuildKit/Helm pattern: Skaffold builds
and pushes to the registryless endpoint selected by `SKAFFOLD_DEFAULT_REPO`, then
passes the resolved image reference to Helm. Configure an existing registryless
service; this repository does not provision that service.

Requires Go 1.27 for local builds, Docker BuildKit, Skaffold, Helm 3 and Kubernetes
1.35+. The Kubernetes version is a conservative floor for the pinned alpha CRDs,
which use CEL format validation. Older COSI v1alpha1 resources are not supported.

```sh
cp skaffold.env.example skaffold.env
cp chart/values.local.yaml.example chart/values.local.yaml
```

Edit `skaffold.env` for your kube context and registryless repository. Edit
`chart/values.local.yaml` for the regional endpoint and region. Both files are
ignored by Git. Skaffold reads `skaffold.env` automatically, as in the sibling
projects. The release namespace is `minio` in `skaffold.yaml`; keep
`SKAFFOLD_NAMESPACE` aligned if you change it.

Reference an existing administrator Secret in the driver's namespace. To reuse
`minio-admin` without copying or changing it, configure the class with:

```yaml
adminSecretName: minio-admin
adminAccessKeyKey: S3_ACCESS_KEY
adminSecretKeyKey: S3_SECRET_KEY
```

If no suitable Secret exists, create one separately. For example,
use files containing the access key and secret key, avoiding credentials in manifests
or command-line literal arguments:

```sh
kubectl --context YOUR_CONTEXT create namespace minio
kubectl --context YOUR_CONTEXT -n minio create secret generic silo-admin \
  --from-file=accessKey=/path/to/access-key \
  --from-file=secretKey=/path/to/secret-key
skaffold run
```

Use the same context in `skaffold.env`. Secret files must contain the exact values,
without a trailing newline. External Secrets can manage this Secret instead.
For private CAs, also include `--from-file=ca.crt=/path/to/ca.pem`. TLS verification
is always enabled. Application SDKs need their own trust configuration for private
CAs. Plain HTTP is supported for trusted networks and local testing.

The administrator must be able to create/tag/delete buckets, optionally enable
versioning, and create/inspect/update/delete service accounts. Generated service
accounts belong to this administrator identity and carry an inline policy limited
to the requested buckets. That policy cannot grant more access than its parent
identity has. Administrator credentials must belong to a user that supports these
operations; do not use a restricted application service account as the parent.

The Skaffold pre-deploy hook applies the pinned CRDs server-side, including updates;
Helm alone only installs CRDs on first installation. For a plain Helm deployment:

```sh
kubectl --context YOUR_CONTEXT apply --server-side -f chart/charts/cosi-crds/crds/
helm --kube-context YOUR_CONTEXT upgrade --install silo-cosi ./chart \
  --namespace minio --create-namespace \
  --set image=YOUR_BUILT_IMAGE --set mode=bundled -f chart/values.local.yaml
```

The former `cosiController` chart value has been replaced by `mode`; remove it
from existing values files and explicitly choose `mode: bundled` to preserve an
existing combined installation. The binary still accepts `--cosi-controller`.

## Regional classes

Example `chart/values.local.yaml` in Tallinn:

```yaml
bucketClasses:
  standard:
    deletionPolicy: Retain
    parameters:
      endpoint: https://s3.tallinn.example.ee
      region: eu-tallinn-1
      adminSecretName: silo-admin
```

Frankfurt can define the same `standard` class with a Frankfurt endpoint and
region. Application manifests remain identical. These are independent buckets;
cross-region replication and migration are configured outside this driver.

| BucketClass parameter | Meaning |
|---|---|
| `endpoint` | Required HTTP(S) S3/Admin endpoint for one logical installation; no URL path or embedded credentials. |
| `region` | Required S3 signing/create region; match SILO's `MINIO_SITE_REGION`, or its effective default `us-east-1`. This does not route requests to another server. |
| `adminSecretName` | Required Secret in the driver's namespace, with `accessKey`, `secretKey`, and optional `ca.crt`. Applications cannot choose its namespace. |
| `adminAccessKeyKey` | Optional access-key field in the existing admin Secret; defaults to `accessKey`. For MinIO charts using `minio-admin`, set this to `S3_ACCESS_KEY`. |
| `adminSecretKeyKey` | Optional secret-key field; defaults to `secretKey`. Set to `S3_SECRET_KEY` to reuse the existing `minio-admin` Secret. |
| `clientEndpoint` | Optional URL published to applications, if different from the driver's endpoint. Must lead to the same installation. Defaults to `endpoint`. |
| `versioning` | Optional boolean string; `"true"` enables bucket versioning. The driver does not disable versioning. |

Unknown parameters are rejected. Several classes may target the same endpoint
with different settings or deletion policies. The bound COSI Bucket holds an
immutable copy of class parameters, so deleting/changing a class does not redirect
existing cleanup. Keep the referenced administrator Secret until all its resources
are deprovisioned. Rotating its credentials is supported; repointing the endpoint
DNS to an unrelated installation is not.

`BucketAccessClass` only selects this driver and `Key` authentication. Its parameters
must be empty: the backend is derived from the bound Buckets, so it cannot disagree
with the BucketClass. The chart creates a `standard` access class by default.

## Applications

```sh
kubectl -n YOUR_APP_NAMESPACE apply -f examples/application.yaml
kubectl -n YOUR_APP_NAMESPACE get bucketclaims,bucketaccesses
kubectl -n YOUR_APP_NAMESPACE get bucketaccess uploads-writer -o yaml
```

The example creates a bucket plus independent writer and reader credentials.
Mount the generated `uploads-s3` Secret or reference its keys in the application:

```yaml
envFrom:
  - secretRef:
      name: uploads-s3
```

The Secret contains the pinned COSI standard fields: `COSI_PROTOCOL`, `BUCKET_NAME`,
`AWS_ENDPOINT_URL`, `AWS_DEFAULT_REGION`, `AWS_S3_ADDRESSING_STYLE`,
`AWS_ACCESS_KEY_ID`, and `AWS_SECRET_ACCESS_KEY`. Addressing style is `path`.
Applications may need to explicitly pass these options to their S3 SDK.

`BucketAccess.spec.bucketClaims[].accessModes` supports `objectData`,
`objectMetadata` (object tags), and `bucketMetadata` (bucket tags), each with
`ReadOnly`, `WriteOnly`, or `ReadWrite`. Actions are enumerated, with no wildcard
administrative permissions. Data writes include delete and multipart operations;
read-only data includes object version reads and listings. S3 cannot independently
modify arbitrary user-defined object headers without rewriting/copying the object;
metadata-only write grants cover tag APIs, not object rewrites. One access can grant
different modes on multiple buckets on the same backend. Requests spanning
installations are rejected; use separate BucketAccess resources.

Each access owns a separate SILO service account. Revoking a reader does not revoke
the writer or delete the bucket. A Kubernetes `serviceAccountName` does not enable
federation: only static S3 Key authentication is implemented.

## Ownership and cleanup

Buckets are named `<bucket-class-name>-<BucketClaim UUID>`, for example
`standard-8fef682d-d4f1-400d-a29d-2aa53e7e318d`. The claim UUID is reused directly,
without hashing or substituting the COSI Bucket UID. Dots in class names become
hyphens, and class prefixes longer than 26 characters are truncated and stripped
of trailing hyphens to fit S3's 63-character limit. The class name is saved on the
COSI Bucket before provisioning, so cleanup does not need the class or claim.
Reserve these class-and-UUID names for this driver across all clusters sharing
an installation. An ownership tag records the claim UUID and detects conflicts.
Because S3 cannot atomically create and tag a bucket, retries accept an untagged
bucket at this exact class-and-claim-UUID name; this is not general existing-bucket adoption.
Do not manually create buckets under this reserved prefix or change the
`silo-cosi-owner` tag. Static bucket adoption is currently rejected explicitly.

Before creating remote access, the driver saves the backend snapshot and random
password in a private `silo-cosi-access-*` Secret in its own namespace. This is
credential recovery state, not an additional custom resource layer. Retries reuse
the same account and password. Output Secrets are reserved empty before access is
granted and published only after success, with exact owner/resourceVersion checks.

Back up these private Secrets together with COSI resources. If state is missing
for a bound access, the driver reports an error instead of guessing or issuing new
credentials. A leader-only janitor retries orphan access cleanup after a forced
parent deletion. Administrator Secret and private state access should be limited
to platform administrators. The driver needs cluster-wide Secret get/create/update/
delete for application credential delivery, but does not cache or list application
Secrets. It only lists private state in its own namespace.

Delete BucketAccess resources first, then the BucketClaim. The pinned upstream
controller protects claims while access references exist. Access cleanup revokes
the remote service account before removing credential Secrets. It uses private
state, so it does not depend on classes or claims still existing.

- `Retain` is the chart's default: deleting a claim preserves the COSI Bucket and
  backend bucket, as defined by COSI. It does not leave application access active.
- `Delete` removes the backend bucket once it is empty. The driver never purges
  objects, versions, delete markers, or incomplete multipart uploads. If deletion
  is blocked, empty the bucket using administrator credentials; application access
  should already have been revoked. A versioned bucket needs all versions and
  delete markers removed.
- When deleting a COSI Bucket directly, delete its bound claim too. The driver
  waits for the upstream controller's claim-cleanup annotation before releasing it.

Status errors are visible on COSI resources and are retried. Reconciliation checks
backends every minute. A missing dynamic bucket is recreated under its original
name; this does not restore deleted data. This first version has no server
deployment, quota, replication, lifecycle-rule, object-lock, or automatic credential
rotation management. Compatibility with older MinIO releases is best effort; the
integration target is the pinned PGSTY SILO release below.

## Development and verification

```sh
make check
make build
```

Go build/cache files are kept in `.build` to avoid filling a small `/tmp`. Unit
tests exercise retry after remote commit, credential recovery, ownership races,
namespace isolation, retention, nonempty deletion, and orphan cleanup.

The integration test starts a real SILO process and Kubernetes 1.35 envtest API on
localhost, installs the exact CRDs, and runs upstream COSI plus driver controllers.
It checks real read/write authorization, isolation, revocation, automatic bucket
provisioning, application credentials, class-independent cleanup and blocked bucket
deletion. It does not use a live cluster. Download the test binaries first:

```sh
mkdir -p .build/server .build/envtest
curl -fL https://github.com/pgsty/silo/releases/download/RELEASE.2026-11-12T00-00-00Z/silo_20261112000000.0.0_linux_amd64.tar.gz -o .build/silo-server.tar.gz
echo '378adce81515d31d48d8ac9b79effc62980e964c470fb06cc3ee8984786c2f4d  .build/silo-server.tar.gz' | sha256sum -c -
tar -xzf .build/silo-server.tar.gz -C .build/server
curl -fL https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-v1.35.0/envtest-v1.35.0-linux-amd64.tar.gz -o .build/envtest.tar.gz
tar -xzf .build/envtest.tar.gz -C .build/envtest
make integration
```

Custom binary locations can be supplied with `-silo-binary` and `-envtest-assets`
after `go test -tags=integration ./internal/driver -args`.

## CI and releases

GitHub Actions runs tests and builds using the reusable
[`codemowers/workflows`](https://github.com/codemowers/workflows/tree/v2.2.0)
workflows. Images are built and scanned for linux/amd64 and linux/arm64, and the
Helm chart is validated. Pushing a `vMAJOR.MINOR.PATCH[-PRERELEASE]` tag publishes
the image to `ghcr.io/codemowers/silo-cosi` and the chart to
`oci://ghcr.io/codemowers/charts`, with the chart pinned to the image index digest.

## Dependency notices

This project uses:

- [PGSTY silo-go v7.3.1](https://github.com/pgsty/silo-go/tree/v7.3.1)
  (Apache-2.0), replacing `github.com/minio/minio-go/v7`.
- [MinIO madmin-go v3.0.110](https://github.com/minio/madmin-go/tree/v3.0.110)
  (AGPL-3.0), matching PGSTY mcli's admin SDK dependency.
- [Kubernetes SIG Storage COSI](https://github.com/kubernetes-sigs/container-object-storage-interface/tree/561f6cef30820bdcd11dac619c154268053f642c)
  (Apache-2.0), pinned at `561f6cef30820bdcd11dac619c154268053f642c`.
  Matching CRDs are redistributed unmodified in `chart/charts/cosi-crds/crds`; upstream controllers
  are linked through Go modules.

PGSTY SILO and MinIO are independent projects. Names identify compatibility targets;
this driver is not an official release of either project.
