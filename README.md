# Payment Processing Platform

[![CI](https://github.com/itsmerizzi/payment-processing-platform/actions/workflows/ci.yml/badge.svg)](https://github.com/itsmerizzi/payment-processing-platform/actions/workflows/ci.yml)

Plataforma **simulada** de processamento de pagamentos em Go (API, workers, PostgreSQL, SQS, Outbox, webhooks), construída por etapas para estudo. O plano completo está em [`docs/plano.md`](docs/plano.md); decisões em [`docs/decisions`](docs/decisions).

Estado atual: etapa 7 — lojistas (merchants) e chaves de API: cada requisição se autentica e tudo é isolado por lojista (sobre a qualidade da etapa 6: testes isolados e end-to-end, logs JSON, métricas Prometheus e health checks; os webhooks da etapa 5, retentativas/DLQ e CI da etapa 4, e o Outbox, a fila e o Payment Worker da etapa 3).

## Requisitos

Apenas Docker (com Compose) e `make`. Go não precisa estar instalado: tudo roda em imagens `golang:1.25-alpine` (formatação, vet, build) e `golang:1.25` (testes com `-race`, que precisam de CGO).

## Comandos

```sh
make test              # testes unitários com -race e cobertura por pacote
make test-integration  # testes do repositório, do outbox e da fila: banco payments_test próprio (recriado a cada execução) + ElasticMQ do compose
make test-e2e          # sobe o compose (projeto ppp-e2e, outras portas), cria dois lojistas, cria pagamentos por HTTP, confere estado, isolamento e o webhook de cada lojista, derruba
make fmt               # gofmt (reescreve os arquivos)
make fmt-check         # falha se o gofmt mudaria algo (usado na CI)
make vet               # go vet
make lint              # golangci-lint (versão fixada no Makefile, config em .golangci.yml)
make merchant NAME=loja1 # cria um lojista e a primeira chave de API (veja "Lojistas e chaves de API")
make key MERCHANT=<id> # emite outra chave para o lojista
make revoke-key KEY=<id ou prefixo> # revoga uma chave
make dlq               # quantas mensagens há na DLQ e o que são
make up                # constrói e sobe Postgres, migrations, ElasticMQ, API, outbox, worker, webhook-dispatcher e webhook-receiver
make up-observability  # o mesmo, mais o Prometheus em http://localhost:9090
make down              # derruba tudo, inclusive o Prometheus (o volume com os dados é mantido)
```

A API fica em `http://localhost:8080` e o Postgres em `localhost:5433` (usuário/senha/banco `payments` por padrão; sobrescreva com `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, `POSTGRES_PORT`, `API_PORT`). As migrations em `migrations/` rodam sozinhas no `make up` (imagem `migrate/migrate`).

## Lojistas e chaves de API

Todo pagamento pertence a um lojista e toda chamada a `/payments*` traz `Authorization: Bearer <chave>`. Sem o header, com formato errado, chave desconhecida ou revogada: `401` com o JSON de erro padrão (`unauthorized`). `/healthz`, `/readyz` e `/metrics` não pedem chave. Consultar o pagamento de outro lojista devolve `404`, igual a um id que não existe. A `Idempotency-Key` vale por lojista: dois lojistas podem usar a mesma. Detalhes em [ADR 0007](docs/decisions/0007-merchants-e-autenticacao.md).

Não há endpoint de administração: lojistas e chaves são criados pelo binário `cmd/admin` (na mesma imagem), com a stack no ar (`make up`). A chave e o segredo de webhook aparecem **uma única vez**; o banco guarda só o hash da chave.

```sh
make merchant NAME=loja1
# merchant_id: 01a2...      key_id: 01a2...
# api_key: ppp_sk_...       webhook_secret: whsec_...

export API_KEY=ppp_sk_...                       # a chave impressa acima
curl -s localhost:8080/payments/<id> -H "Authorization: Bearer $API_KEY"

make key MERCHANT=<merchant_id>                 # outra chave para o mesmo lojista
make revoke-key KEY=<key_id ou prefixo>         # revoga (o prefixo `ppp_sk_xxxxxxxx` aparece nos logs)
```

Só para desenvolvimento, `WEBHOOK_SECRET=<segredo> make merchant NAME=loja1` fixa um segredo de webhook conhecido, em vez de um aleatório. Com `WEBHOOK_SECRET=dev-webhook-secret` o `webhook-receiver` do compose aceita os webhooks desse lojista.

Volumes de desenvolvimento antigos: a migration 6 cria o lojista `legacy` e passa para ele os pagamentos já existentes (ele não tem chave; use `docker compose exec postgres psql -U payments -c "select id from merchants where name = 'legacy'"` e `make key MERCHANT=<id>` se precisar lê-los pela API).

## API

`amount` é em centavos (inteiro) e `currency` é um código ISO 4217 de 3 letras. `callback_url` é opcional (URL `http`/`https` absoluta, até 2048 caracteres, sem `usuário:senha`): se vier, o resultado final é enviado para lá por [webhook](#webhooks); ela entra na comparação da idempotência. Erros têm o formato `{"error": {"code": "...", "message": "..."}}`.

```sh
# Criar pagamento (Idempotency-Key obrigatória) -> 201
curl -i -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Idempotency-Key: pedido-123' \
  -d '{"amount": 1500, "currency": "BRL"}'

# Mesma chave e mesmo corpo -> 200, mesmo pagamento
curl -i -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Idempotency-Key: pedido-123' \
  -d '{"amount": 1500, "currency": "BRL"}'

# Mesma chave e corpo diferente -> 422 idempotency_conflict
curl -i -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Idempotency-Key: pedido-123' \
  -d '{"amount": 999, "currency": "BRL"}'

# Consultar -> 200 (404 se não existir, 400 se o id não for UUID)
curl -i localhost:8080/payments/<id> -H "Authorization: Bearer $API_KEY"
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
  -H 'Content-Type: application/json' -H "Authorization: Bearer $API_KEY" -H 'Idempotency-Key: demo-1' \
  -d '{"amount": 1000, "currency": "BRL"}'          # status PENDING

curl -s localhost:8080/payments/<id> -H "Authorization: Bearer $API_KEY"   # poucos segundos depois: APPROVED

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
| `Webhook-Signature` | `v1=` + hex(HMAC-SHA256(segredo de webhook do lojista, `<timestamp>.<corpo cru>`)) |

1. Calcule o HMAC sobre o corpo **cru** (os bytes recebidos, antes de interpretar o JSON) e compare em tempo constante.
2. Rejeite se `Webhook-Timestamp` estiver a mais de alguns minutos (ex.: 5) do relógio local, nos dois sentidos: protege contra replay, pois o timestamp faz parte do que foi assinado.
3. **Deduplique por `Webhook-Id`.** A entrega é *at-least-once*: o mesmo evento pode chegar mais de uma vez (resposta perdida, queda do dispatcher). Responda 2xx também para um evento já processado.
4. Responda 2xx rápido (o timeout é `WEBHOOK_TIMEOUT`, 5 s) e processe depois; qualquer outra resposta gera nova tentativa.

Para conferir à mão (`$TS`, `$SIG` e `$BODY` vindos de uma entrega):

```sh
printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$SEGREDO_DO_LOJISTA"   # deve ser igual ao que vem depois de "v1="
```

Em Go, [`webhook.Verify`](internal/infrastructure/webhook/signature.go) faz os passos 1 e 2.

### Receptor de teste

O compose sobe `webhook-receiver` (`cmd/webhook-receiver`, porta 9000 só na rede do compose): valida a assinatura, loga `event_id`, `type` e o número da tentativa, e ignora duplicatas. `GET /events?payment_id=<id>` lista os eventos aceitos (usado pelo teste end-to-end). Ele confere a assinatura com os segredos de `WEBHOOK_SECRETS` (`rótulo=segredo`, um por lojista; padrão do compose: `dev=dev-webhook-secret`, o que `WEBHOOK_SECRET=dev-webhook-secret make merchant NAME=loja1` usa), tenta um por um e registra o rótulo do que validou (`merchant` em `/events`); assinatura que nenhum valida é `401`.

```sh
make up

curl -s -X POST localhost:8080/payments \
  -H 'Content-Type: application/json' -H "Authorization: Bearer $API_KEY" -H 'Idempotency-Key: webhook-demo-1' \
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

## Observabilidade

Decisões e mapeamento para a AWS no [ADR 0006](docs/decisions/0006-observabilidade.md).

### Logs

Todos os serviços escrevem JSON em stdout (`slog`), com `service` e campos de contexto de nomes fixos: `payment_id`, `event_id`, `attempt`, `duration_ms`, `error`. O nível vem de `LOG_LEVEL` (`debug`, `info`, `warn`, `error`; padrão `info`). A API aceita `X-Request-Id` (ou gera um) e o devolve no header; cada requisição vira uma linha `request` com método, rota, status e duração. Segredos, headers e corpos não são logados.

Para seguir um pagamento por API, outbox, worker e webhook-dispatcher, filtre pelo `payment_id` (o `sort` ordena pelo `time`, que abre cada linha):

```sh
ID=<payment_id>
docker compose logs --no-log-prefix | grep "$ID" | sort | jq -r '[.time[11:23], .service, .msg, (.attempt // "" | tostring)] | join("  ")'
```

```text
18:50:02.296  api  payment created
18:50:02.588  outbox  event published
18:50:02.595  worker  provider responded
18:50:02.596  worker  payment finalized
18:50:02.596  worker  message processed
18:50:09.271  webhook-receiver  webhook accepted
18:50:09.271  webhook-dispatcher  webhook delivered
```

Sem `jq`, `docker compose logs | grep <id>` já mostra as linhas. Para uma requisição específica da API: `docker compose logs api | grep <request_id>`.

### Métricas e health

A API expõe `/metrics` na porta 8080; outbox, worker e webhook-dispatcher expõem `/metrics`, `/healthz` e `/readyz` em `:9100` (`METRICS_ADDR`), só na rede do compose. `/healthz` diz que o processo está vivo; `/readyz` confere Postgres (e a fila, no outbox e no worker) e é o que os healthchecks do compose usam. A API também tem `/readyz` (503 sem banco).

| Serviço | Métricas |
|---|---|
| API | `http_requests_total{method,route,status}`, `http_request_duration_seconds`, `idempotency_replays_total`, `idempotency_conflicts_total` |
| Outbox | `outbox_events_published_total`, `outbox_publish_failures_total`, `outbox_events_cleaned_total`, `outbox_pending_events` |
| Worker | `worker_messages_processed_total{result}` (`approved`, `declined`, `failed`, `dlq`, `retry`), `worker_attempts_total`, `worker_provider_call_duration_seconds{result}` |
| Webhooks | `webhook_deliveries_total{result}` (`delivered`, `retry`, `failed`), `webhook_attempts_total`, `webhook_deliveries_pending` |

```sh
make up-observability      # Prometheus em http://localhost:9090 (Status > Targets mostra os 4 serviços)
```

Queries úteis (na UI ou com `curl -s localhost:9090/api/v1/query --data-urlencode 'query=...'`):

```text
sum by (route, status) (increase(http_requests_total[5m]))                         # requisições por rota e status
histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket[5m])))   # p95 de latência da API
sum by (result) (increase(worker_messages_processed_total[5m]))                    # desfechos dos pagamentos
sum(rate(worker_messages_processed_total{result="retry"}[5m])) / sum(rate(worker_attempts_total[5m]))   # fração de tentativas que falham
outbox_pending_events                                                              # > 0 por muito tempo: publisher parado ou fila fora do ar
webhook_deliveries_pending                                                         # entregas esperando (cliente fora do ar?)
sum by (result) (increase(webhook_deliveries_total[5m]))                           # entregues, retentativas e falhas
increase(idempotency_conflicts_total[1h])                                          # clientes reusando chave com outro corpo
```

### Limpeza da outbox

O outbox publisher apaga, a cada `OUTBOX_CLEANUP_INTERVAL`, os eventos já publicados há mais de `OUTBOX_RETENTION` (7 dias; `0` desliga), em lotes de 100. Eventos pendentes nunca são apagados.

## Teste de carga

Scripts [k6](https://k6.io) em [`loadtest/`](loadtest/) (imagem `grafana/k6` fixada no Makefile; nada é instalado no host). `make loadtest` sobe um projeto compose próprio (`ppp-load`: outras portas, volume de Postgres próprio, com Prometheus), cria um lojista, roda o k6 amostrando fila, outbox, conexões do Postgres e `docker stats`, espera o backlog esvaziar e derruba tudo (`down -v`). O ambiente do `make up` não é tocado. Resultados em `.tmp/loadtest/<nome>/` (ignorado pelo git). A chave de API do lojista é gerada a cada execução e passada ao k6 por variável de ambiente; não é gravada em arquivo.

```sh
make loadtest                                              # constant, 20 req/s por 60 s, 1 worker, provedor com 200 ms
make loadtest SCENARIO=ramp RATE=40 DURATION=100           # rampa de 0,25x a 2x RATE
make loadtest SCENARIO=mixed RATE=100 WORKERS=2 WORKER_CONCURRENCY=20
make loadtest SCENARIO=idempotency RATE=100
```

| Variável | Padrão | O que faz |
|---|---|---|
| `SCENARIO` | `constant` | `constant`, `ramp` (0,25x a 2x `RATE`), `mixed` (70% criação, 30% consulta), `idempotency` (poucas chaves, quase tudo repetição) |
| `RATE` | `20` | requisições por segundo do cenário (a sonda ponta a ponta soma `PROBE_RATE`) |
| `DURATION` | `60` | duração em segundos (o k6 só termina quando a sonda vê seus pagamentos finalizados) |
| `WORKERS` | `1` | réplicas do worker (`--scale worker=N`) |
| `PROVIDER_LATENCY` | `200ms` | latência do provedor simulado |
| `WORKER_CONCURRENCY`, `OUTBOX_POLL_INTERVAL`, `OUTBOX_BATCH_SIZE`, `WEBHOOK_BATCH_SIZE`... | os do compose | repassados ao compose |
| `MAX_VUS`, `PROBE_RATE`, `P95_MS`, `E2E_P95_S`, `NAME` | `200`, `1`, `500`, `10`, automático | VUs máximas do k6, sonda (por segundo), limiares de p95 da criação (ms) e do tempo até o estado final (s), nome da pasta de resultados |

Cada criação usa uma `Idempotency-Key` única e envia `callback_url` para o `webhook-receiver` do compose (o fluxo de webhook também é exercitado). Os limiares do k6 (taxa de erro < 1%, p95 de criação, nenhuma iteração descartada, p95 e nenhum timeout da sonda) fazem o comando sair com erro quando estouram. Números, gargalos e recomendações: [relatório de desempenho](docs/performance/0001-linha-de-base.md).

## CI

O workflow [`.github/workflows/ci.yml`](.github/workflows/ci.yml) roda em PRs e pushes na `main`, com os mesmos alvos do Makefile, em jobs separados: formatação, vet e `make lint`; testes unitários com `-race` (a cobertura por pacote vai para o resumo do job); testes de integração (Postgres e ElasticMQ via compose); e o teste end-to-end (`make test-e2e`).

### Configuração (variáveis de ambiente)

| Variável | Serviço | Padrão |
|---|---|---|
| `SQS_ENDPOINT` | outbox, worker | `http://elasticmq:9324` no compose; vazio usa a SQS real |
| `SQS_QUEUE_NAME` | outbox, worker | `payments` |
| `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | outbox, worker | `us-east-1`, `dev`, `dev` (credenciais falsas de dev) |
| `OUTBOX_POLL_INTERVAL` | outbox | `1s` (`200ms` no compose: a latência ponta a ponta p95 caiu de 2,3 s para 0,5 s, ver [relatório de desempenho](docs/performance/0001-linha-de-base.md)) |
| `OUTBOX_BATCH_SIZE` | outbox | `10` |
| `OUTBOX_BACKOFF_BASE`, `OUTBOX_BACKOFF_MAX` | outbox | `1s`, `30s` |
| `OUTBOX_RETENTION` | outbox | `168h` (7 dias); `0` não apaga nada |
| `OUTBOX_CLEANUP_INTERVAL` | outbox | `1m` |
| `LOG_LEVEL` | todos | `info` (`debug`, `info`, `warn`, `error`) |
| `METRICS_ADDR` | outbox, worker, webhook-dispatcher | `:9100` |
| `PROMETHEUS_PORT` | compose (profile `observability`) | `9090` |
| `SQS_DLQ_NAME` | worker | `payments-dlq` |
| `WORKER_MAX_ATTEMPTS` | worker | `5` (deve ser menor que o `maxReceiveCount` da fila) |
| `WORKER_CONCURRENCY` | worker | `1` (laços de recebimento em paralelo por processo) |
| `WORKER_BACKOFF_BASE`, `WORKER_BACKOFF_MAX` | worker | `1s`, `30s` |
| `PROVIDER_LATENCY` | worker | `0s` (ex.: `500ms`) |
| `WEBHOOK_SECRETS` | webhook-receiver | obrigatória, `rótulo=segredo[,rótulo=segredo...]`; `dev=dev-webhook-secret` no compose (o dispatcher não tem mais segredo: usa o de cada lojista) |
| `WEBHOOK_POLL_INTERVAL` | webhook-dispatcher | `1s` (`500ms` no compose) |
| `WEBHOOK_BATCH_SIZE` | webhook-dispatcher | `10` |
| `WEBHOOK_MAX_ATTEMPTS` | webhook-dispatcher | `8` |
| `WEBHOOK_TIMEOUT` | webhook-dispatcher | `5s` |
| `WEBHOOK_BACKOFF_BASE`, `WEBHOOK_BACKOFF_MAX` | webhook-dispatcher | `2s`, `1m` |
| `WEBHOOK_RECEIVER_FAIL_FIRST` | webhook-receiver | `0` (falha as K primeiras requisições de cada evento) |
| `WEBHOOK_TOLERANCE` | webhook-receiver | `5m` (tolerância do timestamp) |

O ElasticMQ fica em `localhost:9324` (`SQS_PORT` muda a porta); as filas `payments` e `payments-dlq` (e a redrive policy) são criadas por [`deployments/elasticmq/elasticmq.conf`](deployments/elasticmq/elasticmq.conf).