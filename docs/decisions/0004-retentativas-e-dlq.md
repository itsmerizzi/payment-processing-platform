# ADR 0004 — Retentativas com backoff e Dead Letter Queue

Status: aceita

## Contexto

Até a etapa 3, uma falha transitória deixava a mensagem na fila para voltar após a visibility timeout fixa (5 s), o que martela um provedor ou banco já instável, e mensagens impossíveis de processar (malformadas, de pagamento inexistente) eram apagadas com um log de erro: nenhum rastro para investigar. O Outbox Publisher só registrava o erro e tentava de novo no intervalo normal.

Há dois tipos de falha com destinos diferentes:

- **Resultado de negócio por esgotamento.** Um pagamento válido cujo provedor continua indisponível termina em `FAILED` (ADR 0001). A mensagem cumpriu seu papel e é apagada.
- **Mensagem que não dá para processar.** Não há estado final de pagamento a gravar; alguém precisa olhar. Vai para a DLQ.

## Decisão

**Backoff exponencial.** Em qualquer erro que não seja resultado de negócio (provedor, banco, concorrência), o worker não apaga a mensagem e chama `ChangeMessageVisibility` com o atraso

```text
teto  = min(WORKER_BACKOFF_MAX, WORKER_BACKOFF_BASE * 2^(tentativa-1))
atraso = teto/2 + rand[0, teto/2)
```

`tentativa` é o `ApproximateReceiveCount`. O jitter ("equal jitter") evita que várias mensagens falhas voltem juntas e mantém pelo menos metade do atraso, então a curva continua crescendo. A função é pura (`application.Backoff.Delay`, jitter injetável nos testes). A SQS só aceita segundos inteiros: o adaptador arredonda para cima. Se a própria chamada falhar, vale a visibility timeout padrão da fila. O Outbox Publisher usa a mesma função (`OUTBOX_BACKOFF_BASE/MAX`) entre falhas consecutivas e volta ao `OUTBOX_POLL_INTERVAL` no primeiro sucesso.

**DLQ `payments-dlq`, por dois caminhos complementares.**

1. *Envio explícito* para mensagens `ErrUnprocessable` (corpo malformado, pagamento inexistente): o worker copia o corpo para a DLQ com os atributos `dlq_reason` e `receive_count`, loga `message sent to DLQ` e só então apaga a original. Escolhi explícito porque esperar `maxReceiveCount` entregas seria atraso e carga inúteis para algo que nunca vai dar certo, e porque o motivo preciso é conhecido neste ponto. Se o envio à DLQ falhar, a mensagem não é apagada e volta (e, no limite, a redrive a move).
2. *Redrive policy* na fila `payments` (`maxReceiveCount = 10`, em `deployments/elasticmq/elasticmq.conf`) como rede de segurança para o que o código não decide: erro inesperado que se repete (ex.: banco fora do ar por muito tempo), worker que cai ou trava antes de tratar a mensagem. A fila a move sozinha, sem depender de o worker estar vivo.

**Relação entre os limites.** O worker marca `FAILED` e apaga a mensagem quando `ApproximateReceiveCount >= WORKER_MAX_ATTEMPTS` (padrão 5) numa falha transitória *do provedor*. A SQS move a mensagem para a DLQ na recepção de número `maxReceiveCount + 1`. Logo exige-se `WORKER_MAX_ATTEMPTS < maxReceiveCount`: um pagamento válido sempre atinge `FAILED` antes da redrive. O worker confere isso na partida lendo a `RedrivePolicy` da fila (`GetQueueAttributes`) e se recusa a subir se a relação for violada, então não há segunda cópia do número em variável de ambiente para sair de sincronia. Folga de 5 entregas (5 < 10) cobre entregas "gastas" por quedas do worker.

Erros que não são do provedor (banco, concorrência) também usam backoff, mas não viram `FAILED` pelo limite do worker: se persistirem até `maxReceiveCount`, a mensagem vai para a DLQ com o pagamento ainda `PROCESSING`/`PENDING`, sinal claro de que precisa de intervenção.

**Observabilidade.** Logs `slog` com `payment_id`, `attempt` (entrega) e `retry_in` (atraso aplicado); `message sent to DLQ` em nível ERROR com o motivo; `attempts exhausted, marking payment FAILED`. `make dlq` mostra a contagem e espia as mensagens da DLQ (sem escondê-las: `VisibilityTimeout=0`).

## Consequências

- Mensagens na DLQ não são reprocessadas automaticamente. Reenviar (redrive manual) é decisão humana; fica para uma etapa futura se necessário. A retenção local é de 14 dias.
- No caminho explícito há uma janela: se o worker cair entre enviar à DLQ e apagar, a mensagem aparece duas vezes na DLQ (at-least-once, como o resto do sistema).
- Com backoff máximo de 30 s e até 5 tentativas, um pagamento com provedor fora do ar leva da ordem de 15 s (padrões locais) a virar `FAILED`; ajustável por ambiente.
- A visibility timeout padrão da fila (5 s) continua valendo para quedas do worker sem chamada de backoff.
- Na AWS real, a redrive policy e a DLQ serão recursos da infraestrutura (Terraform); a checagem de partida continua válida porque lê a política da própria fila.

## Fora do escopo

- Webhooks (próxima etapa), reprocessamento automático da DLQ, alarmes/métricas sobre a profundidade da DLQ.
