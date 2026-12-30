.PHONY: dev build build-release release release-homebrew

dev:
	go run . $(ARGS)

build:
	go build -o notily .

# VERSION is the public SemVer (without the v prefix).
build-release:
	bash scripts/release.sh build "$(VERSION)"

release:
	bash scripts/release.sh publish "$(VERSION)"

release-homebrew:
	bash scripts/release.sh homebrew "$(VERSION)"
