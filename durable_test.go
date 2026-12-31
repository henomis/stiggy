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

package stiggy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/henomis/packtrail"
	"github.com/henomis/packtrail/packtrailtest"
	"github.com/henomis/phero/v2/llm"

	"github.com/henomis/stiggy"
	"github.com/henomis/stiggy/agentrun"
	"github.com/henomis/stiggy/config"
	"github.com/henomis/stiggy/spec"
	"github.com/henomis/stiggy/stiggytest"
)

// counted returns a tool that answers reply and counts its calls.
func counted(t *testing.T, name, reply string, n *atomic.Int32) *llm.Tool {
	t.Helper()

	tool, err := llm.NewTool(name, "Does "+name+".", func(context.Context, *struct{}) (string, error) {
		n.Add(1)

		return reply, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return tool
}

// durableFleet is a one-step flow whose agent a has the durable tool slow
// and the in-process tool fast.
const durableFleet = `
models: {m: {provider: x}}
agents:
  a: {model: m, tools: [slow, fast], memory: {type: execution}, max_iterations: %d}
  b: {model: m, tools: [slow], permissions: {deny: [slow]}}
flows:
  f:
    nodes:
      - {id: s, type: task, agent: a}
  denied:
    nodes:
      - {id: s, type: task, agent: b}
  ask:
    nodes:
      - {id: s, type: task, agent: a, routes: [human]}
`

func startDurable(t *testing.T, model llm.LLM, maxIter int, slow, fast *atomic.Int32) *stiggytest.Harness {
	t.Helper()

	return startYAML(t, fmt.Sprintf(durableFleet, maxIter), map[string]llm.LLM{"m": model},
		stiggy.WithToolSpec("slow", spec.Tool{Instances: []*llm.Tool{counted(t, "slow", "slow done", slow)}, Durable: true}),
		stiggy.WithTool("fast", counted(t, "fast", "fast done", fast)))
}

func answer(t *testing.T, st *packtrail.State) string {
	t.Helper()

	if st.Status != packtrail.StatusCompleted {
		t.Fatalf("status %s: %s", st.Status, st.Error)
	}

	var out struct{ Text string }
	if err := json.Unmarshal(st.Output, &out); err != nil {
		t.Fatalf("%v: %s", err, st.Output)
	}

	return out.Text
}

// TestDurableToolHops checks a round with a durable and an in-process call:
// the durable one runs once as a job of s-tools, the step runs in two hops,
// and the model sees both results.
func TestDurableToolHops(t *testing.T) {
	var slow, fast atomic.Int32

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if len(r.ToolResults) == 0 {
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "slow"}, {Tool: "fast"}}}
		}

		return stiggytest.Response{Text: strings.Join(r.ToolResults, " + ")}
	})

	h := startDurable(t, model, 0, &slow, &fast)
	st := h.Run(t, "f", map[string]any{"x": 1})

	if got := answer(t, st); got != "slow done + fast done" {
		t.Fatalf("answer = %q", got)
	}

	if slow.Load() != 1 || fast.Load() != 1 {
		t.Fatalf("slow ran %d, fast %d times, want once each", slow.Load(), fast.Load())
	}

	if st.Visits["s"] != 2 || st.Visits["s-tools"] != 1 {
		t.Fatalf("visits = %v, want s twice and s-tools once", st.Visits)
	}

	// The call is a journaled step: its result is the tools node's.
	var results []agentrun.ToolResult
	if err := st.Result("s-tools", &results); err != nil || len(results) != 1 || results[0].Result != "slow done" {
		t.Fatalf("s-tools result = %+v, %v", results, err)
	}

	if string(st.Channels["_tools_s"]) != "null" {
		t.Fatalf("_tools_s = %s, want cleared", st.Channels["_tools_s"])
	}

	// The memory turn is saved once, with both hops' messages.
	var mem []llm.Message
	if err := json.Unmarshal(st.Channels["_mem_a"], &mem); err != nil {
		t.Fatal(err)
	}

	users, tools := 0, 0

	for _, m := range mem {
		switch m.Role {
		case llm.RoleUser:
			users++
		case llm.RoleTool:
			tools++
		}
	}

	if users != 1 || tools != 2 || !strings.Contains(mem[len(mem)-1].TextContent(), "slow done") {
		t.Fatalf("memory = %d users, %d tool results: %+v", users, tools, mem)
	}
}

// TestDurableToolDenied checks a call the permissions deny never becomes a
// step.
func TestDurableToolDenied(t *testing.T) {
	var slow, fast atomic.Int32

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if len(r.ToolResults) == 0 {
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "slow"}}}
		}

		return stiggytest.Response{Text: r.ToolResults[0]}
	})

	h := startDurable(t, model, 0, &slow, &fast)
	st := h.Run(t, "denied", map[string]any{"x": 1})

	if got := answer(t, st); !strings.Contains(got, "denied") || slow.Load() != 0 || st.Visits["s-tools"] != 0 {
		t.Fatalf("answer %q, slow ran %d times, visits %v", got, slow.Load(), st.Visits)
	}
}

// TestDurableToolThenQuestion checks a question asked after a durable call
// ran: the reply resumes from the call's result, which does not run again.
func TestDurableToolThenQuestion(t *testing.T) {
	var slow, fast atomic.Int32

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		switch {
		case len(r.ToolResults) == 0:
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "slow"}}}
		case !strings.Contains(r.Prompt, "The human answered:"):
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "ask_human", Args: map[string]any{"question": "Ok?"}}}}
		}

		return stiggytest.Response{Text: "got " + r.ToolResults[0]}
	})

	h := startDurable(t, model, 0, &slow, &fast)
	ctx := ctxTimeout(t)

	id, err := h.Client.Start(ctx, "ask", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}

	waitInterrupted(t, h, id, "s")

	if err = h.Client.Resume(ctx, id, "s", "yes"); err != nil {
		t.Fatal(err)
	}

	st, err := h.Client.Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if got := answer(t, st); got != "got slow done" || slow.Load() != 1 {
		t.Fatalf("answer %q, slow ran %d times; want it once", got, slow.Load())
	}
}

// TestDurableToolMaxIterations checks the iteration limit spans hops.
func TestDurableToolMaxIterations(t *testing.T) {
	var slow, fast atomic.Int32

	model := stiggytest.Model(func(stiggytest.Request) stiggytest.Response {
		return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "slow"}}}
	})

	h := startDurable(t, model, 2, &slow, &fast)
	st := h.Run(t, "f", map[string]any{"x": 1})

	if st.Status != packtrail.StatusFailed || !strings.Contains(st.Error, "max_iterations") {
		t.Fatalf("status %s: %s", st.Status, st.Error)
	}

	if slow.Load() != 2 || st.Visits["s"] != 3 {
		t.Fatalf("slow ran %d times, visits %v; want 2 calls in 3 hops", slow.Load(), st.Visits)
	}
}

// TestDurableToolSurvivesCrash stops the app after the durable call
// completed, before the step's next hop ran, and starts another: the step
// resumes with the call's result and the call does not run again.
func TestDurableToolSurvivesCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("stopping the app waits for its drain budget (30s)")
	}

	srv := packtrailtest.Start(t)
	nc := srv.Connect(t)

	var slow, fast atomic.Int32

	tools := func() []stiggy.Option {
		return []stiggy.Option{
			stiggy.WithToolSpec("slow", spec.Tool{Instances: []*llm.Tool{counted(t, "slow", "slow done", &slow)}, Durable: true}),
			stiggy.WithTool("fast", counted(t, "fast", "fast done", &fast)),
		}
	}

	answers := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if len(r.ToolResults) == 0 {
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "slow"}}}
		}

		return stiggytest.Response{Text: "got " + strings.Join(r.ToolResults, ", ")}
	})

	// The first app dies on the hop after the call: it blocks until stopped.
	crashed := make(chan struct{})

	var once sync.Once

	dying := llm.Func(func(ctx context.Context, msgs []llm.Message, opts ...llm.CallOption) (*llm.Result, error) {
		for _, m := range msgs {
			if m.Role == llm.RoleTool {
				once.Do(func() { close(crashed) })
				<-ctx.Done()

				return nil, ctx.Err()
			}
		}

		return answers.Execute(ctx, msgs, opts...)
	})

	start := func(model llm.LLM) (*stiggy.App, func()) {
		fleet, src, err := config.Parse([]byte(fmt.Sprintf(durableFleet, 0)))
		if err != nil {
			t.Fatalf("%s", strings.Join(src.Describe(err), "\n"))
		}

		delete(fleet.Models, "m")

		app, err := stiggy.New(nc, append(tools(), stiggy.WithFleet(fleet), stiggy.WithModel("m", model))...)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)

		go func() { done <- app.Run(ctx) }()

		select {
		case <-app.Ready():
		case err = <-done:
			t.Fatalf("run: %v", err)
		}

		return app, func() {
			cancel()

			if rerr := <-done; rerr != nil {
				t.Errorf("run: %v", rerr)
			}
		}
	}

	ctx := ctxTimeout(t)

	app, stop := start(dying)

	id, err := app.Client().Start(ctx, "f", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-crashed:
	case <-ctx.Done():
		t.Fatal("the step never resumed after its tool call")
	}

	stop()

	if slow.Load() != 1 {
		t.Fatalf("slow ran %d times before the crash, want once", slow.Load())
	}

	app, stop = start(answers)
	defer stop()

	st, err := app.Client().Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if got := answer(t, st); got != "got slow done" || slow.Load() != 1 {
		t.Fatalf("answer %q, slow ran %d times; want it once", got, slow.Load())
	}
}

// twoDurableFleet is a one-step flow whose agent calls two durable tools,
// ok and bad, in one round.
const twoDurableFleet = `
models: {m: {provider: x}}
agents:
  a: {model: m, tools: [ok, bad]}
flows:
  f:
    nodes:
      - {id: s, type: task, agent: a, retry: {max_attempts: 2}}
`

// startTwoDurable starts twoDurableFleet with bad's handler and a model that
// calls ok and bad, then answers with the results it got.
func startTwoDurable(t *testing.T, okN *atomic.Int32, bad func(context.Context, *struct{}) (string, error),
) *stiggytest.Harness {
	t.Helper()

	badTool, err := llm.NewTool("bad", "Does bad.", bad)
	if err != nil {
		t.Fatal(err)
	}

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if len(r.ToolResults) == 0 {
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "ok"}, {Tool: "bad"}}}
		}

		return stiggytest.Response{Text: strings.Join(r.ToolResults, " + ")}
	})

	return startYAML(t, twoDurableFleet, map[string]llm.LLM{"m": model},
		stiggy.WithToolSpec("ok", spec.Tool{Instances: []*llm.Tool{counted(t, "ok", "ok done", okN)}, Durable: true}),
		stiggy.WithToolSpec("bad", spec.Tool{Instances: []*llm.Tool{badTool}, Durable: true}))
}

// TestDurableToolErrorIsResult checks two durable calls where the second
// tool returns an error: both jobs complete, the step resumes, the model
// reads the error as the call's result, and the first call runs once.
func TestDurableToolErrorIsResult(t *testing.T) {
	var okN, badN atomic.Int32

	h := startTwoDurable(t, &okN, func(context.Context, *struct{}) (string, error) {
		badN.Add(1)

		return "", fmt.Errorf("room taken")
	})
	st := h.Run(t, "f", map[string]any{"x": 1})

	got := answer(t, st)
	if !strings.HasPrefix(got, "ok done + ") || !strings.Contains(got, "room taken") {
		t.Fatalf("answer = %q, want ok's result and bad's error", got)
	}

	if okN.Load() != 1 || badN.Load() != 1 || st.Visits["s"] != 2 || st.Visits["s-tools"] != 1 {
		t.Fatalf("ok ran %d, bad %d times, visits %v", okN.Load(), badN.Load(), st.Visits)
	}
}

// TestDurableToolJobRetried checks two durable calls where the second job
// fails once (a panic, as a crash would): with the step's retry policy the
// job is retried, the step resumes with both results, and the first call
// does not run again.
func TestDurableToolJobRetried(t *testing.T) {
	var okN, badN atomic.Int32

	h := startTwoDurable(t, &okN, func(context.Context, *struct{}) (string, error) {
		if badN.Add(1) == 1 {
			panic("worker crashed mid-call")
		}

		return "bad done", nil
	})
	st := h.Run(t, "f", map[string]any{"x": 1})

	if st.Status != packtrail.StatusCompleted {
		t.Fatalf("status %s: %s; a failed tool job should be retried, not fail the execution", st.Status, st.Error)
	}

	if got := answer(t, st); got != "ok done + bad done" {
		t.Fatalf("answer = %q", got)
	}

	if okN.Load() != 1 || badN.Load() != 2 {
		t.Fatalf("ok ran %d, bad %d times; want ok once and bad twice", okN.Load(), badN.Load())
	}
}
