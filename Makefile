APP := bob
CONFIG ?= config.yaml
BASE_URL ?= http://localhost:8080

.PHONY: help run test test-db curl-health

help:
	@echo "Targets:"
	@echo "  make run                - run bob"
	@echo "  make test               - go vet + go test"
	@echo "  make test-db            - go test with a throwaway MariaDB container"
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

test-db:
	docker run -d --rm --name bob-test-db -e MARIADB_ALLOW_EMPTY_ROOT_PASSWORD=1 -p 127.0.0.1:33061:3306 --tmpfs /var/lib/mysql mariadb:10.11
	until docker exec bob-test-db mariadb -h127.0.0.1 -uroot -e 'select 1' >/dev/null 2>&1; do sleep 1; done
	TEST_MYSQL_ADDR=127.0.0.1:33061 go test ./...; rc=$$?; docker stop bob-test-db >/dev/null; exit $$rc

curl-health:
	curl -sS $(BASE_URL)/healthz | jq
