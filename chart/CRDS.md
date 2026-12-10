# Upstream COSI CRDs

The five YAML files in `charts/cosi-crds/crds/` are unmodified copies of
[`client/config/crd/`](https://github.com/kubernetes-sigs/container-object-storage-interface/tree/433b5d98d85d3239163b73861345d7a2dc93833f/client/config/crd)
at upstream commit `433b5d98d85d3239163b73861345d7a2dc93833f` (Apache-2.0).
Their API types and controllers are pinned to the same commit in `go.mod`.
`make check` verifies their recorded hashes in `crds.sha256`.

When upgrading COSI, update the modules, replace these files from that exact
upstream commit, update the hashes, and run the real Kubernetes integration test.
Do not edit the vendored schemas to fit the driver.
