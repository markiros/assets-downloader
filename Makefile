.PHONY: all test build check-builds

all: test check-builds

test:
	go test -race -cover ./...

build:
	@set -e; for os in darwin linux; do \
		for arch in amd64 arm64; do \
			echo "Building $$os/$$arch"; \
			CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath \
				-o "dist/assets-downloader-$$os-$$arch" .; \
		done; \
	done

check-builds: build
	sh scripts/check-builds.sh
