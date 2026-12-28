<p align="center">
  <img src="docs/banner.jpg" alt="claude-llama-proxy banner" width="100%" />
</p>

<h1 align="center">claude-llama-proxy</h1>

<p align="center">
  Proxy reverso leve em Go (<strong>zero dependências externas</strong>) que roteia requisições da API Anthropic (<code>/v1/messages</code>) para múltiplas instâncias do <code>llama.cpp</code> ou provedores compatíveis com base no campo <code>model</code>.
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.26+" />
  <img src="https://img.shields.io/badge/dependencies-0-success?style=flat-square" alt="Zero Dependencies" />
  <img src="https://img.shields.io/badge/license-MIT-blue?style=flat-square" alt="MIT License" />
</p>

---

## Visão geral

Ao usar o **Claude Code** com modelos locais (`llama.cpp`) ou gateways externos, é comum querer direcionar cada *tier* de modelo (`opus`, `sonnet`, `haiku`) para um servidor diferente — por exemplo, um modelo maior para tarefas complexas e um menor e mais rápido para tarefas leves.

O `claude-llama-proxy` fica entre o cliente e seus backends, lendo apenas o campo `model` do JSON e repassando a requisição intacta com streaming SSE em tempo real e telemetria no console.

```text
Claude Code ──▶ claude-llama-proxy (:8000) ──┬── "llama.cpp"        ──▶ http://127.0.0.1:8080
                                             ├── "llama-small.cpp"  ──▶ http://127.0.0.1:8090
                                             └── "provider-externo" ──▶ https://api.example.com/v1 (+ api_key)
```

## Recursos

- **Roteamento por modelo (case-insensitive)** preservando o corpo original da requisição.
- **Roteamento automático opcional (`auto`)** por heurística (presença de `tools`/`thinking`, tamanho do payload e número de mensagens), com afinidade de sessão para preservar o KV cache do `llama.cpp`.
- **Streaming SSE sem buffer** (`FlushInterval: -1`) e sem timeout de resposta (`ResponseHeaderTimeout: 0`) para suportar *prefills* longos no `llama.cpp`.
- **Injeção de credenciais por rota**: quando `api_key` é informada, envia automaticamente `Authorization: Bearer <api_key>` e `x-api-key: <api_key>`.
- **Deduplicação de prefixo `/v1`**: se a URL de destino terminar em `/v1` e a requisição já começar com `/v1/`, o prefixo não é duplicado.
- **Métricas em tempo real**: logs estruturados com `START`, `TTFT` (*time to first token*) e `DONE`, incluindo tokens (`in`/`out`), throughput (`t/s`), tempo total e requisições ativas.
- **Zero dependências externas**: utiliza exclusivamente a biblioteca padrão do Go.

## Estrutura do projeto

```text
claude-llama-proxy/
├── .github/
│   └── workflows/
│       └── ci.yml                  # CI: gofmt, go vet, go test e go build
├── cmd/
│   └── claude-llama-proxy/
│       └── main.go                 # Entrypoint (flags e servidor HTTP)
├── configs/
│   └── config.json.example         # Template de configuração
├── docs/
│   └── banner.jpg                  # Banner do projeto
├── internal/
│   └── proxy/
│       ├── auto.go                 # Heurística e afinidade de sessão para rota virtual "auto"
│       ├── config.go               # Leitura e parse de configuração
│       ├── metrics.go              # Coleta de métricas SSE/JSON (TTFT, tokens, t/s)
│       ├── router.go               # Roteamento reverso e proxy SSE
│       └── router_test.go          # Testes unitários
├── .gitignore
├── go.mod
├── LICENSE
└── README.md
```

## Como começar

### Pré-requisitos

- **Go 1.26+**

### 1. Configurar

Copie o template de configuração para a raiz do projeto:

```bash
cp configs/config.json.example config.json
```

> `config.json` está listado no `.gitignore` para evitar o envio acidental de chaves e endereços internos.

Exemplo de `config.json`:

```json
{
  "listen": ":8000",
  "default": "http://127.0.0.1:8080",
  "routes": {
    "provider-externo": {
      "url": "https://api.example.com/v1",
      "api_key": "COLOQUE_SUA_CHAVE_AQUI"
    },
    "llama.cpp": "http://127.0.0.1:8080",
    "llama-small.cpp": "http://127.0.0.1:8090"
  }
}
```

| Campo | Descrição |
| --- | --- |
| `listen` | Endereço/porta de escuta do proxy (padrão: `:8000`). |
| `default` | Backend padrão quando o `model` não está em `routes` ou em requisições sem JSON (ex.: `GET /health`). |
| `routes` | Mapa de `model` (case-insensitive) para uma URL string **ou** objeto `{ "url": "...", "api_key": "...", "timeout_seconds": 30, "max_retries": 3, "fallback": "llama.cpp", "thinking": true }`. `thinking` (padrão `true`) informa se a rota suporta *thinking*: se `false`, o `auto` desvia requisições com `thinking` ativo para outra rota compatível e chamadas diretas têm o campo `"thinking"` removido antes do envio. |
| `auto` | *(Opcional)* Habilita roteamento automático quando o cliente pede `alias` (padrão: `"auto"`). Campos: `small`, `medium` *(opcional, ativa 3 tiers)*, `large`, `max_small_bytes` (padrão: `16384`), `max_small_messages` (padrão: `4`), `max_medium_bytes`, `max_medium_messages`, `medium_max_concurrent`, `medium_overflow` (`"large"` ou `"small"`), `session_affinity` (padrão: `true`), `allow_tools` (`false`), `allow_thinking` (`false`), `tool_results_to_small` (`false`), `task_routing` (`false`), `llm_classifier` (`false`) e `classifier_timeout_seconds` (padrão: `5`). |

### Roteamento automático (`auto`)

Quando o bloco `auto` está configurado no `config.json`, requisições com `"model": "auto"` (case-insensitive) são classificadas (em 2 tiers `small`/`large`, ou 3 tiers `small`/`medium`/`large` se `medium` estiver definido):

- **Detecção automática de loop no `small`:** suporta Anthropic (`/v1/messages`) e OpenAI (`/v1/chat/completions`). Se o modelo menor repetir a mesma chamada de ferramenta (`loop:same_tool`) ou acumular `2+` retornos `tool_result` com `is_error: true` (`loop:tool_errors`), o proxy escala automaticamente para `medium` (ou `large` se `medium` não estiver definido).
- Vai para **`small`** se `tool_results_to_small: true` e a última mensagem contiver um bloco `tool_result` dentro de `max_small_bytes`.
- Com `llm_classifier: true`, consulta o modelo **`small`** com uma chamada curta sem stream (`max_tokens: 16`) pedindo apenas `SMALL`, `MEDIUM` ou `LARGE` (removendo `<system-reminder>` antes de julgar) e faz cache em memória (TTL de 30 min, até 256 entradas) para prompts **exatos** (`llm_cache:*`) e **semelhantes** (`llm_sim:*`, similaridade Jaccard `>= 0.75`). Se falhar ou exceder `classifier_timeout_seconds`, cai na heurística local.
- Com `task_routing: true`, analisa o texto do **último prompt do usuário** (já sem `<system-reminder>`) junto com o tamanho da conversa para escolher entre `small`, `medium` e `large`.
- Sem `task_routing` e sem `llm_classifier`, decide por `thinking`/`tools`, `max_medium_bytes`/`max_medium_messages` e `max_small_bytes`/`max_small_messages`.
- Com `medium_max_concurrent` definido (ex.: `1` para um `llama.cpp` com 1 slot paralelo), requisições destinadas a `medium` enquanto ele está ocupado transbordam automaticamente para `medium_overflow` (`large` por padrão ou `small`: `medium_busy_to_large` / `medium_busy_to_small`).
- O campo `model` no JSON é reescrito para o nome da rota escolhida antes de encaminhar.
- Com `session_affinity: true`, sessões promovidas para `large` permanecem fixadas em `large` (evitando perder o KV cache no `llama.cpp` no meio de uma conversa). Para desafogar o `large` enviando turnos de `tool_result` ou turnos curtos ao `small` durante a sessão, use `session_affinity: false`.

### 2. Executar

```bash
go run ./cmd/claude-llama-proxy -config config.json
```

### 3. Compilar

Para o sistema atual:

```bash
go build -o bin/claude-llama-proxy ./cmd/claude-llama-proxy
```

Cross-compile para Linux (`amd64`):

```bash
GOOS=linux GOARCH=amd64 go build -o bin/claude-llama-proxy ./cmd/claude-llama-proxy
```

## Integração com o Claude Code

Adicione ao seu `settings.json` do Claude Code:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:8000",
    "ANTHROPIC_AUTH_TOKEN": "COLOQUE_SEU_TOKEN_AQUI",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "llama.cpp",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "llama.cpp",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "llama-small.cpp"
  }
}
```

## Exemplo de log

```text
2026/12/26 08:00:00 #1 [START] POST /v1/messages model=llama.cpp -> 127.0.0.1:8080 (ativas: 1)
2026/12/26 08:00:01 #1 [TTFT]  model=llama.cpp | 412ms
2026/12/26 08:00:03 #1 [DONE]  POST /v1/messages model=llama.cpp -> 127.0.0.1:8080 | 200 | in=120 out=50 | ttft=412ms | 50.0 t/s | total=1.412s (ativas: 0)
```

## Desenvolvimento e testes

```bash
gofmt -l .
go vet ./...
go test -v ./...
```

## Licença

Distribuído sob a licença [MIT](LICENSE).
