# stiggy

[![Build Status](https://github.com/henomis/stiggy/actions/workflows/checks.yml/badge.svg)](https://github.com/henomis/stiggy/actions/workflows/checks.yml) [![GoDoc](https://godoc.org/github.com/henomis/stiggy?status.svg)](https://godoc.org/github.com/henomis/stiggy) [![Go Report Card](https://goreportcard.com/badge/github.com/henomis/stiggy)](https://goreportcard.com/report/github.com/henomis/stiggy) [![GitHub release](https://img.shields.io/github/release/henomis/stiggy.svg)](https://github.com/henomis/stiggy/releases)

stiggy deploys multi-agent architectures on NATS. It glues
[phero](https://github.com/henomis/phero), which provides the agents, to
[packtrail](https://github.com/henomis/packtrail), which provides durable,
event-sourced orchestration on JetStream. It adds crews, supervisors, swarms,
human review and replay on a substrate that survives crashes and scales out.

You describe a fleet once, either as a YAML file run by the `stiggy` binary
or in Go through the `github.com/henomis/stiggy` library. Both build the same
model:

- **models, tools, knowledge**: any LLM provider, tool, memory backend or
  vector store phero offers, plus MCP servers;
- **agents**: a model, a role/goal/backstory, tools, memory,
  knowledge and delegates;
- **flows**: packtrail flows whose steps run agents. Every packtrail feature
  is available: choices, fan-out/join, maps, subflows, waits, retries,
  budgets, fork, rerun and time travel;
- **crews and patterns**: task crews and the supervisor, swarm, evaluator-optimizer, debate and plan-execute, expanded into flows.

## Quick start

```bash
nats-server -js &
go install github.com/henomis/stiggy/cmd/stiggy@latest
# optional, the browser tools:
go install github.com/henomis/stiggy/cmd/stiggy-design@latest
go install github.com/henomis/stiggy/cmd/stiggy-dashboard@latest
```

```yaml
# fleet.yaml
namespace: newsroom
models:
  fast: {provider: ollama, model: llama3.2-eco}
agents:
  researcher: {model: fast, role: Researcher, goal: "Find accurate, recent facts."}
  writer: {model: fast, role: Writer, goal: "Write short, clear articles."}
crews:
  article:
    tasks:
      - {id: research, agent: researcher, description: "Research {{.input.topic}}."}
      - {id: write, agent: writer, description: Write a 200-word article from the research.}
```

```bash
stiggy validate fleet.yaml        # every problem, with its line
stiggy compile fleet.yaml         # the packtrail flows it becomes
stiggy run fleet.yaml &           # serve it
stiggy start -ns newsroom article -input '{"topic": "NATS"}' -wait
```

The same in Go:

```go
nc, _ := nats.Connect(nats.DefaultURL)

app, _ := stiggy.New(nc,
    stiggy.WithNamespace("newsroom"),
    stiggy.WithModel("fast", openai.New("ollama",
        openai.WithBaseURL(openai.OllamaBaseURL), openai.WithModel("llama3.2-eco"))),
    stiggy.WithAgent("researcher", spec.Agent{Model: "fast", Role: "Researcher"}),
    stiggy.WithAgent("writer", spec.Agent{Model: "fast", Role: "Writer"}),
    stiggy.WithCrew("article", spec.Crew{Tasks: []spec.Task{
        {ID: "research", Agent: "researcher", Description: "Research {{.input.topic}}."},
        {ID: "write", Agent: "writer", Description: "Write a 200-word article from the research."},
    }}),
)

go app.Run(ctx)
<-app.Ready()

id, _ := app.Client().Start(ctx, "article", map[string]any{"topic": "NATS"})
st, _ := app.Client().Wait(ctx, id)
```

`app.Client()` is a packtrail client: signal, resume, update, fork, rerun,
watch and stream progress from it.

## Designer

`stiggy-design` builds workflows in the browser from blocks: Start, AI Agent,
AI Router, Loop over items, Condition, Parallel and Merge, Human approval,
Run workflow, Agent team, Output, and the tools and knowledge bases an agent
can use. Drag blocks onto the canvas, connect them, and insert values from
earlier blocks into prompts. The project is saved as `*.stiggy.json`, and
every save also writes the fleet it compiles to, checked by the same loader
and compiler as `stiggy validate`. The designer never touches NATS.

```bash
stiggy-design news.stiggy.json     # http://127.0.0.1:7357
stiggy run news.yaml               # the generated fleet
```

Model providers (top bar, **Providers**) name a service such as OpenAI or
Ollama and the environment variable that holds its API key; keys are never
stored in the project or the fleet.

## Dashboard

`stiggy-dashboard` shows what your deployments are doing, across every
namespace on the NATS account. Each namespace gets a band with its running,
waiting, completed and failed executions, what started in the last day, and
what it cost; every execution in a list shows what it was started with.

Each execution is drawn as a trail through its flow: the steps it walked,
the step working now, and the steps waiting for a human. Below it, the
execution's story reads top to bottom: every agent's answer, what was put
to a human and the reply, the route each agent chose, retries, and how it
ended. Click a step to see how it is set up and narrow the story to it; drag
the slider under the trail to replay the execution one moment at a time.
The page also shows tokens and cost by agent and by model, budgets, a
timeline of every attempt, the flow's shared state, and the agents' words
and tool calls as they stream. For agents with `record: prompt` or
`record: full`, each attempt also shows its input next to its output, and
under Details the rest of what was sent to the model, each model call, and
with `full` the tool calls and delegates' runs.

Steps waiting for a human can be answered, approved or sent back from the
page, and executions can be cancelled (`-read-only` turns this off). It takes
the same `-server` and `-creds` as `stiggy`; the designer is a separate tool
and never connects to NATS.

```bash
stiggy-dashboard                                # http://127.0.0.1:7358
stiggy-dashboard -ns newsroom,support -read-only
```

Both tools carry their page inside the binary, so nothing else is needed to
run them.

## How it works

```
 fleet.yaml ─┐                         ┌─ packtrail engine (event log, timers, budgets)
             ├─► spec.Fleet ─► compile ─┤
 Go options ─┘   (validate)            └─ workers: one per agent / activity / remote
                                            └─ fresh phero agent per job
```

- A flow step that runs an agent is a packtrail task whose `meta` holds the
  step (prompt, writes, routes, ...). It is versioned with the flow, so a
  running execution keeps the configuration it started with.
- Each agent is a packtrail worker kind. Every job builds a fresh phero agent,
  runs it, and returns its output, channel writes and usage.
- Agent-chosen routing, `ask_human`, structured output and execution memory
  live in packtrail state, so they are durable and correct under fork, rerun
  and time travel.
- A tool marked `durable: true` runs each call of a flow step as its own
  packtrail step, journaled and retried like any step: a call that completed
  does not run again when the agent's step is retried or its worker dies
  (see [examples/durable](examples/durable)).
- stiggy never touches NATS directly. It opens one connection and hands it to
  phero and packtrail, and `internal/archguard` enforces this in the test
  suite.

## Documentation

- [Guide](https://simonevellei.com/stiggy/guide.html): the fleet file,
  flows, crews and patterns, the CLI and the Go library (source:
  [web/guide.html](web/guide.html)).
- [examples/](examples): runnable programs (below).

## Examples

| Example | Shows |
|---|---|
| [hello](examples/hello) | The smallest YAML fleet |
| [router](examples/router) | Agent-chosen routing, built with the Go API |
| [translator](examples/translator) | An agent served on its own, without a workflow (`translator/`), used by two separate workflow programs as a remote step (`support/`, `newsletter/`) |
| [durable](examples/durable) | A tool marked `durable: true`: each call is its own step, so a completed call does not run again after a crash |
| [mapreduce](examples/mapreduce) | Structured output, a parallel map, an append channel |
| [hitl](examples/hitl) | `ask_human` and human review, resumed with `Client.Resume` |
| [crew](examples/crew) | A crew with a guardrail, also served as a protocol agent |
| [remote](examples/remote) | Another team's phero agent as a step and as a delegate |
| [tracing](examples/tracing) | OpenTelemetry spans of a whole execution in Jaeger (docker compose), from Go or from the fleet's `tracing:` section |
| [socialsim](examples/socialsim) | A small social simulation: one persona agent per map item through templated system prompts and memory sessions, Go tools that know their caller (`JobFromContext`), rounds in a loop, and a what-if fork with breaking news |

Each example is a plain program, written the way you would write your own:
it connects to the NATS server at `$NATS_URL` (default
`nats://127.0.0.1:4222`, with JetStream) and uses `gemma4:cloud` through a
local Ollama:

```bash
nats-server -js &
go run ./examples/router
```

The examples are tests too: each test supplies scripted models
(`stiggytest`) through the example's `run` function. `make examples` runs
them and checks the output exactly; `make examples-live` runs them against
`gemma4:cloud`. Both use the server at `$NATS_URL` and skip without one.

## Deployment

Every process of a deployment runs the same fleet file and picks its part:

```bash
stiggy run fleet.yaml -role engine -http :8080                 # one or more engines
stiggy run fleet.yaml -role workers -http :8080                # scale out
stiggy run fleet.yaml -role workers -only researcher,writer    # dedicated hosts
```

A fleet without flows, one that only exposes agents, starts no engine and
provisions nothing in NATS, so it needs no `-role`.

`stiggy agents` lists the agents on the bus, and `stiggy ask` prompts one:

```bash
stiggy agents -owner newsroom
stiggy ask -owner newsroom writer "Write two lines about NATS."
```

`ask` is a plain request over the NATS Agent Protocol: it stores nothing in
NATS. `-owner` is needed only when several owners serve the same name.

`/healthz` and `/readyz` serve health checks (`stiggy-dashboard` serves them too, on its own address). Logs share packtrail's keys
(`exec`, `node`, `attempt`, `agent`, `trace_id`, ...). Every step logs its
start and its end. The end line carries the outcome, duration, tokens, stop
reason, model and tool time, time to first token, the route and why it was
taken, and who answered a human review. An exposed agent does the same for
every request it answers, and `-log-level debug` adds each model and tool call.
`-log-format json` (or `STIGGY_LOG_LEVEL`, `STIGGY_LOG_FORMAT`) suits log
collectors.

A `tracing:` section exports OpenTelemetry spans over OTLP/HTTP (GenAI
semantic conventions; prompts and answers only with `content: {capture: true}`),
or writes them to a JSON-lines file or stderr. Each step's agent run, model
calls, tool calls and delegates nest under a `stiggy.step` span, tagged with
the execution, node and generation, which joins the execution's traceparent
when it has one:

```yaml
tracing: {exporter: otlp, endpoint: localhost:4318, insecure: true}
```

Usage counters (`tokens_in`, `tokens_cache_read`, `tokens_reasoning`,
`cost_usd`, `llm_calls`, `tool_calls`, per agent and per model) feed packtrail
budgets.

[deploy/](deploy) has Dockerfiles (`stiggy`, and `stiggy-dashboard` with a `HEALTHCHECK`) and a docker-compose setup. To operate executions, use
`stiggy get | history | progress | signal | resume | update | cancel | fork | rerun`,
or packtrail's CLI and `packtrail-ui` on the fleet's namespace.

## Development

```bash
make test           # tests with -race
make check          # test + lint + vet
make examples       # the examples, scripted (needs nats-server -js)
make examples-live  # the examples, against gemma4:cloud
make e2e            # end-to-end scenarios against a real model and Qdrant
make build          # stiggy, stiggy-design and stiggy-dashboard, into bin/
make web            # rebuild the embedded pages from designer/ and dashboard/ (Node)
make web-check      # fail if the committed pages are stale (CI runs it)
```

The pages are built into `cmd/stiggy-design/web` and
`cmd/stiggy-dashboard/web` and committed, so `go install` gives working
tools. After changing `designer/` or `dashboard/`, run `make web` and commit the
result.

For work on a page, run its tool (`stiggy-design my.stiggy.json` or
`stiggy-dashboard`) and, in `designer/` or `dashboard/`, `npm run dev`: Vite serves
the page with live reload and proxies `/api` to the tool. `-ui DIR` makes a
tool serve a page from a directory instead of its built-in one.

[e2e/](e2e) runs whole fleets against a real model through Ollama
(`gemma4:cloud` by default, `STIGGY_E2E_MODEL` to change it): map-reduce
research, plan-and-execute across three processes, RAG on Qdrant, a
supervisor with file tools, human review with fork, execution and long-term
memory, cross-team remote agents and delegates, a crew over the NATS Agent
Protocol, and the evaluator and debate patterns. `make e2e` starts Qdrant with
Docker (`make e2e-down` stops it) and needs Ollama with `nomic-embed-text` for
embeddings; `E2E_RUN=TestName` runs one scenario.

## License

Apache 2.0. See [LICENSE](LICENSE).
