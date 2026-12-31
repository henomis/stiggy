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
	"slices"
	"strings"
	"sync"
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

// TestDurableToolReviewMemory reviews the answer of a durable step whose agent
// has long-term memory. After feedback (answered at once, with another
// durable call, or with a question first) and approval, no model request
// holds a tool call twice, and a later execution of the session sees each
// durable call once, as it would an in-process call.
func TestDurableToolReviewMemory(t *testing.T) {
	for _, tc := range []struct {
		name string
		// feedback is the model's first answer after the human's feedback.
		feedback stiggytest.Response
		question bool
	}{
		{name: "answer", feedback: stiggytest.Response{Text: "short draft"}},
		{name: "another call", feedback: stiggytest.Response{Calls: []stiggytest.Call{{Tool: "ok"}}}},
		{name: "question", question: true, feedback: stiggytest.Response{Calls: []stiggytest.Call{
			{Tool: "ask_human", Args: map[string]any{"question": "How short?"}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testReviewMemory(t, tc.feedback, tc.question)
		})
	}
}

func testReviewMemory(t *testing.T, feedback stiggytest.Response, question bool) {
	t.Helper()

	var okN atomic.Int32

	var (
		mu   sync.Mutex
		last []llm.Message
		dups []string
	)

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		mu.Lock()
		last = r.Messages

		if id := repeatedCall(r.Messages); id != "" {
			dups = append(dups, id)
		}
		mu.Unlock()

		switch {
		case strings.Contains(r.Prompt, "The human answered:"), strings.Contains(r.Prompt, "asked for changes") &&
			len(r.ToolResults) > 1:
			return stiggytest.Response{Text: "short draft"}
		case strings.Contains(r.Prompt, "asked for changes"):
			return feedback
		case len(r.ToolResults) == 0:
			return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "ok"}}}
		}

		return stiggytest.Response{Text: "long draft"}
	})

	h := startYAML(t, `
models: {m: {provider: x}}
agents: {a: {model: m, tools: [ok], memory: {type: simple}}}
flows:
  f:
    nodes:
      - {id: s, type: task, agent: a, human_input: true, routes: [human]}
  again:
    nodes:
      - {id: s, type: task, agent: a}
`, map[string]llm.LLM{"m": model},
		stiggy.WithToolSpec("ok", spec.Tool{Instances: []*llm.Tool{counted(t, "ok", "ok done", &okN)}, Durable: true}))

	ctx := ctxTimeout(t)

	id, err := h.Client.Start(ctx, "f", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}

	waitInterruptedWith(t, h, id, "s", "long draft")

	if err = h.Client.Resume(ctx, id, "s", map[string]any{"feedback": "shorter"}); err != nil {
		t.Fatal(err)
	}

	if question {
		waitInterruptedWith(t, h, id, "s", "How short?")

		if err = h.Client.Resume(ctx, id, "s", "very"); err != nil {
			t.Fatal(err)
		}
	}

	waitInterruptedWith(t, h, id, "s", "short draft")

	if err = h.Client.Resume(ctx, id, "s", map[string]any{"approve": true}); err != nil {
		t.Fatal(err)
	}

	st, err := h.Client.Wait(ctx, id)
	if err != nil || st.Status != packtrail.StatusCompleted {
		t.Fatalf("status %v (%v)", st, err)
	}

	// Approval ends the step: its stored hop is cleared.
	if ch := string(st.Channels["_tools_s"]); ch != "" && ch != "null" {
		t.Fatalf("_tools_s = %s, want cleared", ch)
	}

	if again := h.Run(t, "again", map[string]any{"x": 2}); again.Status != packtrail.StatusCompleted {
		t.Fatalf("second execution: %s: %s", again.Status, again.Error)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(dups) > 0 {
		t.Fatalf("model requests repeated tool calls %v", dups)
	}

	want := int32(1)
	if len(feedback.Calls) > 0 && feedback.Calls[0].Tool == "ok" {
		want = 2
	}

	if rep := repeatedCall(last); rep != "" || okN.Load() != want {
		t.Fatalf("memory repeats tool call %q, ok ran %d times; want no repeat and %d runs", rep, okN.Load(), want)
	}
}

// repeatedCall returns a tool call id that msgs hold twice, as a call or as a
// result, or "".
func repeatedCall(msgs []llm.Message) string {
	calls, results := map[string]int{}, map[string]int{}

	for _, m := range msgs {
		for _, c := range m.ToolCalls {
			if calls[c.ID]++; calls[c.ID] > 1 {
				return c.ID
			}
		}

		if m.Role == llm.RoleTool {
			if results[m.ToolCallID]++; results[m.ToolCallID] > 1 {
				return m.ToolCallID
			}
		}
	}

	return ""
}

// TestDurableToolOnFailure checks a tool job that fails permanently routes to
// its step's on_failure, as a failure of the step itself would.
func TestDurableToolOnFailure(t *testing.T) {
	bad := newTool(t, "bad", func(context.Context, *struct{}) (map[string]any, error) {
		return map[string]any{"c": make(chan int)}, nil
	})

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if !slices.Contains(r.Tools, "bad") {
			return stiggytest.Response{Text: "fallback"}
		}

		return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "bad"}}}
	})

	h := startYAML(t, `
models: {m: {provider: x}}
agents:
  a: {model: m, tools: [bad]}
  b: {model: m}
flows:
  f:
    nodes:
      - {id: s, type: task, agent: a, on_failure: fb}
      - {id: fb, type: task, agent: b}
`, map[string]llm.LLM{"m": model},
		stiggy.WithToolSpec("bad", spec.Tool{Instances: []*llm.Tool{bad}, Durable: true}))

	st := h.Run(t, "f", map[string]any{"x": 1})

	if got := answer(t, st); got != "fallback" || st.Visits["fb"] != 1 {
		t.Fatalf("answer %q, visits %v; want fb to handle the failed tool job", got, st.Visits)
	}
}

// TestDurableToolPatternRounds checks a durable round does not use up a
// pattern's loop limit: the generator of an evaluator_optimizer and a crew
// task each make one durable call per round, and still get every round.
func TestDurableToolPatternRounds(t *testing.T) {
	for _, tc := range []struct{ name, yaml, flow string }{
		{"evaluator_optimizer", `
patterns:
  loop: {type: evaluator_optimizer, generator: writer, evaluator: editor, max_rounds: 3}
`, "loop"},
		{"crew guardrail", `
crews:
  loop:
    tasks:
      - {id: draft, agent: writer, description: Write., guardrail: {agent: editor, max_retries: 2}}
`, "loop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups, drafts atomic.Int32

			model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
				switch {
				case roleOf(r.System) == "Editor":
					return stiggytest.Response{Text: `{"pass": false, "valid": false, "feedback": "more"}`}
				case len(r.ToolResults) == 0:
					return stiggytest.Response{Calls: []stiggytest.Call{{Tool: "lookup"}}}
				}

				drafts.Add(1)

				return stiggytest.Response{Text: "draft"}
			})

			h := startYAML(t, `
models: {m: {provider: x}}
agents:
  writer: {model: m, role: Writer, tools: [lookup]}
  editor: {model: m, role: Editor}
`+tc.yaml, map[string]llm.LLM{"m": model},
				stiggy.WithToolSpec("lookup", spec.Tool{Instances: []*llm.Tool{counted(t, "lookup", "facts", &lookups)}, Durable: true}))

			completed(t, h.Run(t, tc.flow, map[string]any{"task": "x"}))

			if drafts.Load() != 3 || lookups.Load() != 3 {
				t.Fatalf("%d drafts, %d lookups; want 3 rounds", drafts.Load(), lookups.Load())
			}
		})
	}
}

// TestDurableToolMaxParallel checks the agent's max_parallel_tools bounds its
// durable calls of one answer, as it bounds in-process ones.
func TestDurableToolMaxParallel(t *testing.T) {
	var running, peak, firsts atomic.Int32

	slow := newTool(t, "slow", func(context.Context, *numArgs) (string, error) {
		n := running.Add(1)
		defer running.Add(-1)

		for p := peak.Load(); n > p; p = peak.Load() {
			if peak.CompareAndSwap(p, n) {
				break
			}
		}

		time.Sleep(50 * time.Millisecond)

		return "done", nil
	})

	model := stiggytest.Model(func(r stiggytest.Request) stiggytest.Response {
		if len(r.ToolResults) == 0 {
			firsts.Add(1)

			return stiggytest.Response{Calls: []stiggytest.Call{
				{Tool: "slow", Args: numArgs{N: 1}}, {Tool: "slow", Args: numArgs{N: 2}}, {Tool: "slow", Args: numArgs{N: 3}},
			}}
		}

		return stiggytest.Response{Text: strings.Join(r.ToolResults, " + ")}
	})

	h := startYAML(t, `
models: {m: {provider: x}}
agents: {a: {model: m, tools: [slow], max_parallel_tools: 1}}
flows:
  f:
    nodes:
      - {id: s, type: task, agent: a}
`, map[string]llm.LLM{"m": model},
		stiggy.WithToolSpec("slow", spec.Tool{Instances: []*llm.Tool{slow}, Durable: true}))

	if got := answer(t, h.Run(t, "f", map[string]any{"x": 1})); got != "done + done + done" || peak.Load() != 1 {
		t.Fatalf("answer %q, %d calls ran at once; want 1", got, peak.Load())
	}
}
