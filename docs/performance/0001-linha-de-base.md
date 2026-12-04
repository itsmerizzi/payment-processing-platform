# Desempenho 0001 — Linha de base com k6

Data: 2026-12-04. Objetivo: saber quanto o sistema aguenta numa máquina de desenvolvimento, onde ele gargala e o que isso diz sobre o dimensionamento na AWS. Os números são **desta máquina e de um provedor simulado**; servem para comparar configurações e achar gargalos, não como promessa de capacidade.

## Máquina e configuração

- Notebook Intel Core i5-1334U (12 threads), 15 GB de RAM (cerca de 10 GB ocupados por outros programas durante os testes), Docker 29.8, Linux 7.0.
- Tudo na mesma máquina, no projeto compose `ppp-load`: Postgres 17, ElasticMQ (stand-in da SQS), API, outbox, worker(s), webhook-dispatcher, webhook-receiver e Prometheus, mais o k6 em contêiner. O gerador de carga divide a CPU com o sistema testado.
- Provedor simulado com `PROVIDER_LATENCY=200ms`; cerca de 5% dos pagamentos terminam em DECLINED. Toda criação leva `callback_url` para o receptor do compose, então o fluxo de webhook também roda. `LOG_LEVEL=warn`.
- Padrões do compose, salvo menção: `OUTBOX_BATCH_SIZE=10`, `OUTBOX_POLL_INTERVAL=1s` (nas execuções marcadas com *poll 200ms*, 200 ms), `WEBHOOK_BATCH_SIZE=10`, `WEBHOOK_POLL_INTERVAL=500ms`, pool do pgx no padrão (máx. 12 conexões por processo nesta máquina), fila com visibilidade de 5 s.
- k6 1.4.0. Além da carga, uma **sonda ponta a ponta** (1 pagamento/s) cria um pagamento e faz GET a cada 250 ms até o estado final; o tempo medido é `e2e_final_seconds`. A sonda também cria pagamentos: a taxa total é `RATE + 1`. Com isso o polling fica em ~4 GET/s, desprezível.
- Limiares (o k6 sai com código 99 quando estoura): erro < 1%, p95 de criação < 500 ms, nenhuma iteração descartada pelo k6, p95 ponta a ponta < 10 s, nenhum timeout da sonda (60 s).
- Métricas: Prometheus do compose (`outbox_pending_events`, `webhook_deliveries_pending`, `worker_*`, `http_request_duration_seconds`), profundidade da fila lida da API do ElasticMQ, conexões de `pg_stat_activity` e `docker stats`, amostrados a cada 5 s por `loadtest/run.sh`.

Cada execução dura 40 a 100 s de carga. Como a sonda só termina quando seus pagamentos ficam finais, o k6 termina junto com o backlog: o "tempo de drenagem" depois dele é sempre ~0 e o atraso do backlog aparece no p95 ponta a ponta.

## Resultados

### Linha de base: 1 worker, antes da correção (`WORKER_CONCURRENCY` não existia)

| Execução | Taxa total | Processados/s | p95 criação (k6) | p95 ponta a ponta | Resultado |
|---|---|---|---|---|---|
| constant 3+1 | 4/s | 3,9 | 10,9 ms | 1,5 s | passou |
| constant 4+1 | 5/s | 4,7 | 11,0 ms | 3,3 s | passou (no limite) |
| constant 4+2 (sonda a 2/s) | 6/s | 4,7 | — | 14,6 s | **falhou** |
| ramp 2→16 (+2, sonda a 2/s) | 4→18/s | 4,65 | 10,6 ms | 38,0 s | **falhou** |

**Maior taxa sustentável com 1 worker: ~5 pagamentos/s**, igual a 1 ÷ (200 ms do provedor + ~15 ms de banco). A API ficou em 5 a 9% de CPU e p95 de 11 ms durante todo o teste; o que cresce é a fila (centenas de mensagens) e o tempo até o estado final.

### Escala horizontal (`--scale worker=N`, concorrência 1, antes da correção)

| Workers | Taxa total | Processados/s | p95 ponta a ponta | Resultado | Teto teórico (N × 4,7) |
|---|---|---|---|---|---|
| 1 | 5/s | 4,7 | 3,3 s | passou | 4,7/s |
| 2 | 15/s | 9,6 | 30,5 s | **falhou** (fila chegou a 231) | 9,4/s |
| 4 | 15/s | 14,4 | 2,5 s | passou | 18,8/s |
| 4 | 24/s | 19,3 | 14,3 s | **falhou** | 18,8/s |

A vazão é linear no número de workers (±3%). CPU dos workers < 6% em todos os casos: cada réplica passa quase todo o tempo esperando o provedor, então réplicas só para ganhar concorrência de I/O são um desperdício de tarefa (ver a correção abaixo).

### Depois da correção: `WORKER_CONCURRENCY` (1 processo de worker)

| Execução | Concorrência | Taxa total | Processados/s | p95 criação (k6) | p95 ponta a ponta | Resultado |
|---|---|---|---|---|---|---|
| ramp 5→40 (+1) | 10 | até 41/s | 18,0 (média da rampa) | 10,7 ms | 2,5 s | passou |
| ramp 15→120 (+1) | 40 | até 121/s | 50,8 (média) | 2,1 ms | 2,3 s | passou |
| constant 100+1 | 40 | 101/s | 99,1 | 2,1 ms | 2,8 s | passou |
| constant 250+1 | 80 | 251/s | 247,0 | 2,3 ms | 2,8 s | passou |
| mixed 100 (70% criar, 30% consultar) | 10 | ~70 criações/s + 30 GET/s | 48,5 | 2,0 ms | 27,7 s | **falhou** (50 = 10 ÷ 0,2 s é o teto) |
| mixed 100 | 20 | idem | 67,7 | 2,1 ms | 2,8 s | passou |
| idempotency 100 (200 chaves) | 10 | 100/s | 1,4 | 1,6 ms | 1,3 s | passou: 5.801 das 6.259 requisições foram repetições (200) |

Capacidade medida do worker: **concorrência × 5 pagamentos/s** (200 ms de provedor), sem sinal de teto até 250/s em um único processo. A repetição de idempotência custa o mesmo que uma criação para a API (p95 1,6 ms) e não gera trabalho no resto do pipeline.

### Detalhe do ponto mais alto (constant 250+1, concorrência 80, 1 worker)

| Medida | Valor |
|---|---|
| API, p95 de `POST /payments` | 2,3 ms (Prometheus: 4,8 ms por causa dos buckets do histograma) |
| Publicação do outbox | 241/s; `outbox_pending_events` chegou a 204 e voltou a 0 |
| `webhook_deliveries_pending` | chegou a 189 e voltou a ~0 depois da carga |
| Chamada ao provedor | média 200,2 ms (o simulador não adiciona atraso) |
| Conexões no Postgres | 28 no pico, 6 ativas |
| CPU máxima (docker stats, % de 1 núcleo) | ElasticMQ 76%, Postgres 58%, worker 37%, API 24%, outbox 19%, dispatcher 12% |

Nenhum componente chegou a 100% de um núcleo. O primeiro a se aproximar do limite é o **ElasticMQ**, que é só o substituto local da SQS (JVM nativo, usa um núcleo); esse número não vale para a SQS real. Em seguida vêm o Postgres e o worker.

## Gargalos encontrados

1. **Worker serial (o grande).** Cada processo tratava uma mensagem por vez, então a vazão por processo era 1 ÷ latência do provedor (~5/s a 200 ms), com a CPU parada. Corrigido com `WORKER_CONCURRENCY` (abaixo).
2. **Atraso do outbox publisher.** `OUTBOX_POLL_INTERVAL=1s` soma até 1 s ao tempo de cada pagamento quando o lote não está cheio. Sem carga o p95 ponta a ponta era 2,3 s para uma operação que leva 0,2 s de provedor. Corrigido no compose (abaixo).
3. **Fila local (ElasticMQ)** é o primeiro componente próximo de um núcleo inteiro a 250/s. Na AWS isso some (a SQS escala sozinha), mas a latência da SQS real (dezenas de ms por chamada) não foi medida aqui.
4. **Backlogs de curta duração** em `outbox_pending_events` (até 204) e `webhook_deliveries_pending` (até 189) a 250/s: o outbox envia um evento por chamada à fila e o dispatcher trata lotes de 10 com intervalo de 500 ms. Ambos se recuperaram, mas são os próximos candidatos se a taxa subir várias vezes.
5. **Postgres:** nenhum índice faltando apareceu (a API respondeu em ~2 ms com 250 gravações/s). Conexões: cada processo abre até 12, no pico foram 28; com várias tarefas na AWS isso precisa ser dimensionado (ver recomendações).

## O que foi corrigido (cada item com antes e depois)

- **`WORKER_CONCURRENCY`** (padrão 1, sem mudar o comportamento atual): vários laços de recebimento no mesmo processo, cada um tratando seu lote de 10 mensagens em série, então o tempo de uma mensagem em voo continua o mesmo (a visibilidade de 5 s não é afetada). Antes: 1 worker, ~4,7/s e a rampa a 16/s falhou com p95 ponta a ponta de 38 s. Depois: 1 worker com concorrência 80 sustentou 247/s com p95 ponta a ponta de 2,8 s.
- **`OUTBOX_POLL_INTERVAL` 1s → 200ms no compose** (o padrão do código continua 1s): 20 pagamentos/s, concorrência 10. Antes: p95 ponta a ponta 2,27 s (média 1,35 s). Depois: 0,51 s (média 0,45 s). CPU do Postgres igual (12,6% contra 12,1%); o custo é uma consulta leve a mais por 200 ms com o outbox vazio.
- **Prometheus com `dns_sd_configs` para o worker:** com `--scale worker=N`, o `static_configs` só raspava uma réplica.

Nada maior foi mexido: batch do outbox, envio em paralelo à fila e tamanho do pool ficaram só como recomendação, porque nenhum deles limitou o sistema nos testes.

## Recomendações para a AWS

Fórmulas simples, válidas enquanto o provedor real for o gargalo de espera:

- **Worker:** vazão por tarefa ≈ `WORKER_CONCURRENCY ÷ latência do provedor`. Com 300 ms de provedor e concorrência 20, uma tarefa dá ~65 pagamentos/s; para 500/s seriam 8 a 10 tarefas, com folga. Escolha a concorrência olhando as conexões do banco (com concorrência 80 o worker teve só 6 conexões ativas de 28 no total, então o pool de 12 não foi limite nos testes, mas isso depende do tempo de gravação), e a quantidade de tarefas pela disponibilidade (mínimo 2, em zonas diferentes). Escalar por `ApproximateNumberOfMessagesVisible` da SQS (e não por CPU, que fica < 40% mesmo saturado).
- **Fargate:** o worker usou 37% de um núcleo a 247/s; 0,5 vCPU e 1 GB por tarefa de worker são suficientes para começar. API, outbox e dispatcher cabem em 0,25 a 0,5 vCPU cada nessa faixa.
- **Outbox:** manter 1 réplica basta até algumas centenas de eventos/s (o publisher usa `SKIP LOCKED`, então 2 réplicas funcionam para disponibilidade). Se passar de ~500/s, enviar com `SendMessageBatch` (10 por chamada) é a primeira melhoria.
- **Banco:** a 250 pagamentos/s o Postgres usou 58% de um núcleo e 28 conexões, em 1 gravação por etapa. RDS com 2 vCPU (por exemplo `db.t4g.medium` ou `db.m6g.large`) tende a ser suficiente para essa faixa; use RDS Proxy ou limite `pool_max_conns` por processo quando houver dezenas de tarefas, porque o padrão de 12 por processo estoura rápido o `max_connections`. Os dados crescem rápido (2 linhas por pagamento mais webhooks): mantenha `OUTBOX_RETENTION` baixo e planeje retenção para `payments` e `webhook_deliveries`.
- **Latência:** com `OUTBOX_POLL_INTERVAL=200ms` o tempo até o estado final foi ~0,5 s (+ a latência do provedor real). Para menos que isso seria preciso publicar na fila sem polling, o que é uma mudança de arquitetura, não de configuração.
- **Webhook-dispatcher:** monitorar `webhook_deliveries_pending`; ao chegar a milhares de eventos/s, aumentar `WEBHOOK_BATCH_SIZE` e réplicas antes de mexer em qualquer outra coisa.
- **Medir de novo na AWS:** SQS real, RDS real e provedor real (com cauda de latência, não 200 ms fixos) mudam os números; repita `make loadtest`-equivalente contra um ambiente de staging antes de fixar tamanhos. Não foram medidos aqui: taxas de falha do provedor (retentativas e DLQ sob carga), webhooks do cliente lentos, falha de réplicas durante a carga e testes longos (horas).

## Como reproduzir

```sh
make loadtest SCENARIO=constant RATE=4 DURATION=60                                  # linha de base, 1 worker
make loadtest SCENARIO=constant RATE=14 DURATION=60 WORKERS=4                       # escala horizontal
WORKER_CONCURRENCY=80 MAX_VUS=800 make loadtest SCENARIO=constant RATE=250 DURATION=60
OUTBOX_POLL_INTERVAL=1s make loadtest SCENARIO=constant RATE=20 DURATION=40 WORKER_CONCURRENCY=10   # antes da mudança do poll
```

Cada execução grava `k6.txt`, `k6-summary.json`, `samples.csv` (outbox, fila, conexões), `docker-stats.txt` e `summary.txt` em `.tmp/loadtest/<nome>/`.
