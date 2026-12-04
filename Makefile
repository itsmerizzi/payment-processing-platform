GO_IMAGE := golang:1.25-alpine
# -race needs CGO and a C compiler, which the alpine image does not have.
GO_RACE_IMAGE := golang:1.25
LINT_IMAGE := golangci/golangci-lint:v2.15.0
DOCKER_GO := docker run --rm -v $(CURDIR):/app -w /app -v ppp-gomod:/go/pkg/mod
GO := $(DOCKER_GO) -v ppp-gobuild:/root/.cache/go-build $(GO_IMAGE)
GO_RACE := $(DOCKER_GO) -v ppp-gobuild-race:/root/.cache/go-build $(GO_RACE_IMAGE)
COMPOSE_NETWORK := $(notdir $(CURDIR))_default
PG_USER ?= payments
PG_PASSWORD ?= payments
PG_DB ?= payments
# Integration tests get their own database in the compose Postgres, recreated on every run.
TEST_DB ?= payments_test
TEST_DB_URL := postgres://$(PG_USER):$(PG_PASSWORD)@postgres:5432/$(TEST_DB)?sslmode=disable

# The e2e stack is a separate compose project on other host ports, so it runs
# next to `make up` without touching its containers or data.
E2E_PROJECT := ppp-e2e
E2E := API_PORT=18080 POSTGRES_PORT=15433 SQS_PORT=19324 WEBHOOK_SECRETS=a=e2e-secret-a,b=e2e-secret-b WORKER_BACKOFF_BASE=200ms WORKER_BACKOFF_MAX=1s \
	docker compose -p $(E2E_PROJECT)

# Load test (k6 in Docker) against its own compose project, `ppp-load`, on other
# host ports and with its own Postgres volume: it runs next to `make up` without
# touching its containers or data, and is removed at the end.
#   make loadtest [SCENARIO=constant|ramp|mixed|idempotency] [RATE=20] [DURATION=60] [WORKERS=1] [PROVIDER_LATENCY=200ms]
K6_IMAGE := grafana/k6:1.4.0

.PHONY: loadtest merchant key revoke-key test test-integration test-e2e fmt fmt-check vet lint tidy dlq up up-observability down

# Unit tests with the race detector; the per-package coverage is printed.
test:
	$(GO_RACE) go test -race -cover ./...

# Runs the integration tests in a golang container on the compose network,
# against a fresh, migrated `payments_test` database (the one `make up` uses is
# never touched) and ElasticMQ (the tests create and delete their own queues).
test-integration:
	docker compose up -d --wait postgres elasticmq
	docker compose exec -T postgres psql -U $(PG_USER) -d postgres -v ON_ERROR_STOP=1 \
		-c "DROP DATABASE IF EXISTS $(TEST_DB) WITH (FORCE)" -c "CREATE DATABASE $(TEST_DB)"
	docker compose run --rm migrate -path=/migrations -database="$(TEST_DB_URL)" up
	docker run --rm --network $(COMPOSE_NETWORK) -v $(CURDIR):/app -w /app \
		-v ppp-gomod:/go/pkg/mod -v ppp-gobuild-race:/root/.cache/go-build \
		-e DATABASE_URL="$(TEST_DB_URL)" \
		-e SQS_ENDPOINT=http://elasticmq:9324 -e AWS_REGION=us-east-1 -e AWS_ACCESS_KEY_ID=dev -e AWS_SECRET_ACCESS_KEY=dev \
		$(GO_RACE_IMAGE) go test -race -tags integration -count=1 ./internal/infrastructure/...

# Brings up the whole stack, creates payments over HTTP and checks the final
# state and the webhook the receiver got, then tears everything down.
test-e2e:
	$(E2E) up -d --build --wait && \
	key_a=$$($(E2E) run --rm -T --no-deps api admin create-merchant --name e2e-a --webhook-secret e2e-secret-a 2>/dev/null | sed -n 's/^api_key: //p') && \
	key_b=$$($(E2E) run --rm -T --no-deps api admin create-merchant --name e2e-b --webhook-secret e2e-secret-b 2>/dev/null | sed -n 's/^api_key: //p') && \
	[ -n "$$key_a" ] && [ -n "$$key_b" ] && \
	docker run --rm --network $(E2E_PROJECT)_default -v $(CURDIR):/app -w /app \
		-e API_KEY_A="$$key_a" -e API_KEY_B="$$key_b" \
		-v ppp-gomod:/go/pkg/mod -v ppp-gobuild:/root/.cache/go-build \
		-e API_URL=http://api:8080 -e RECEIVER_URL=http://webhook-receiver:9000 \
		$(GO_IMAGE) go test -tags e2e -count=1 -v ./tests/e2e/...; \
	rc=$$?; [ $$rc -eq 0 ] || $(E2E) logs --no-color --tail=100; $(E2E) down -v; exit $$rc

loadtest:
	K6_IMAGE=$(K6_IMAGE) ./loadtest/run.sh

fmt:
	$(GO) gofmt -l -w .

# Fails (without rewriting files) when gofmt would change anything; used by CI.
fmt-check:
	@out=$$($(GO) gofmt -l .); if [ -n "$$out" ]; then echo "gofmt differences in:"; echo "$$out"; exit 1; fi

vet:
	$(GO) go vet ./... && $(GO) go vet -tags integration,e2e ./...

lint:
	docker run --rm -v $(CURDIR):/app -w /app -v ppp-gomod:/go/pkg/mod -v ppp-golangci:/root/.cache $(LINT_IMAGE) golangci-lint run

tidy:
	$(GO) go mod tidy

# Shows how many messages the dead-letter queue holds and peeks at them
# (VisibilityTimeout=0, so peeking does not hide them from other readers).
SQS_URL ?= http://localhost:$(or $(SQS_PORT),9324)/000000000000/payments-dlq
dlq:
	@echo "payments-dlq:"
	@curl -s "$(SQS_URL)?Action=GetQueueAttributes&AttributeName.1=All" | tr -d '\n' | grep -oE "<Name>ApproximateNumberOfMessages(NotVisible)?</Name>[[:space:]]*<Value>[0-9]+" | sed -E 's/<Name>(.*)<\/Name>[[:space:]]*<Value>/  \1 = /'
	@curl -s "$(SQS_URL)?Action=ReceiveMessage&MaxNumberOfMessages=10&VisibilityTimeout=0&MessageAttributeName.1=All" | tr -d '\n' | grep -oE "<Body>[^<]*</Body>|<Name>dlq_reason</Name>[[:space:]]*<Value>[[:space:]]*<DataType>String</DataType>[[:space:]]*<StringValue>[^<]*" | sed -E 's/<Body>(.*)<\/Body>/  body:   \1/; s/<Name>dlq_reason.*<StringValue>/  reason: /'

# Merchants and API keys (needs `make up`). The key and the webhook secret are
# printed once. WEBHOOK_SECRET is optional and for dev only: it makes the secret
# known, e.g. the one the compose webhook-receiver trusts (dev-webhook-secret).
#   make merchant NAME=loja1 [WEBHOOK_SECRET=dev-webhook-secret]
#   make key MERCHANT=<merchant id>
#   make revoke-key KEY=<key id or prefix>
merchant:
	@test -n "$(NAME)" || { echo "usage: make merchant NAME=<name> [WEBHOOK_SECRET=<dev secret>]"; exit 1; }
	@docker compose run --rm -T --no-deps api admin create-merchant --name "$(NAME)" $(if $(WEBHOOK_SECRET),--webhook-secret "$(WEBHOOK_SECRET)")

key:
	@test -n "$(MERCHANT)" || { echo "usage: make key MERCHANT=<merchant id>"; exit 1; }
	@docker compose run --rm -T --no-deps api admin create-key --merchant "$(MERCHANT)"

revoke-key:
	@test -n "$(KEY)" || { echo "usage: make revoke-key KEY=<key id or prefix>"; exit 1; }
	@docker compose run --rm -T --no-deps api admin revoke-key --key "$(KEY)"

up:
	docker compose up -d --build --wait

# Same stack plus Prometheus (http://localhost:9090).
up-observability:
	docker compose --profile observability up -d --build --wait

down:
	docker compose --profile observability down
