# Payment Processing Platform

[![CI](https://github.com/itsmerizzi/payment-processing-platform/actions/workflows/ci.yml/badge.svg)](https://github.com/itsmerizzi/payment-processing-platform/actions/workflows/ci.yml)

Plataforma **simulada** de processamento de pagamentos em Go (API, workers, PostgreSQL, SQS, Outbox, webhooks), construída por etapas para estudo. O plano completo está em [`docs/plano.md`](docs/plano.md); decisões em [`docs/decisions`](docs/decisions).

Estado atual: etapa 5 — webhooks com assinatura HMAC, retentativas e receptor de teste (sobre retentativas/DLQ e CI da etapa 4, e o Outbox, a fila e o Payment Worker da etapa 3).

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
make up                # constrói e sobe Postgres, migrations, ElasticMQ, API, outbox, worker, webhook-dispatcher e webhook-receiver
make down              # derruba tudo (o volume com os dados é mantido)
```

A API fica em `http://localhost:8080` e o Postgres em `localhost:5433` (usuário/senha/banco `payments` por padrão; sobrescreva com `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, `POSTGRES_PORT`, `API_PORT`). As migrations em `migrations/` rodam sozinhas no `make up` (imagem `migrate/migrate`).

## API

`amount` é em centavos (inteiro) e `currency` é um código ISO 4217 de 3 letras. `callback_url` é opcional (URL `http`/`https` absoluta, até 2048 caracteres, sem `usuário:senha`): se vier, o resultado final é enviado para lá por [webhook](#webhooks); ela entra na comparação da idempotência. Erros têm o formato `{"error": {"code": "...", "message": "..."}}`.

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
              worker ─▶ provedor simulado ─▶ Postgres, na mesma transação:
                                              payments: PROCESSING → APPROVED | DECLINED | FAILED
                                              webhook_deliveries: evento `pending` (só se houver callback_url)
                                                   │
                       webhook-dispatcher ◀────────┘  (FOR UPDATE SKIP LOCKED, backoff, até N tentativas)
                              │
                              ▼  POST assinado
                       servidor do cliente (callback_url)
```

A entrega da fila é *at-least-once*; o worker ignora mensagens de pagamentos já em estado final e usa `UPDATE ... WHERE status = <esperado>`. Detalhes no [ADR 0003](docs/decisions/0003-outbox-e-processamento-assincrono.md).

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

## Webhooks

Com `callback_url`, quando o pagamento chega a `APPROVED`, `DECLINED` ou `FAILED` o worker grava, na mesma transação do estado final, uma linha em `webhook_deliveries` (única por pagamento e tipo). O `webhook-dispatcher` envia as pendentes com `POST` e `Content-Type: application/json`; qualquer 2xx é sucesso. Rede, timeout ou outro status reagendam com backoff exponencial e jitter até `WEBHOOK_MAX_ATTEMPTS`; depois a entrega fica `failed` na tabela, que também é o histórico (`status`, `attempts`, `last_status`, `last_error`). Sem `callback_url` nada é enviado. Decisões e riscos (incluindo SSRF) no [ADR 0005](docs/decisions/0005-webhooks.md).

Corpo (tipos: `payment.approved`, `payment.declined`, `payment.failed`):

```json
{"id":"01a23d09-3a91-7083-8f25-71adf43e2466","type":"payment.approved","created_at":"2026-12-03T17:52:27Z",
 "data":{"payment_id":"01a23d09-39e8-72ba-b133-5a775ea294ca","amount":2000,"currency":"BRL","status":"APPROVED"}}
```

### Como o receptor valida

Cada tentativa traz três headers:

| Header | Conteúdo |
|---|---|
| `Webhook-Id` | id do evento, **o mesmo em todas as tentativas** |
| `Webhook-Timestamp` | segundos Unix do envio (muda a cada tentativa) |
| `Webhook-Signature` | `v1=` + hex(HMAC-SHA256(`WEBHOOK_SECRET`, `<timestamp>.<corpo cru>`)) |

1. Calcule o HMAC sobre o corpo **cru** (os bytes recebidos, antes de interpretar o JSON) e compare em tempo constante.
2. Rejeite se `Webhook-Timestamp` estiver a mais de alguns minutos (ex.: 5) do relógio local, nos dois sentidos: protege contra replay, pois o timestamp faz parte do que foi assinado.
3. **Deduplique por `Webhook-Id`.** A entrega é *at-least-once*: o mesmo evento pode chegar mais de uma vez (resposta perdida, queda do dispatcher). Responda 2xx também para um evento já processado.
4. Responda 2xx rápido (o timeout é `WEBHOOK_TIMEOUT`, 5 s) e processe depois; qualquer outra resposta gera nova tentativa.

Para conferir à mão (`$TS`, `$SIG` e `$BODY` vindos de uma entrega):

```sh
printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET"   # deve ser igual ao que vem depois de "v1="
```

Em Go, [`webhook.Verify`](internal/infrastructure/webhook/signature.go) faz os passos 1 e 2.

### Receptor de teste

O compose sobe `webhook-receiver` (`cmd/webhook-receiver`, porta 9000 só na rede do compose): valida a assinatura, loga `event_id`, `type` e o número da tentativa, e ignora duplicatas. Segredo padrão de dev: `dev-webhook-secret`.

```sh
make up

curl -s -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: webhook-demo-1' \
  -d '{"amount": 1000, "currency": "BRL", "callback_url": "http://webhook-receiver:9000/webhooks"}'

docker compose logs webhook-dispatcher webhook-receiver     # `payment.approved ... signature=valid`
```

Com `amount` `1051` o evento é `payment.declined`. Para ver as retentativas, faça o receptor falhar as 2 primeiras requisições de cada evento e crie outro pagamento:

```sh
WEBHOOK_RECEIVER_FAIL_FIRST=2 docker compose up -d --wait webhook-receiver
# o dispatcher loga `will retry ... retry_in=` com atrasos crescentes e depois `webhook delivered attempt=3`;
# o receptor loga o mesmo event_id nas 3 tentativas
docker compose exec postgres psql -U payments -c "SELECT event_type, status, attempts, last_status FROM webhook_deliveries ORDER BY created_at DESC LIMIT 5"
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
| `WEBHOOK_SECRET` | webhook-dispatcher, webhook-receiver | obrigatória; `dev-webhook-secret` no compose |
| `WEBHOOK_POLL_INTERVAL` | webhook-dispatcher | `1s` (`500ms` no compose) |
| `WEBHOOK_BATCH_SIZE` | webhook-dispatcher | `10` |
| `WEBHOOK_MAX_ATTEMPTS` | webhook-dispatcher | `8` |
| `WEBHOOK_TIMEOUT` | webhook-dispatcher | `5s` |
| `WEBHOOK_BACKOFF_BASE`, `WEBHOOK_BACKOFF_MAX` | webhook-dispatcher | `2s`, `1m` |
| `WEBHOOK_RECEIVER_FAIL_FIRST` | webhook-receiver | `0` (falha as K primeiras requisições de cada evento) |
| `WEBHOOK_TOLERANCE` | webhook-receiver | `5m` (tolerância do timestamp) |

O ElasticMQ fica em `localhost:9324` (`SQS_PORT` muda a porta); as filas `payments` e `payments-dlq` (e a redrive policy) são criadas por [`deployments/elasticmq/elasticmq.conf`](deployments/elasticmq/elasticmq.conf).