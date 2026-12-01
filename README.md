# medical-device-intelligence

Multi-source medical device intelligence CLI (Go).

## Features

- 24 commands + 12 intelligence modules
- Live sources: openFDA (device/MAUDE/UDI; keyless unless `OPENFDA_API_KEY` is set), ClinicalTrials.gov v2 and PubMed (keyless)
- SQLite cache (`sync` / `watch` / `export`)
- Explainable Signals (sample size + cited sources, NEVER a risk score)

## Install

```sh
go build -o mdi ./cmd/medical-device-intelligence-pp-cli
```

## Usage examples

```sh
mdi signals --device pacemaker
mdi dossier --device pacemaker --json
mdi compare pacemaker stent
```

## openFDA API key (optional)

Without a key, openFDA allows a limited number of requests per day per IP
address, shared by everything that runs on that IP. A free key raises the
daily limit. Request one at https://open.fda.gov/apis/authentication/ and set
it in the environment:

```sh
OPENFDA_API_KEY=<your key> mdi serve
```

- Read once at startup; unset or empty means keyless, exactly as before.
- Sent as the `api_key` query parameter on api.fda.gov requests only — never
  to ClinicalTrials.gov or PubMed, and never in the browser's verify links.
- Never logged and never echoed in error messages.
- Never commit it: on the server it lives in the app's `.env` file (mode 0600),
  referenced from `docker-compose.yml` as `${OPENFDA_API_KEY}`. Same variable
  name as the other Pubvera apps that call openFDA.

## MCP endpoint (Claude)

`https://devicera.pubvera.com/mcp` offers three of the page's searches as MCP
tools, so Claude (web, desktop and the mobile apps) can call them as a custom
connector. The code is in `internal/cli/mcp.go`; the protocol is handled by the
official Go SDK, `github.com/modelcontextprotocol/go-sdk`. There is no child
process: each tool runs the same `apiRoutes` entry as its `/api` route
(`runAPIRoute` in `serve.go`), so the argv, the command and the meta block are
the web's own.

| Tool | Same route as | Input | Cost (tokens) |
| --- | --- | --- | --- |
| `search_devices` | `/api/search` | `device` (required) | 4 |
| `compare_devices` | `/api/compare` | `a`, `b` (both required) | 6 |
| `device_dossier` | `/api/dossier` | `device` (required) | 13 |

All three are read-only (`readOnlyHint: true`, `destructiveHint: false`).
`signals`, `trend`, `failure-modes` and `devices` are not exposed.

Input: each name is trimmed and must be 1 to 200 characters and must not start
with `-`; anything else is a tool error (`isError: true`) before any rate-limit
token is spent or any command runs.

Limits:

- **Rate limit, by cost.** One token bucket for all MCP tools: **80 tokens per
  minute, burst 40**. A token is one openFDA request; each tool costs the
  openFDA requests one cold run was measured to make (search 3–4, compare 6,
  dossier 11, rounded up to the 13 of `signals`, which runs the same 13-probe
  suite). The reason: the openFDA key is shared by devicera, recallis and
  trialvera, 240 requests per minute for all three together; 80 a minute for
  MCP keeps two thirds of it free for the web pages. A refused call returns
  `rate limit: retry in N s` and spends nothing.
- **One MCP run at a time** (`mcpSlots`). A second call waits up to 3 s, then
  returns `server busy, retry shortly`. The web routes do not use this slot.
- One tool result is at most **80,000 bytes** (`mcpResultBudget`); the largest
  measured result is about 9 KB. Above it the call is a tool error.
- Request body 64 KiB; a POST a browser marks as cross-site is refused with
  `403`. Transport: Streamable HTTP, stateless, plain JSON responses.

Every result is one compact JSON text: `{"notice":…,"status":…,"data":…}`,
where `data` is the route's own JSON body. `status` is `none` (notice starts
`ℹ️ NO RECORDS`) when the search found no record, otherwise `ok` (notice starts
`✅ RESULT`). Both notices say that absence of records is not evidence of
safety. A command usage error returns its first line; an upstream failure
returns `upstream data source failed, try again later` and the details go to
the server log only.

### Access control

`/mcp` has no sign-in: Claude connects from Anthropic's servers, not from the
user's browser, so the page's Supabase session cannot reach it. **Caddy must
admit `/mcp` only from Anthropic's published egress range** (`160.79.104.0/21`
in the pubvera-recallis README), the same gate as
pubvera-recallis and pubvera-grantvera, and `/mcp` must not sit behind the
`forward_auth` that protects `/api/*`. Remaining exposure, accepted on purpose:
anyone using Claude who knows the URL can call the tools; they only read public
records, within the budget above.

## Intelligence Modules (12)

01 Telemetry, 02 Anomaly, 03 Correlation, 04 Compliance, 05 Manufacturing,
06 Benchmark, 07 Clustering, 08 Lifecycle, 09 FailureMode, 10 Research,
11 Reporting, 12 Synthesis

## Disclaimer

Educational + research use only. Signals are documentation readings,
NOT medical or safety advice.

## License

MIT
