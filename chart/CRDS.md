# Upstream COSI CRDs

The five YAML files in `crds/` are unmodified copies of
[`client/config/crd/`](https://github.com/kubernetes-sigs/container-object-storage-interface/tree/561f6cef30820bdcd11dac619c154268053f642c/client/config/crd)
at upstream commit `561f6cef30820bdcd11dac619c154268053f642c` (Apache-2.0).
Their API types and controllers are pinned to the same commit in `go.mod`.
`make check` verifies their recorded hashes in `crds.sha256`.

When upgrading COSI, update the modules, replace these files from that exact
upstream commit, update the hashes, and run the real Kubernetes integration test.
Do not edit the vendored schemas to fit the driver.
