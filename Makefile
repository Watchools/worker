VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
PLATFORMS ?= linux/amd64

.PHONY: test cross docker

test:
	go vet ./...
	go test -race ./...

cross:
	VERSION=$(VERSION) scripts/cross-build.sh

docker:
	docker buildx build --platform $(PLATFORMS) --build-arg VERSION=$(VERSION) \
		-f deploy/docker/Dockerfile -t watchools-worker:$(VERSION) .
