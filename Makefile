GO_IMAGE := golang:1.25-alpine
GO := docker run --rm -v $(CURDIR):/app -w /app -v ppp-gomod:/go/pkg/mod -v ppp-gobuild:/root/.cache/go-build $(GO_IMAGE)
COMPOSE_NETWORK := $(notdir $(CURDIR))_default
PG_USER ?= payments
PG_PASSWORD ?= payments
PG_DB ?= payments

.PHONY: test test-integration fmt fmt-check vet tidy dlq up down

test:
	$(GO) go test ./...

# Runs the integration tests in a golang container on the compose network,
# against the compose Postgres (migrated first) and ElasticMQ.
test-integration:
	docker compose up -d --wait postgres elasticmq
	docker compose run --rm migrate
	docker run --rm --network $(COMPOSE_NETWORK) -v $(CURDIR):/app -w /app \
		-v ppp-gomod:/go/pkg/mod -v ppp-gobuild:/root/.cache/go-build \
		-e DATABASE_URL=postgres://$(PG_USER):$(PG_PASSWORD)@postgres:5432/$(PG_DB)?sslmode=disable \
		-e SQS_ENDPOINT=http://elasticmq:9324 -e AWS_REGION=us-east-1 -e AWS_ACCESS_KEY_ID=dev -e AWS_SECRET_ACCESS_KEY=dev \
		$(GO_IMAGE) go test -tags integration -count=1 ./internal/infrastructure/...

fmt:
	$(GO) gofmt -l -w .

# Fails (without rewriting files) when gofmt would change anything; used by CI.
fmt-check:
	@out=$$($(GO) gofmt -l .); if [ -n "$$out" ]; then echo "gofmt differences in:"; echo "$$out"; exit 1; fi

vet:
	$(GO) go vet ./... && $(GO) go vet -tags integration ./...

tidy:
	$(GO) go mod tidy

# Shows how many messages the dead-letter queue holds and peeks at them
# (VisibilityTimeout=0, so peeking does not hide them from other readers).
SQS_URL ?= http://localhost:$(or $(SQS_PORT),9324)/000000000000/payments-dlq
dlq:
	@echo "payments-dlq:"
	@curl -s "$(SQS_URL)?Action=GetQueueAttributes&AttributeName.1=All" | tr -d '\n' | grep -oE "<Name>ApproximateNumberOfMessages(NotVisible)?</Name>[[:space:]]*<Value>[0-9]+" | sed -E 's/<Name>(.*)<\/Name>[[:space:]]*<Value>/  \1 = /'
	@curl -s "$(SQS_URL)?Action=ReceiveMessage&MaxNumberOfMessages=10&VisibilityTimeout=0&MessageAttributeName.1=All" | tr -d '\n' | grep -oE "<Body>[^<]*</Body>|<Name>dlq_reason</Name>[[:space:]]*<Value>[[:space:]]*<DataType>String</DataType>[[:space:]]*<StringValue>[^<]*" | sed -E 's/<Body>(.*)<\/Body>/  body:   \1/; s/<Name>dlq_reason.*<StringValue>/  reason: /'

up:
	docker compose up -d --build --wait

down:
	docker compose down
