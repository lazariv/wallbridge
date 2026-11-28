# make            build all programs for this machine into bin/
# make test       vet + all tests with the race detector (~1 min, includes the end-to-end tests)
# make cross      wallbridge for Linux arm64, armv7 and amd64 into bin/
# make dist       install folders + tarballs per architecture into dist/ (what a release ships)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
BUILD   := go build -trimpath -ldflags "$(LDFLAGS)"
DEPLOY  := deploy/install.sh deploy/wallbridge.service deploy/ems-switch deploy/evcc-conflicts.conf deploy/config.example.yaml
ARCHS   := arm64 armv7 amd64

.PHONY: build test cross dist clean

build:
	$(BUILD) -o bin/ ./cmd/...

test:
	go vet ./...
	go test -race ./...

cross:
	GOOS=linux GOARCH=arm64 $(BUILD) -o bin/wallbridge-linux-arm64 ./cmd/wallbridge
	GOOS=linux GOARCH=arm GOARM=7 $(BUILD) -o bin/wallbridge-linux-armv7 ./cmd/wallbridge
	GOOS=linux GOARCH=amd64 $(BUILD) -o bin/wallbridge-linux-amd64 ./cmd/wallbridge

dist: cross
	mkdir -p dist
	for a in $(ARCHS); do \
		n=wallbridge-$(VERSION)-linux-$$a; mkdir -p dist/$$n; \
		cp bin/wallbridge-linux-$$a dist/$$n/wallbridge; cp $(DEPLOY) README.md LICENSE dist/$$n/; \
		tar -C dist -czf dist/$$n.tar.gz $$n; \
	done
	cd dist && shasum -a 256 *.tar.gz > SHA256SUMS

clean:
	go clean
	$(RM) -r bin dist
