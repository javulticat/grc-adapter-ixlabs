.PHONY: check fmt fmt-check vet lint test build vuln container smoke

export GOWORK := off

check: fmt-check vet lint test build

fmt:
	gofmt -w cmd internal

fmt-check:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }

vet:
	go vet ./...

lint:
	go tool staticcheck ./...
	go tool actionlint .github/workflows/ci.yml

test:
	go test -race -coverprofile=coverage.out ./...

build:
	@revision=$$(GOOS= GOARCH= go run ./cmd/buildrevision) && \
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/javulticat/grc-adapter-ixlabs/internal/ixlabs.buildRevision=$$revision" -o bin/grc-adapter-ixlabs ./cmd/grc-adapter-ixlabs

vuln:
	go tool govulncheck ./...

container:
	docker build -t gitlab-runner-controller-ixlabs:local .

smoke: container
	bash scripts/smoke-container.sh gitlab-runner-controller-ixlabs:local
