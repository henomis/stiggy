# durable

A tool marked `durable: true`. The concierge agent books a room with
`book_room`; because the tool is durable, the call does not run inside the
agent's step. The step stops after the round that asked for it, the call runs
as a job of the hidden node `book-tools`, and the step resumes with its
result. The booking is journaled like any step: if the worker died after it,
the agent would go on with the booking it made instead of booking twice.

In YAML, `durable: true` goes on the tool's entry:

```yaml
tools:
  booking: {type: mcp, url: https://hotel.example.com/mcp, durable: true}
```

## What you need

- NATS with JetStream, at `$NATS_URL` (default `nats://127.0.0.1:4222`):
  `nats-server -js`, or `docker run -p 4222:4222 nats -js`.
- Ollama on localhost, with access to `gemma4:cloud` (cloud models need
  `ollama signin`).

## Run

From the repository root:

```bash
nats-server -js &
go run ./examples/durable
```

It prints the execution's status, the step's hops and the booking (a real
model's wording varies):

```
execution 5f0R...: completed
agent step hops: 2, tool steps: 1, bookings made: 1
Done: booked Ada on 2027-01-15, reference R-001.
```

`stiggy-dashboard` shows the booking under the `book` step, with its
arguments and result.

## Test

```bash
go test ./examples/durable                           # scripted model, output checked
STIGGY_EXAMPLE_LIVE=1 go test -v ./examples/durable  # against gemma4:cloud
```

Both need the NATS server; without one the test is skipped. The crash case
(the worker stops after the call, another one resumes the step) is covered by
`TestDurableToolSurvivesCrash` in the repository root.
