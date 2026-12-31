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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henomis/packtrail"
	"github.com/henomis/phero/v2/llm"

	"github.com/henomis/stiggy"
	"github.com/henomis/stiggy/spec"
	"github.com/henomis/stiggy/stiggytest"
)

// numArgs is the input of the test tools: which call this is.
type numArgs struct {
	N int `json:"n"`
}

// startDurableTools starts a one-step flow f (step s, with the node fields
// extra, such as ", retry: {...}") whose agent a has the durable tools given.
// The model calls calls in its first round, then answers with the results
// joined by " + ". firsts counts the model's first-round calls.
func startDurableTools(t *testing.T, extra string, calls []stiggytest.Call, firsts *atomic.Int32,
	tools ...*llm.Tool,
) *stiggytest.Harness {
	t.Helper()

	names := make([]string, len(tools))
	opts := make([]stiggy.Option, len(tools))

	for i, tool := range tools {
		names[i] = tool.Name()
		opts[i] = stiggy.WithToolSpec(tool.Name(), spec.Tool{Instances: []*llm.Tool{tool}, Durable: true})
	}

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if len(r.ToolResults) == 0 {
			firsts.Add(1)

			return stiggytest.Response{Calls: calls}
		}

		return stiggytest.Response{Text: strings.Join(r.ToolResults, " + ")}
	})

	fleet := fmt.Sprintf(`
models: {m: {provider: x}}
agents:
  a: {model: m, tools: [%s]}
flows:
  f:
    nodes:
      - {id: s, type: task, agent: a%s}
`, strings.Join(names, ", "), extra)

	return startYAML(t, fleet, map[string]llm.LLM{"m": model}, opts...)
}

func newTool[I, O any](t *testing.T, name string, fn func(context.Context, *I) (O, error)) *llm.Tool {
	t.Helper()

	tool, err := llm.NewTool(name, "Does "+name+".", fn)
	if err != nil {
		t.Fatal(err)
	}

	return tool
}

// TestDurableToolRetriesExhausted checks a tool job that fails on every
// attempt: once the step's retries run out the execution fails, and the call
// that completed is not run again.
//
// This pins today's behaviour. In-process, the model would read the error
// instead; whether the last failure should become the call's result is open.
func TestDurableToolRetriesExhausted(t *testing.T) {
	var okN, badN, firsts atomic.Int32

	ok := counted(t, "ok", "ok done", &okN)
	bad := newTool(t, "bad", func(context.Context, *struct{}) (string, error) {
		badN.Add(1)
		panic("always")
	})

	h := startDurableTools(t, ", retry: {max_attempts: 3, delay: 10ms}",
		[]stiggytest.Call{{Tool: "ok"}, {Tool: "bad"}}, &firsts, ok, bad)
	st := h.Run(t, "f", map[string]any{"x": 1})

	if st.Status != packtrail.StatusFailed || !strings.Contains(st.Error, `"s-tools"`) {
		t.Fatalf("status %s: %s; want s-tools to fail the execution", st.Status, st.Error)
	}

	if okN.Load() != 1 || badN.Load() != 3 || firsts.Load() != 1 {
		t.Fatalf("ok ran %d, bad %d times, first round %d; want 1, 3, 1", okN.Load(), badN.Load(), firsts.Load())
	}
}

// TestDurableToolHangs checks a tool that never returns on its own, in a step
// with a timeout: its job must be bounded like the step, so the execution
// ends instead of waiting for ever.
func TestDurableToolHangs(t *testing.T) {
	var firsts atomic.Int32

	stopped := make(chan struct{})
	hang := newTool(t, "hang", func(ctx context.Context, _ *struct{}) (string, error) {
		<-ctx.Done()
		close(stopped)

		return "", ctx.Err()
	})

	h := startDurableTools(t, ", timeout: 1s", []stiggytest.Call{{Tool: "hang"}}, &firsts, hang)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	id, err := h.Client.Start(ctx, "f", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("the hanging tool was never stopped: the step's timeout does not reach its tool job")
	}

	st, err := h.Client.Wait(ctx, id)
	if err != nil {
		t.Fatalf("execution never ended: %v", err)
	}

	if st.Status == packtrail.StatusCompleted {
		t.Fatalf("status %s, want the timeout to fail the call", st.Status)
	}
}

// TestDurableToolBadResult checks a tool whose result cannot be turned into
// text: the job fails permanently, without retries, and fails the execution.
//
// This pins today's behaviour: the tool already ran, so retrying would repeat
// its effect. Whether the model should read the error instead is open.
func TestDurableToolBadResult(t *testing.T) {
	var badN, firsts atomic.Int32

	bad := newTool(t, "bad", func(context.Context, *struct{}) (map[string]any, error) {
		badN.Add(1)

		return map[string]any{"c": make(chan int)}, nil
	})

	h := startDurableTools(t, ", retry: {max_attempts: 3, delay: 10ms}", []stiggytest.Call{{Tool: "bad"}}, &firsts, bad)
	st := h.Run(t, "f", map[string]any{"x": 1})

	if st.Status != packtrail.StatusFailed || !strings.Contains(st.Error, "tool result") {
		t.Fatalf("status %s: %s", st.Status, st.Error)
	}

	if badN.Load() != 1 {
		t.Fatalf("bad ran %d times, want once: a permanent error is not retried", badN.Load())
	}
}

// TestDurableToolCancelled cancels the execution while its tool job runs: the
// tool's context is cancelled, the execution is cancelled, and the step does
// not resume.
func TestDurableToolCancelled(t *testing.T) {
	var firsts atomic.Int32

	running, stopped := make(chan struct{}), make(chan struct{})
	hang := newTool(t, "hang", func(ctx context.Context, _ *struct{}) (string, error) {
		close(running)
		<-ctx.Done()
		close(stopped)

		return "", ctx.Err()
	})

	h := startDurableTools(t, "", []stiggytest.Call{{Tool: "hang"}}, &firsts, hang)
	ctx := ctxTimeout(t)

	id, err := h.Client.Start(ctx, "f", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}

	<-running

	if err = h.Client.Cancel(ctx, id, "test"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("the tool's context was never cancelled")
	}

	st, err := h.Client.Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if st.Status != packtrail.StatusCancelled || st.Visits["s"] != 1 {
		t.Fatalf("status %s, visits %v; want cancelled with s run once", st.Status, st.Visits)
	}
}

// TestDurableToolRerun reruns the tools node of a completed execution: the
// calls run again and the step resumes from its stored conversation, without
// asking the model for the first round again.
func TestDurableToolRerun(t *testing.T) {
	var okN, firsts atomic.Int32

	ok := counted(t, "ok", "ok done", &okN)
	h := startDurableTools(t, "", []stiggytest.Call{{Tool: "ok"}}, &firsts, ok)
	st := h.Run(t, "f", map[string]any{"x": 1})

	if got := answer(t, st); got != "ok done" {
		t.Fatalf("answer = %q", got)
	}

	ctx := ctxTimeout(t)

	id, err := h.Client.Rerun(ctx, st.ExecID, "s-tools")
	if err != nil {
		t.Fatal(err)
	}

	if st, err = h.Client.Wait(ctx, id); err != nil {
		t.Fatal(err)
	}

	if got := answer(t, st); got != "ok done" || okN.Load() != 2 || firsts.Load() != 1 {
		t.Fatalf("answer %q, ok ran %d times, first round %d; want ok twice and one first round",
			got, okN.Load(), firsts.Load())
	}
}

// TestDurableToolManyCalls checks several durable calls in one round that
// finish in reverse order: each result reaches the call that asked for it.
func TestDurableToolManyCalls(t *testing.T) {
	var firsts atomic.Int32

	echo := newTool(t, "echo", func(_ context.Context, in *numArgs) (string, error) {
		time.Sleep(time.Duration(4-in.N) * 50 * time.Millisecond)

		return fmt.Sprintf("r%d", in.N), nil
	})

	calls := []stiggytest.Call{
		{Tool: "echo", Args: numArgs{N: 1}}, {Tool: "echo", Args: numArgs{N: 2}}, {Tool: "echo", Args: numArgs{N: 3}},
	}

	h := startDurableTools(t, "", calls, &firsts, echo)
	st := h.Run(t, "f", map[string]any{"x": 1})

	if got := answer(t, st); got != "r1 + r2 + r3" {
		t.Fatalf("answer = %q, want each result on its own call", got)
	}

	if st.Visits["s"] != 2 || st.Visits["s-tools"] != 1 {
		t.Fatalf("visits = %v, want the three calls in one hop", st.Visits)
	}
}
