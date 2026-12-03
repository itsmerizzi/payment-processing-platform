# ADR 0003 — Outbox transacional e processamento assíncrono

Status: aceita

## Contexto

Depois de gravar o pagamento, a API precisa pedir seu processamento a um worker pela fila. Gravar no banco e publicar na fila são duas operações em sistemas diferentes: se a API gravar e cair antes de publicar, o pagamento fica `PENDING` para sempre; se publicar e o commit falhar, o worker recebe um evento de um pagamento que não existe. Não há transação distribuída entre Postgres e SQS.

## Decisão

**Transactional Outbox.** `CreateIdempotent` grava o pagamento e a linha `payment.created` na tabela `outbox` na mesma transação. O evento só é gravado quando a chamada criou o pagamento (`created = true`); uma réplica idempotente não gera evento novo. Se qualquer um dos dois inserts falhar, ambos são desfeitos.

**Outbox Publisher (`cmd/outbox`).** Um loop que, a cada `OUTBOX_POLL_INTERVAL`, abre uma transação, seleciona até `OUTBOX_BATCH_SIZE` eventos com `published_at IS NULL` usando `FOR UPDATE SKIP LOCKED`, envia cada um para a fila e marca `published_at`. Se o lote vier cheio, repete sem esperar. Se um envio falhar, os já enviados são marcados e o resto fica pendente.

**Fila.** SQS acessada pelo AWS SDK for Go v2. Localmente é o ElasticMQ (imagem com versão fixada, fila `payments` criada por arquivo de configuração). O endpoint vem de `SQS_ENDPOINT`; vazio, o SDK usa a SQS real. Trocar para a AWS é só configuração (endpoint, região, credenciais).

**Payment Worker (`cmd/worker`).** Long polling; para cada mensagem:

1. carrega o pagamento; se já está em estado final (`APPROVED`, `DECLINED`, `FAILED`), só apaga a mensagem;
2. `PENDING → PROCESSING`, chama o provedor (porta `PaymentProvider`; hoje o simulador) e grava `APPROVED` ou `DECLINED`;
3. apaga a mensagem somente depois de gravar o resultado.

Toda mudança de estado é condicional: `UPDATE payments SET status = $novo ... WHERE id = $1 AND status = $esperado`. Se zero linhas forem afetadas, outro worker já mudou o pagamento e este não sobrescreve nada.

**Falha transitória.** O worker não apaga a mensagem; ela volta quando a visibility timeout expira (5 s no ElasticMQ local). O número da entrega vem de `ApproximateReceiveCount`. Ao atingir `WORKER_MAX_ATTEMPTS` (padrão 5), o pagamento vai para `FAILED` e a mensagem é apagada. Mensagens malformadas ou de pagamento inexistente nunca teriam sucesso e são descartadas com log de erro.

## Por que `FOR UPDATE SKIP LOCKED`

Permite várias instâncias do publisher sem coordenação externa. Sem `SKIP LOCKED`, a segunda instância bloquearia nas mesmas linhas que a primeira e viraria uma fila serial; sem `FOR UPDATE`, as duas leriam os mesmos eventos e enviariam tudo em dobro. Com ele, cada instância pega linhas diferentes e uma instância que cai libera os locks ao perder a transação, então os eventos voltam a ficar disponíveis. O índice parcial `outbox_pending_idx` mantém a busca barata mesmo com a tabela crescendo. O custo é manter a transação aberta durante o envio; com lotes pequenos e timeout de rede curto isso é aceitável.

## Consequências

- **At-least-once.** Se o publisher cair entre enviar e marcar `published_at`, o evento é reenviado. A própria SQS também pode entregar duas vezes. Duplicatas são esperadas, não um erro.
- **O worker é idempotente.** Mensagem repetida de um pagamento em estado final não tem efeito. Duas cópias simultâneas são resolvidas pelo `UPDATE` condicional: só uma transição vence. Fica uma janela conhecida: dois workers podem ler `PROCESSING` ao mesmo tempo (reentrada permitida para retentativas) e ambos chamar o provedor; só um resultado é gravado. Fechar isso exigiria uma chave de idempotência no provedor real.
- **Ordem não é garantida.** Os eventos não dependem de ordem entre pagamentos diferentes; a SQS standard também não a garante.
- **Pagamento pode ficar `PROCESSING`** se o worker cair depois da primeira transição: a mensagem não foi apagada, então volta e o pagamento é reprocessado.
- **Linhas publicadas ficam na tabela.** Não há limpeza do outbox ainda.
- O consumo é sequencial por instância; para mais vazão, suba mais workers.

## Fora do escopo (próxima etapa)

- **DLQ.** Hoje, ao esgotar as tentativas, o pagamento vira `FAILED` e a mensagem é apagada. A próxima etapa troca isso por uma Dead Letter Queue com `maxReceiveCount` na própria fila.
- **Backoff exponencial configurável.** O intervalo entre tentativas é a visibility timeout fixa da fila.
- **Webhooks.** A notificação do resultado ao solicitante ainda não existe.
