// Copyright 2026 Simone Vellei
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Command durable shows a durable tool: the agent books a room with a tool
// marked durable: true, so the booking runs as a step of its own, journaled
// like any step. If the worker died after the booking, the agent's step
// would resume with its result instead of booking twice. The program prints
// the step's hops and how many times the tool ran.
//
// It needs NATS with JetStream ($NATS_URL, default nats://127.0.0.1:4222)
// and Ollama serving gemma4:cloud:
//
//	nats-server -js &
//	go run ./examples/durable
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"sync/atomic"

	"github.com/nats-io/nats.go"

	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/llm/openai"

	"github.com/henomis/stiggy"
	"github.com/henomis/stiggy/config"
	"github.com/henomis/stiggy/spec"
)

// fleet is what `stiggy run fleet.yaml` would serve; the model and the tool
// come from Go below. With a YAML tool type, durable: true goes on its entry.
const fleet = `
namespace: example-durable
agents:
  concierge:
    model: main
    role: Concierge
    goal: Book what the guest asks for with book_room, then confirm it in one sentence.
    tools: [booking]
flows:
  book:
    nodes:
      - {id: book, type: task, agent: concierge, prompt: "Book a room for {{.input.guest}} on {{.input.date}}."}
`

type booking struct {
	Guest string `json:"guest" jsonschema:"The guest's name."`
	Date  string `json:"date" jsonschema:"The night to book, as YYYY-MM-DD."`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	url := os.Getenv("NATS_URL")
	if url == "" {
		url = nats.DefaultURL
	}

	nc, err := nats.Connect(url, nats.Name("stiggy-example-durable"))
	if err != nil {
		log.Fatal(err)
	}
	defer nc.Close()

	if err = run(ctx, nc, newModel(), os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// newModel is gemma4:cloud through a local Ollama, one call at a time.
func newModel() spec.Model {
	return spec.Model{
		Instance:  openai.New("ollama", openai.WithOllamaBaseURL(), openai.WithModel("gemma4:cloud")),
		Retries:   5,
		RateLimit: &spec.RateLimit{MaxConcurrent: 1},
	}
}

func run(ctx context.Context, nc *nats.Conn, model spec.Model, out io.Writer) error {
	f, _, err := config.Parse([]byte(fleet))
	if err != nil {
		return err
	}

	var booked atomic.Int32

	book, err := llm.NewTool("book_room", "Books a hotel room and returns the booking reference.",
		func(_ context.Context, in *booking) (string, error) {
			n := booked.Add(1)

			return fmt.Sprintf("booked %s on %s, reference R-%03d", in.Guest, in.Date, n), nil
		})
	if err != nil {
		return err
	}

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	app, err := stiggy.New(nc, stiggy.WithFleet(f), stiggy.WithModelSpec("main", model), stiggy.WithLogger(quiet),
		stiggy.WithToolSpec("booking", spec.Tool{Instances: []*llm.Tool{book}, Durable: true}))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)

	go func() { done <- app.Run(ctx) }()

	select {
	case <-app.Ready():
	case err = <-done:
		cancel()

		return err
	}

	defer func() {
		cancel()
		<-done
	}()

	id, err := app.Client().Start(ctx, "book", map[string]any{"guest": "Ada", "date": "2027-01-15"})
	if err != nil {
		return err
	}

	st, err := app.Client().Wait(ctx, id)
	if err != nil {
		return err
	}

	var answer struct{ Text string }
	if err = st.DecodeOutput(&answer); err != nil {
		return err
	}

	fmt.Fprintf(out, "execution %s: %s\n", id, st.Status)
	fmt.Fprintf(out, "agent step hops: %d, tool steps: %d, bookings made: %d\n",
		st.Visits["book"], st.Visits["book-tools"], booked.Load())
	fmt.Fprintln(out, answer.Text)

	return nil
}
