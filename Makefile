.DEFAULT_GOAL := help

PKG ?= ./...
TEST_FLAGS ?=
export TAG

.PHONY: help build test test-race vet fmt fmt-check check test-install test-action dist clean

help:
	@printf '%s\n' \
		'make build              Build kontiner dan kontiner-deploy ke bin/' \
		'make test               Jalankan tes Go' \
		'make test-race          Jalankan tes Go dengan race detector' \
		'make vet                Jalankan go vet' \
		'make fmt                Format source Go' \
		'make fmt-check          Periksa format source Go' \
		'make check              Periksa format, vet, tes, dan build' \
		'make test-install       Uji installer lokal dengan sh dan bash' \
		'make test-action        Uji GitHub Action dengan lab lokal' \
		'make dist TAG=vX.Y.Z    Build artefak Linux amd64/arm64 dan SHA256SUMS' \
		'make clean              Hapus binary build lokal dari bin/' \
		'' \
		"Contoh tes terfokus: make test PKG=./internal/image TEST_FLAGS='-v -run TestRegistryPullEndToEnd'"

build:
	mkdir -p bin
	go build -o bin/ ./cmd/kontiner ./cmd/kontiner-deploy

test:
	go test $(TEST_FLAGS) $(PKG)

test-race:
	go test -race $(TEST_FLAGS) $(PKG)

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

fmt-check:
	@files=$$(gofmt -l cmd internal) || exit $$?; \
	if [ -n "$$files" ]; then \
		printf '%s\n' "$$files" 'Jalankan make fmt untuk memperbaiki format.' >&2; \
		exit 1; \
	fi

check: fmt-check vet test build

test-install:
	scripts/test-install.sh sh
	scripts/test-install.sh bash

test-action:
	scripts/test-action.sh

dist:
	@test -n "$$TAG" || { printf '%s\n' 'Gunakan make dist TAG=vX.Y.Z.' >&2; exit 2; }
	@set -eu; \
	mkdir -p dist; \
	stage=$$(mktemp -d dist/.stage.XXXXXX); \
	trap 'rm -rf -- "$$stage"' EXIT; \
	scripts/dist.sh "$$TAG" "$$stage/artifacts"; \
	out="dist/$$TAG"; \
	mkdir -p "$$out"; \
	mv -f "$$stage/artifacts/"* "$$out/"

clean:
	rm -f bin/kontiner bin/kontiner-deploy
