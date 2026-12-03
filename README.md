# Payment Processing Platform

[![CI](https://github.com/itsmerizzi/payment-processing-platform/actions/workflows/ci.yml/badge.svg)](https://github.com/itsmerizzi/payment-processing-platform/actions/workflows/ci.yml)

Plataforma **simulada** de processamento de pagamentos em Go (API, workers, PostgreSQL, SQS, Outbox, webhooks), construída por etapas para estudo. O plano completo está em [`docs/plano.md`](docs/plano.md); decisões em [`docs/decisions`](docs/decisions).

Estado atual: etapa 4 — retentativas com backoff exponencial, DLQ e CI (sobre o Outbox, a fila e o Payment Worker da etapa 3).

## Requisitos

Apenas Docker (com Compose) e `make`. Go não precisa estar instalado: tudo roda na imagem `golang:1.25-alpine`.

## Comandos

```sh
make test              # testes unitários em container
make test-integration  # testes do repositório, do outbox e da fila contra Postgres e ElasticMQ do compose
make fmt               # gofmt (reescreve os arquivos)
make fmt-check         # falha se o gofmt mudaria algo (usado na CI)
make vet               # go vet
make dlq               # quantas mensagens há na DLQ e o que são
make up                # constrói e sobe Postgres, migrations, ElasticMQ, API, outbox e worker
make down              # derruba tudo (o volume com os dados é mantido)
```

A API fica em `http://localhost:8080` e o Postgres em `localhost:5433` (usuário/senha/banco `payments` por padrão; sobrescreva com `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, `POSTGRES_PORT`, `API_PORT`). As migrations em `migrations/` rodam sozinhas no `make up` (imagem `migrate/migrate`).

## API

`amount` é em centavos (inteiro) e `currency` é um código ISO 4217 de 3 letras. Erros têm o formato `{"error": {"code": "...", "message": "..."}}`.

```sh
# Criar pagamento (Idempotency-Key obrigatória) -> 201
curl -i -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: pedido-123' \
  -d '{"amount": 1500, "currency": "BRL"}'

# Mesma chave e mesmo corpo -> 200, mesmo pagamento
curl -i -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: pedido-123' \
  -d '{"amount": 1500, "currency": "BRL"}'

# Mesma chave e corpo diferente -> 422 idempotency_conflict
curl -i -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: pedido-123' \
  -d '{"amount": 999, "currency": "BRL"}'

# Consultar -> 200 (404 se não existir, 400 se o id não for UUID)
curl -i localhost:8080/payments/<id>
```

Veja [ADR 0002](docs/decisions/0002-idempotencia-na-api.md) para as regras de idempotência.

## Fluxo assíncrono

```text
POST /payments ─▶ API ─▶ Postgres: payments (PENDING) + outbox, na mesma transação
                                   │
              outbox publisher ◀───┘  (FOR UPDATE SKIP LOCKED, marca published_at)
                     │
                     ▼
              fila `payments` (ElasticMQ / SQS)
                     │
                     ▼
              worker ─▶ provedor simulado ─▶ Postgres: PROCESSING → APPROVED | DECLINED | FAILED
```

A entrega é *at-least-once*; o worker ignora mensagens de pagamentos já em estado final e usa `UPDATE ... WHERE status = <esperado>`. Detalhes no [ADR 0003](docs/decisions/0003-outbox-e-processamento-assincrono.md).

### Provedor simulado

O resultado depende dos centavos do valor (`amount` é em centavos):

| Final do valor | Resultado |
|---|---|
| `51` (ex.: `1051`) | `DECLINED` |
| `52` (ex.: `1052`) | falha transitória: o worker tenta de novo; após `WORKER_MAX_ATTEMPTS` tentativas o pagamento vira `FAILED` |
| qualquer outro (ex.: `1000`) | `APPROVED` |

### Ver um pagamento sair de `PENDING`

```sh
make up

curl -s -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: demo-1' \
  -d '{"amount": 1000, "currency": "BRL"}'          # status PENDING

curl -s localhost:8080/payments/<id>                 # poucos segundos depois: APPROVED

docker compose logs -f outbox worker                 # publicação e processamento
```

Com `amount` `1051` o resultado é `DECLINED`. Com `1052` o worker falha, tenta de novo com atrasos crescentes (veja `retry_in` nos logs) e, na 5ª tentativa (`WORKER_MAX_ATTEMPTS`), o pagamento fica `FAILED` (~15 s com os padrões).

### Retentativas e DLQ

- **Falha transitória:** a mensagem não é apagada e o worker aplica `ChangeMessageVisibility` com atraso `base * 2^(tentativa-1)`, limitado por `WORKER_BACKOFF_MAX` e com jitter.
- **Tentativas esgotadas** (falha do provedor): pagamento `FAILED` e mensagem apagada. É um resultado, não vai para a DLQ.
- **Mensagem impossível** (malformada, pagamento inexistente): vai direto para `payments-dlq` com o motivo (`dlq_reason`) e é apagada da fila principal.
- **Erro inesperado repetido ou worker caindo:** a redrive policy da fila `payments` (`maxReceiveCount = 10`) move a mensagem para a DLQ.
- `WORKER_MAX_ATTEMPTS` precisa ser menor que `maxReceiveCount`; o worker confere na partida e não sobe se não for. Detalhes no [ADR 0004](docs/decisions/0004-retentativas-e-dlq.md).
- **Outbox publisher:** com a fila fora do ar, os eventos continuam pendentes no Postgres e o processo tenta de novo com backoff (`OUTBOX_BACKOFF_BASE/MAX`).

```sh
# Enviar lixo direto para a fila e ver na DLQ
docker run --rm --network payment-processing-platform_default \
  -e AWS_REGION=us-east-1 -e AWS_ACCESS_KEY_ID=dev -e AWS_SECRET_ACCESS_KEY=dev amazon/aws-cli \
  --endpoint-url http://elasticmq:9324 sqs send-message \
  --queue-url http://elasticmq:9324/000000000000/payments --message-body 'lixo'
make dlq
```

## CI

O workflow [`.github/workflows/ci.yml`](.github/workflows/ci.yml) roda em PRs e pushes na `main`, com os mesmos alvos do Makefile: `make fmt-check` e `make vet`, `make test` e `make test-integration` (Postgres e ElasticMQ via compose).

### Configuração (variáveis de ambiente)

| Variável | Serviço | Padrão |
|---|---|---|
| `SQS_ENDPOINT` | outbox, worker | `http://elasticmq:9324` no compose; vazio usa a SQS real |
| `SQS_QUEUE_NAME` | outbox, worker | `payments` |
| `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | outbox, worker | `us-east-1`, `dev`, `dev` (credenciais falsas de dev) |
| `OUTBOX_POLL_INTERVAL` | outbox | `1s` |
| `OUTBOX_BATCH_SIZE` | outbox | `10` |
| `OUTBOX_BACKOFF_BASE`, `OUTBOX_BACKOFF_MAX` | outbox | `1s`, `30s` |
| `SQS_DLQ_NAME` | worker | `payments-dlq` |
| `WORKER_MAX_ATTEMPTS` | worker | `5` (deve ser menor que o `maxReceiveCount` da fila) |
| `WORKER_BACKOFF_BASE`, `WORKER_BACKOFF_MAX` | worker | `1s`, `30s` |
| `PROVIDER_LATENCY` | worker | `0s` (ex.: `500ms`) |

O ElasticMQ fica em `localhost:9324` (`SQS_PORT` muda a porta); as filas `payments` e `payments-dlq` (e a redrive policy) são criadas por [`deployments/elasticmq/elasticmq.conf`](deployments/elasticmq/elasticmq.conf). Fora do escopo: webhooks (próxima etapa).
