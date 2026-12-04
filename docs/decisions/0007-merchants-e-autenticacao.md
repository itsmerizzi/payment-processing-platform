# ADR 0007 — Lojistas (merchants) e autenticação por chave de API

Status: aceita

## Contexto

Até a etapa 6 qualquer um criava e consultava pagamentos, a `Idempotency-Key` era global (um cliente podia colidir com outro, ou ler a resposta de outro ao reusar uma chave) e todos os webhooks eram assinados com um único `WEBHOOK_SECRET`. Para um sistema de pagamentos isso não serve: é preciso saber quem está chamando, isolar os dados por cliente e assinar cada webhook com um segredo que só o dono do pagamento conhece.

## Decisão

**Modelo.** Migration 6 cria `merchants` (`id` UUID v7, `name`, `webhook_secret`, `created_at`) e `api_keys` (`id`, `merchant_id`, `key_prefix`, `key_hash`, `created_at`, `revoked_at`) e acrescenta `payments.merchant_id NOT NULL`. A unicidade de idempotência passa de `(idempotency_key)` para `(merchant_id, idempotency_key)`: dois lojistas podem usar a mesma chave e recebem pagamentos distintos; dentro de um lojista as regras do ADR 0002 não mudam. `Merchant` é conceito de domínio (`domain.Merchant`); a aplicação recebe o `merchant_id` nos casos de uso (`CreatePaymentInput.MerchantID`, `GetPayment.Execute(ctx, merchantID, id)`) e expõe a porta `Authenticator`. Hash de chave e SQL ficam na infraestrutura (`internal/infrastructure/apikey`, `postgres.Merchants`).

**Formato e armazenamento da chave.** `ppp_sk_` + 32 bytes de `crypto/rand` em base64url sem padding (43 caracteres): 256 bits de entropia, reconhecível (scanners de segredo e humanos identificam a origem) e segura em header e URL. O banco guarda só o SHA-256 em hex e um prefixo visível (`ppp_sk_` + 8 caracteres) que identifica a chave em logs e no `revoke-key`. A chave inteira é mostrada uma única vez, na criação. Revelar 8 caracteres reduz o espaço de busca de 256 para ~208 bits, irrelevante na prática.

**Por que SHA-256 e não bcrypt/argon2.** Funções lentas existem para tornar caro adivinhar segredos de baixa entropia (senhas) a partir de um hash vazado. Uma chave de 256 bits aleatórios não pode ser adivinhada nem por força bruta contra SHA-256, então o custo extra não compra segurança nenhuma. Ele ainda custaria latência em **toda** requisição (a chave é validada a cada chamada, sem sessão) e abriria um vetor de exaustão de CPU: bastaria enviar chaves inválidas para ocupar a API com hashes caros. Também não é preciso salt: sem senhas repetidas ou tabelas pré-computadas úteis, o hash já é único por chave.

**Autenticação.** O middleware `requireAuth` envolve `POST /payments` e `GET /payments/{id}`: exige `Authorization: Bearer <chave>`; header ausente, esquema errado, chave de formato inválido, desconhecida ou revogada → `401` com o JSON de erro padrão (`unauthorized`) e `WWW-Authenticate: Bearer`, sempre com a mesma mensagem para chave desconhecida e revogada. `/healthz`, `/readyz` e `/metrics` continuam abertos. Chave de formato inválido é recusada antes de ir ao banco. Falha do banco na autenticação é `500`, não `401` (não confundir indisponibilidade com credencial ruim). A busca usa o prefixo (indexado) para trazer as chaves ativas candidatas e compara o hash armazenado com o da chave apresentada com `subtle.ConstantTimeCompare`. O lojista (`merchant_id` e `key_prefix`) vai no contexto da requisição.

**Isolamento.** `GET /payments/{id}` filtra por `id` **e** `merchant_id` na mesma consulta; pagamento de outro lojista dá `404 not_found`, indistinguível de um id inexistente (um `403` revelaria que o id existe). O worker e o dispatcher não são chamadores da API e usam `GetByID`, sem filtro: o isolamento é uma regra da borda HTTP, e o `merchant_id` do pagamento é imutável.

**Logs.** A chave nunca é registrada: a API não loga headers nem corpos (já era regra) e, autenticado o pedido, os logs passam a trazer `merchant_id` e `key_prefix` (na linha de acesso e nas linhas do caso de uso). Tentativas com chave inválida não registram nada do que foi enviado.

**Webhooks por lojista.** `merchants.webhook_secret` substitui o `WEBHOOK_SECRET` global. O dispatcher traz o segredo junto com a entrega (`JOIN payments/merchants` na mesma consulta `FOR UPDATE OF d SKIP LOCKED`) e o `Sender` assina com `d.Secret`; o formato dos headers e da assinatura (ADR 0005) não mudou. O segredo é lido a cada tentativa, não copiado para a entrega. O receptor de teste passa a receber `WEBHOOK_SECRETS=rótulo=segredo,...`, tenta cada um e registra o rótulo do que validou; o teste end-to-end confere que o webhook de cada lojista foi validado com o segredo dele e não com o do outro.

**Produção: o segredo de webhook precisa ser recuperável.** Ao contrário da chave de API (basta o hash), o segredo de webhook é usado para **calcular** o HMAC, então não dá para guardar só um hash. Aqui ele fica em texto na coluna, o que é aceitável num projeto de estudo e inaceitável em produção. Lá: cifrar o valor com uma chave do KMS (envelope encryption, decifrando no dispatcher e mantendo em memória só o necessário) ou guardar o segredo no Secrets Manager e deixar na tabela apenas a referência, com permissão de leitura só para o dispatcher e rotação (aceitando duas assinaturas por um período). Um dump do banco hoje vaza todos os segredos de webhook, não as chaves de API.

**Criação de lojistas: `cmd/admin`.** Não há endpoint HTTP de administração (fora do escopo e uma superfície a menos para proteger). O binário `admin`, na mesma imagem, roda com acesso ao banco: `create-merchant --name N` (cria lojista e chave, imprime `merchant_id`, `key_id`, `api_key` e `webhook_secret` uma vez), `create-key --merchant ID` e `revoke-key --key <id ou prefixo>` (revoga só chaves ativas; um prefixo que case com mais de uma chave é recusado). Atalhos: `make merchant NAME=...`, `make key`, `make revoke-key`. Só para desenvolvimento e testes, `--webhook-secret` fixa um segredo conhecido (o e2e e o receptor de teste dependem disso); sem a flag o segredo é aleatório (`whsec_` + 32 bytes em hex).

**Migration sem quebrar volumes existentes.** `merchant_id` é `NOT NULL` e já existem pagamentos em volumes de desenvolvimento. A migration cria o lojista `legacy` (id fixo `00000000-0000-0000-0000-000000000001`, segredo aleatório) **somente se houver pagamentos**, associa todos a ele, e só então impõe `NOT NULL` e troca a constraint de unicidade. Alternativas descartadas: coluna anulável (a invariante "todo pagamento tem dono" deixaria de valer no banco) e apagar os dados (destrutivo). O lojista `legacy` não tem chave: os pagamentos antigos ficam preservados, mas só legíveis pela API se alguém emitir uma (`make key MERCHANT=<id do legacy>`). Entregas de webhook antigas ainda pendentes passam a ser assinadas com o segredo do `legacy`, não mais com o global. O `down` desfaz tudo, mas falha se dois lojistas já usaram a mesma `Idempotency-Key`. O teste de integração `TestMigrationWithLegacyData` desfaz a migration 6, insere um pagamento antigo, reaplica e confere o resultado.

## Consequências

- Toda chamada a `/payments*` precisa de chave: clientes e exemplos (README, e2e) mudaram. Não há período de transição sem autenticação.
- Uma consulta a mais por requisição autenticada (busca da chave por prefixo). Se virar gargalo: cache em memória com TTL curto, aceitando que a revogação demora até o TTL para valer.
- Sem rotação automática de chaves: rotacionar é `create-key` + migrar o cliente + `revoke-key`. Uma chave comprometida é revogada na hora (no próximo pedido, sem cache).
- `last_used_at`, escopos/permissões por chave, expiração, limite de taxa por lojista, painel e endpoint de administração, e rotação do segredo de webhook ficam para depois.
- O `merchant_id` não entra no payload do webhook nem na mensagem da fila; o worker o obtém do pagamento quando precisa (hoje só o dispatcher, via `JOIN`).
- `payments.merchant_id` tem a constraint única composta como índice; não há índice separado por `merchant_id`. Listagens por lojista (não existem ainda) pedirão um.

## Fora do escopo

Endpoint/painel de administração, rotação de chaves e de segredos, limite de taxa, AWS (KMS e Secrets Manager apenas descritos acima).
