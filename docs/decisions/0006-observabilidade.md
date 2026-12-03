# ADR 0006 — Observabilidade: logs, métricas e health

Status: aceita

## Contexto

O fluxo de um pagamento atravessa quatro processos (API, outbox, worker, webhook-dispatcher) e três armazenamentos de estado (Postgres, fila, tabela de webhooks). Sem logs e métricas consistentes, "o pagamento X não saiu de PENDING" exige adivinhar onde olhar. Esta etapa adiciona o mínimo para responder duas perguntas: **o que aconteceu com este pagamento?** (logs) e **o sistema está saudável e vazando para onde?** (métricas).

## Decisão

### Logs

- `log/slog` com handler JSON em stdout, configurado em `observability.SetupLogger(service)` no início de cada `main`. O nível vem de `LOG_LEVEL` (`debug`, `info`, `warn`, `error`; padrão `info`; valor inválido cai em `info` e avisa).
- Campos fixos em todos os serviços: `service`, `time`, `level`, `msg`. Campos de contexto, sempre com o mesmo nome: `payment_id`, `event_id` (id do evento de webhook ou da linha da outbox, conforme o log), `attempt`, `duration_ms`, `error`. Em vez de `err`, usamos `error`.
- **Seguir um pagamento:** `payment_id` aparece nos logs da API (`payment created`, `idempotent replay`, e `GET /payments/{id}`), do outbox (`event published`), do worker (`provider responded`, `payment finalized`, `message processed`) e do webhook-dispatcher (`webhook delivered`, `will retry`). Basta filtrar por ele.
- **API:** o middleware (`interfaces/http`) aceita `X-Request-Id` (até 128 caracteres ASCII imprimíveis; senão gera um UUID) e o devolve no header. Cada requisição gera uma linha `request` com `method`, `route`, `status`, `duration_ms` e `request_id`. Probes (`/healthz`, `/readyz`) logam em `debug`.
- **O que nunca vai para o log:** `WEBHOOK_SECRET`, credenciais, headers, corpo de requisição ou de webhook, `callback_url` e `Idempotency-Key`. Mensagens malformadas da fila entram truncadas (100 bytes) no motivo da DLQ.

### Métricas

`github.com/prometheus/client_golang`, um registry por processo (com as métricas de runtime Go e de processo) e só as métricas daquele serviço. Nomes no padrão Prometheus; labels de baixa cardinalidade (`method`, `route` com o *padrão* da rota e não a URL, `status`, `result`); nunca `payment_id` em label.

| Serviço | Métricas |
|---|---|
| API | `http_requests_total{method,route,status}`, `http_request_duration_seconds{method,route}`, `idempotency_replays_total`, `idempotency_conflicts_total` |
| Outbox | `outbox_events_published_total`, `outbox_publish_failures_total`, `outbox_events_cleaned_total`, `outbox_pending_events` (gauge) |
| Worker | `worker_messages_processed_total{result}` (`approved`, `declined`, `failed`, `dlq`, `retry`), `worker_attempts_total`, `worker_provider_call_duration_seconds{result}` |
| Webhooks | `webhook_deliveries_total{result}` (`delivered`, `retry`, `failed`), `webhook_attempts_total`, `webhook_deliveries_pending` (gauge) |

Os casos de uso não conhecem Prometheus: `application` define portas mínimas (`OutboxMetrics`, `WorkerMetrics`, `WebhookMetrics`, e `Metrics` no pacote `http` da API) com uma implementação nula como padrão, e `infrastructure/observability` implementa as portas com Prometheus. Os gauges de "pendentes" são lidos do banco no momento do scrape (`GaugeFunc`); se o banco falhar, o valor é `NaN`, que aparece no gráfico em vez de um número velho.

Endpoints: a API serve `/metrics` na própria porta (fora do middleware, para o scrape não virar tráfego); outbox, worker e webhook-dispatcher sobem um servidor de administração em `METRICS_ADDR` (padrão `:9100`) com `/metrics`, `/healthz` e `/readyz`.

### Health

- `/healthz`: o processo está vivo; não olha dependências.
- `/readyz`: Postgres responde (API, dispatcher) e Postgres e fila respondem (outbox, worker). Falha com 503.
- Os healthchecks do compose usam `/readyz`, então `make up --wait` só termina com tudo pronto. Um reinício automático por dependência fora do ar seria ruim em produção; lá, liveness usa `/healthz` e readiness usa `/readyz`.

### Prometheus local

O compose tem um serviço `prometheus` no profile `observability` (não sobe com `make up`; `make up-observability` sobe). Scrape a cada 5 s de `api:8080`, `outbox:9100`, `worker:9100` e `webhook-dispatcher:9100`, retenção de 2 dias, UI em `localhost:9090`. Sem Grafana: as queries na UI do Prometheus bastam para estudo.

### Dívidas das etapas anteriores resolvidas junto

- **Testes de integração isolados:** `make test-integration` recria e migra um banco `payments_test` no mesmo Postgres do compose a cada execução e os testes truncam as tabelas no início de cada teste (e recusam rodar em banco cujo nome não termine em `_test`). O ambiente de `make up` não é tocado, e o dispatcher do compose não vê mais entregas de teste.
- **Limpeza da outbox:** o próprio publisher apaga, a cada `OUTBOX_CLEANUP_INTERVAL` (1 min), eventos com `published_at` mais antigo que `OUTBOX_RETENTION` (padrão 7 dias; `0` desliga), em lotes de 100 (`DELETE ... LIMIT` com `SKIP LOCKED`), servidos por um índice parcial (migration 5). Eventos pendentes nunca são apagados.

## Por que Prometheus localmente e como isso mapeia para a AWS

Prometheus é o padrão aberto de métricas: o formato de exposição (`/metrics`) é texto simples, o pull model dispensa configurar destino em cada serviço, e roda com um contêiner. Não custa nada e funciona sem conta na AWS.

Na implantação AWS (fora do escopo desta etapa), a ideia é manter a instrumentação e trocar o destino:

| Local | AWS |
|---|---|
| Logs JSON em stdout (`docker compose logs`) | Logs JSON em stdout viram CloudWatch Logs pelo driver `awslogs` (ECS/Fargate) ou agente; CloudWatch Logs Insights consulta os mesmos campos (`filter payment_id = "..."`) |
| `/metrics` + Prometheus | CloudWatch Container Insights com o CloudWatch agent lendo o `/metrics` (scrape Prometheus), ou Amazon Managed Service for Prometheus; ou publicar com Embedded Metric Format (logs JSON que o CloudWatch converte em métricas) |
| `outbox_pending_events`, `webhook_deliveries_pending` | alarmes do CloudWatch (fila crescendo = consumidor parado) |
| `/healthz`, `/readyz` | health check do target group do ALB e do contêiner ECS |

Como o domínio e os casos de uso só falam com portas de métricas, trocar o destino é trocar o adaptador em `infrastructure/observability`.

## Consequências

- Cada log por pagamento é uma linha em JSON: fácil de filtrar com `grep` e `jq`, e sem parsing no CloudWatch.
- O `request_id` identifica uma requisição da API, mas não é propagado para a fila: o elo entre processos é o `payment_id`. Propagar um id de correlação pela fila ficaria para uma etapa de tracing.
- As métricas ficam em memória do processo: reiniciar zera os contadores (o Prometheus lida com isso em `rate()`/`increase()`).
- `result="retry"` do worker conta cada devolução à fila, então uma falha transitória aparece várias vezes por pagamento; use `worker_attempts_total` para volume total e `result` para o desfecho.
- Fora do escopo: tracing distribuído, Grafana, alertas e Terraform.
