APP := bob
CONFIG ?= config.yaml
BASE_URL ?= http://localhost:8080

.PHONY: help run test curl-health

help:
	@echo "Targets:"
	@echo "  make run                - run bob"
	@echo "  make test               - go vet + go test"
	@echo "  make curl-health        - GET /healthz"
	@echo ""
	@echo "Variables:"
	@echo "  CONFIG=<path>           (default: config.yaml)"
	@echo "  BASE_URL=<url>          (default: http://localhost:8080)"

run:
	set -a; [ ! -f .env ] || . ./.env; set +a; go run ./cmd/$(APP) -config $(CONFIG)

test:
	go vet ./...
	go test ./...

curl-health:
	curl -sS $(BASE_URL)/healthz | jq
