VERSION ?= dev

.PHONY: build web-build test check clean

build: web-build
	go build -trimpath -ldflags "-X filebrowser/internal/core.Version=$(VERSION)" -o bin/filebrowser ./cmd/filebrowser

web-build:
	npm --prefix web ci
	npm --prefix web run build

test:
	go test ./...

check:
	go vet ./...
	go test ./...
	npm --prefix web run build
	helm lint deploy/helm/filebrowser
	docker compose -f deploy/docker-compose.yml config --quiet

clean:
	rm -rf bin web/dist
