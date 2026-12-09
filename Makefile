export CGO_ENABLED := 0
export GOTMPDIR := $(CURDIR)/.build/tmp
export GOCACHE := $(CURDIR)/.build/cache

.PHONY: build test integration check fmt-check render
build:
	@mkdir -p "$(GOTMPDIR)"
	go build -trimpath -o .build/silo-cosi ./cmd/silo-cosi

test:
	@mkdir -p "$(GOTMPDIR)"
	go test ./...

# Requires .build/server/silo and Kubernetes envtest binaries (see README).
integration:
	@mkdir -p "$(GOTMPDIR)"
	go test -tags=integration ./internal/driver -run TestSILOIntegration -count=1 -timeout=5m -v

fmt-check:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }

check: fmt-check test
	sha256sum --check chart/crds.sha256
	go vet ./...
	python3 scripts/check-chart.py
	helm lint chart
	helm template silo-cosi chart --namespace minio > .build/rendered.yaml
	skaffold diagnose --yaml-only > .build/skaffold-resolved.yaml

render:
	@mkdir -p .build
	helm template silo-cosi chart --namespace minio > .build/rendered.yaml
