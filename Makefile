# SPDX-License-Identifier: AGPL-3.0-or-later
# Gate order per Zephyrex SOP Stack Standards -> Go §9.
SHELL := /usr/bin/env bash
.DEFAULT_GOAL := check

GOLANGCI_LINT ?= golangci-lint
COVER_FILE := /tmp/ai-gateway-go-cover.out

.PHONY: check tidy fmt vet lint test build

tidy:
	@go mod tidy
	@git diff --exit-code go.mod

fmt:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then \
		echo "gofmt needed on:" >&2; \
		echo "$$out" >&2; \
		exit 1; \
	fi

vet:
	go vet ./...

lint:
	$(GOLANGCI_LINT) run ./...

test:
	@go test -race -coverpkg=./... -coverprofile=$(COVER_FILE) ./...
	@total="$$(go tool cover -func=$(COVER_FILE) | awk '/^total:/ {gsub(/%/, "", $$3); print $$3}')"; \
	rm -f $(COVER_FILE); \
	baseline="$$(tr -d '[:space:]' < .coverage-baseline)"; \
	echo "coverage: $${total}% (baseline: $${baseline}%)"; \
	awk -v t="$$total" -v b="$$baseline" 'BEGIN { if (t + 0 < b + 0) exit 1 }'

build:
	go build ./...

check: tidy fmt vet lint test build
