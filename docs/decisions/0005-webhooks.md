# ADR 0005 — Webhooks

Status: aceita

## Contexto

O cliente cria um pagamento e o resultado sai depois, de forma assíncrona (ADR 0003). Para não depender de polling em `GET /payments/{id}`, o sistema avisa o cliente quando o pagamento chega a um estado final. Isso levanta os mesmos problemas das etapas anteriores, agora com o cliente como ponto de falha:

- o aviso não pode se perder se o processo cair logo depois de gravar o resultado;
- o servidor do cliente pode estar fora do ar, lento ou responder erro;
- a entrega ao cliente não pode ser exactly-once (a resposta pode se perder depois de o cliente processar), então o cliente precisa conseguir deduplicar;
- o cliente precisa saber que a chamada veio de nós e não foi alterada.

## Decisão

**Destino.** `POST /payments` aceita `callback_url` opcional: URL absoluta `http` ou `https`, com host, até 2048 caracteres e sem `usuário:senha` na URL (credenciais iriam parar em logs). A validação é feita ao criar o pagamento (`domain.ValidateCallbackURL`, erro 400 `validation_error`). A URL entra no hash de idempotência: a mesma chave com outro `callback_url` é `422 idempotency_conflict`. Sem `callback_url` o hash é calculado como antes (chaves antigas continuam casando) e nenhum webhook é gerado. A URL fica em `payments.callback_url` (migration 3).

**Registro durável na mesma transação.** Quando o worker grava o estado final (`APPROVED`, `DECLINED`, `FAILED`), `PaymentRepository.Finalize` faz, numa única transação, o `UPDATE ... WHERE status = 'PROCESSING'` e o `INSERT` em `webhook_deliveries` (migration 4). É a mesma ideia da Outbox: o estado final nunca existe sem o aviso correspondente, e o aviso nunca existe sem o estado. Se o compare-and-set perde a corrida, nada é inserido. A tabela guarda: id do evento (UUID v7), `payment_id`, tipo (`payment.approved`, `payment.declined`, `payment.failed`), payload, URL, `status` (`pending`/`delivered`/`failed`), `attempts`, `next_attempt_at`, `last_status`, `last_error`, `delivered_at`. A constraint `UNIQUE (payment_id, event_type)` com `ON CONFLICT DO NOTHING` garante um único evento por pagamento e tipo mesmo se o estado final for reprocessado; o id original é mantido.

O payload fica em coluna `text`, não `jsonb`: a assinatura cobre os bytes exatos e `jsonb` reordenaria chaves e espaços.

**Webhook Dispatcher (`cmd/webhook-dispatcher`).** Não há fila extra: a tabela é a fila e o histórico. Em loop, uma transação seleciona as entregas `pending` com `next_attempt_at <= agora` usando `FOR UPDATE SKIP LOCKED` (vários dispatchers não pegam a mesma linha), faz o POST de cada uma com timeout (`WEBHOOK_TIMEOUT`, 5 s), atualiza a linha e faz commit. Sucesso é qualquer 2xx. Rede, timeout e qualquer outro status (incluindo 3xx: redirecionamentos não são seguidos) reagendam com `application.Backoff` da etapa 4 (`WEBHOOK_BACKOFF_BASE/MAX`, jitter incluído) até `WEBHOOK_MAX_ATTEMPTS` tentativas (padrão 8); depois a entrega vai para `failed` e fica no banco como registro. O shutdown é gracioso: um lote em andamento termina depois do SIGTERM, para uma entrega não ser marcada como falha só porque o processo foi parado; o contêiner pode ser encerrado antes e, nesse caso, a transação é desfeita e a entrega será refeita.

A porta `WebhookStore.ProcessDue` recebe uma função que decide o resultado de cada tentativa; a regra (sucesso, backoff, esgotamento) fica em `application.DispatchWebhooks` e é testada com fakes, sem banco nem HTTP.

**Segurança e deduplicação para o receptor.** Cada tentativa envia:

| Header | Conteúdo |
|---|---|
| `Webhook-Id` | id do evento; **igual em todas as tentativas** |
| `Webhook-Timestamp` | segundos Unix do envio; **novo a cada tentativa** |
| `Webhook-Signature` | `v1=` + hex(HMAC-SHA256(`WEBHOOK_SECRET`, `timestamp + "." + corpo`)) |

O receptor deve: (1) calcular o HMAC com o corpo cru recebido (antes de reler o JSON) e comparar em tempo constante; (2) rejeitar timestamps fora de uma tolerância (5 min no receptor de teste), o que limita o replay de uma requisição capturada, porque o timestamp está dentro do que é assinado; (3) deduplicar por `Webhook-Id`. O prefixo `v1=` permite trocar o esquema depois sem ambiguidade. O timestamp novo a cada tentativa é o que permite à tolerância convivir com retentativas longas: reenviar o timestamp da primeira tentativa falharia a validação depois de alguns minutos.

**Garantia de entrega: at-least-once.** Se o dispatcher cair depois do POST e antes do commit, ou se a resposta 2xx se perder, o evento é enviado de novo com o mesmo `Webhook-Id`. Não existe exactly-once entre dois sistemas; a dedup é responsabilidade do receptor, e isso faz parte do contrato.

**Receptor de teste (`cmd/webhook-receiver`).** Serviço de desenvolvimento no compose, na mesma imagem. Valida a assinatura (401 se inválida ou fora da tolerância), registra `event_id`, `type` e número da tentativa, responde 200 e ignora duplicatas já aceitas. Com `WEBHOOK_RECEIVER_FAIL_FIRST=K` responde 503 às K primeiras requisições de cada evento, para demonstrar as retentativas. Mantém o estado em memória e nunca o descarta: serve só para desenvolvimento.

## Riscos e o que se faria em produção

- **SSRF via `callback_url`.** O dispatcher faz requisições a URLs escolhidas pelo cliente, de dentro da rede do sistema. Um cliente mal-intencionado poderia apontar para `http://169.254.169.254/` (metadados da nuvem), `localhost`, serviços internos ou o próprio Postgres, e a resposta de erro (`last_error`, `last_status`) vaza informação sobre o que existe lá. Este projeto é simulado e **não** implementa bloqueio (e o receptor do compose só é alcançável por ser um nome interno). Em produção: aceitar só `https`; resolver o DNS e rejeitar IPs de loopback, link-local, privados e reservados, **conectando ao IP já validado** (para não perder para DNS rebinding); não seguir redirecionamentos (já feito); limitar portas; rodar o dispatcher numa sub-rede sem acesso ao restante, com saída por um proxy de egresso; e, se possível, exigir cadastro/verificação prévia do domínio em vez de URL livre por pagamento.
- **Segredo único compartilhado.** Todos os clientes validam com o mesmo `WEBHOOK_SECRET`; quem o tem pode forjar eventos para qualquer cliente. Em produção, um segredo por cliente (com rotação, aceitando duas assinaturas por um período), guardado num cofre (Secrets Manager).
- **URL em logs.** Erros de rede (`last_error` e os logs do dispatcher) incluem a URL completa, inclusive a query string. Por isso credenciais na URL são recusadas na validação; tokens na query continuariam aparecendo, e em produção a URL deveria ser mascarada nos logs.
- **Cabeça de fila.** Um lote processa as entregas em sequência; um cliente lento ocupa até `WEBHOOK_TIMEOUT` por entrega e segura as linhas travadas do lote. Com `WEBHOOK_BATCH_SIZE = 10` e 5 s o pior caso é ~50 s de um lote, e outros dispatchers seguem com as demais linhas. Concorrência por entrega ou limites por destino ficam para depois, se a carga pedir.

## Consequências

- Um evento por pagamento final: `payment.failed` também é notificado, pois é um resultado definitivo que o cliente precisa tratar.
- `failed` é terminal e não é reenviado automaticamente. Reenvio manual (voltar a linha para `pending`) é decisão humana; não há endpoint para isso ainda.
- O tempo total de retentativas com os padrões (base 2 s, teto 1 min, 8 tentativas) é de poucos minutos; ajustável por ambiente.
- A tabela cresce: nada remove entregas antigas. Retenção/limpeza fica para uma etapa futura.
- O dispatcher mantém uma transação aberta durante as chamadas HTTP do lote (como o Outbox Publisher durante a publicação); a conexão do pool e os locks de linha duram até o fim do lote.
- Alterações de `callback_url` depois da criação não existem: o destino é definido na criação e faz parte da chave de idempotência.
- Na AWS, o dispatcher roda como mais um serviço ECS; a tabela poderia dar lugar a uma fila SQS com delay se a taxa de eventos exigir, mas perder-se-ia o histórico consultável em SQL.

## Fora do escopo

- Bloqueio de IP privado/SSRF, segredo por cliente e rotação, endpoint de consulta e reenvio de entregas, limpeza de entregas antigas, métricas e alarmes sobre entregas `failed`.
