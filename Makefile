GOLANGCI_VERSION := v2.16.0
GOLANGCI := .tools/golangci-lint

.DEFAULT_GOAL := build
.PHONY: tools generate generate-check dev test lint build

tools:
	curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/$(GOLANGCI_VERSION)/install.sh | sh -s -- -b .tools $(GOLANGCI_VERSION)
	@$(GOLANGCI) version | grep -qF "$(GOLANGCI_VERSION:v%=%)" || { echo "golangci-lint $(GOLANGCI_VERSION) 설치에 실패했습니다." >&2; exit 1; }

generate:
	go tool templ generate

# 생성 전후의 체크섬을 비교한다. 다르면 *.templ 과 *_templ.go 가 어긋난 것이다.
generate-check:
	@before=$$(find internal -name '*_templ.go' | sort | xargs shasum -a 256); \
	go tool templ generate || exit 1; \
	after=$$(find internal -name '*_templ.go' | sort | xargs shasum -a 256); \
	if [ "$$before" != "$$after" ]; then \
		echo "생성 코드가 최신이 아닙니다. 갱신된 *_templ.go 를 커밋하세요." >&2; exit 1; \
	fi

dev: generate
	@set -a; if [ -f .env ]; then . ./.env; fi; set +a; exec go run ./cmd/pulse-server

test:
	go test -race -count=1 ./...

lint:
	@test -x $(GOLANGCI) || { echo "golangci-lint가 없습니다. 먼저 make tools 를 실행하세요." >&2; exit 1; }
	go vet ./...
	$(GOLANGCI) run

build:
	CGO_ENABLED=0 go build -trimpath -o bin/pulse-server ./cmd/pulse-server
	CGO_ENABLED=0 go build -trimpath -o bin/pulse-agent ./cmd/pulse-agent
