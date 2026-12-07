# Project conventions

Read `AGENTS.local.md` when present for the selected installation's deployment details.

- Native Go, CGO_ENABLED=0. Use the pinned PGSTY silo-go replacement, not the upstream S3 implementation. The admin SDK follows PGSTY mcli's madmin-go dependency.
- COSI v1alpha2 is pinned with its matching CRDs. No custom bucket, identity, Tenant, or backend CRDs. BucketClass parameters select existing installations.
- Backend parameters belong to cluster administrators. Application BucketAccess resources only select claims and access modes. Never resolve administrator credentials from application-controlled annotations.
- COSI Bucket parameters are immutable snapshots. Keep cleanup independent of live classes and claims; access reservation Secrets persist backend and credential state before remote mutation.
- Never log credentials, commit local secrets, auto-empty buckets, or silently adopt unrelated service accounts.
- Skaffold/Helm use the sibling anafarg registryless pattern. Installation-specific settings live in ignored skaffold.env and chart/values.local.yaml. Preparation does not authorize a live deployment.
