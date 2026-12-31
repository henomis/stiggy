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

package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/henomis/packtrail/worker"
	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/memory"

	"github.com/henomis/stiggy/internal/jobctx"
	"github.com/henomis/stiggy/spec"
)

// errToolDeferred stops a step's run after a round that called a durable
// tool: the calls run as jobs of the step's hidden tools node.
var errToolDeferred = errors.New("agentrun: tool call deferred to a durable step")

// ToolCall is one durable tool call: the item of a tools node job.
type ToolCall struct {
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolResult is the output of a tools node job. Error is set when the tool
// failed; the model sees it as the call's result, as for an in-process call.
type ToolResult struct {
	CallID string `json:"call_id"`
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
}

// toolHop is a step's state between its hops, in its hidden tools channel.
type toolHop struct {
	// Messages are the run's messages so far: the step's turn.
	Messages   []llm.Message `json:"messages"`
	Calls      []ToolCall    `json:"calls"`
	Iterations int           `json:"iterations"`
	Route      string        `json:"route,omitempty"`
	Reason     string        `json:"reason,omitempty"`
	// Saved counts the leading Messages already in the agent's long-term
	// memory: a reviewed hop saved them before the human's feedback.
	// shortcut: a fork with per_execution memory starts a new, empty session
	// but keeps Saved, so its memory starts mid-turn; track the session if
	// forks of reviewed durable steps matter.
	Saved int `json:"saved,omitempty"`
}

type deferralsKey struct{}

// deferrals collects the durable calls of one step run of agent.
type deferrals struct {
	agent string

	mu    sync.Mutex
	calls []ToolCall
}

func (d *deferrals) add(c ToolCall) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.calls = append(d.calls, c)
}

// Durable returns the middleware of agentName's durable tools. Install it
// after any permission middleware, so a denied call never becomes a step. In
// a flow task step of agentName it records the call and stops the run after
// the round; anywhere else (exposed agents, delegates, map items, the tools
// node's own jobs) the tool runs in-process.
func Durable(agentName string) llm.ToolMiddleware {
	return func(tool *llm.Tool, next llm.ToolHandler) llm.ToolHandler {
		return func(ctx context.Context, arguments string) (any, error) {
			d, _ := ctx.Value(deferralsKey{}).(*deferrals)
			tc, ok := llm.ToolCallFromContext(ctx)

			if d == nil || d.agent != agentName || !ok {
				return next(ctx, arguments)
			}

			d.add(ToolCall{CallID: tc.ID, Name: tool.Name(), Arguments: arguments})

			return nil, agent.StopRun(errToolDeferred)
		}
	}
}

// durableRun is a step run whose durable tool calls hop to its tools node.
type durableRun struct {
	channel string
	prev    *toolHop // the state of the previous hop, nil on the first
	defs    *deferrals
	mem     *hopMem
	// transcript is the input of a resumed hop: the human's replies, if any.
	transcript string
}

// durable returns the durable run of job, nil when its node has no tools
// node. A job entered from its tools node resumes from the stored state with
// the tool results swapped in.
func (r *runner) durable(ctx context.Context, job *worker.Job, h *hitl, query string, mem memory.Memory,
) (*durableRun, error) {
	n, err := r.flows.node(ctx, job)
	if err != nil || n == nil || !n.AllowsDynamic(spec.ToolsNode(job.Node)) {
		return nil, err
	}

	d := &durableRun{
		channel: spec.ToolsChannel(job.Node), defs: &deferrals{agent: r.a.Name},
		mem: &hopMem{inner: mem, query: query},
	}

	if job.Context.LastNode != spec.ToolsNode(job.Node) {
		return d, nil
	}

	// A human's reply resumes from the stored messages too, with the reply
	// as input: restarting from the prompt would run the durable calls again.
	d.transcript = h.transcript()

	var prev toolHop
	if err = job.Channel(d.channel, &prev); err != nil {
		return nil, worker.Permanent(fmt.Errorf("agentrun: durable tools state: %w", err))
	}

	var results []ToolResult
	if err = json.Unmarshal(job.Context.Results[spec.ToolsNode(job.Node)], &results); err != nil {
		return nil, worker.Permanent(fmt.Errorf("agentrun: durable tool results: %w", err))
	}

	if err = swapResults(prev.Messages, prev.Calls, results); err != nil {
		return nil, worker.Permanent(err)
	}

	// A review of this step saved the turn to long-term memory (execution
	// memory dropped it), whatever this reply is: feedback, or a question
	// asked after it.
	reviewed := slices.ContainsFunc(h.rec.Turns, func(t turn) bool { return t.Kind == kindReview })
	if _, exec := mem.(*chanMem); reviewed && !exec {
		prev.Saved = len(prev.Messages)
	}

	d.prev, d.mem.prior, d.mem.saved = &prev, prev.Messages, prev.Saved

	return d, nil
}

// swapResults replaces the placeholder results of calls in messages with
// their results.
func swapResults(messages []llm.Message, calls []ToolCall, results []ToolResult) error {
	byID := make(map[string]ToolResult, len(results))
	for _, res := range results {
		byID[res.CallID] = res
	}

	names := make(map[string]string, len(calls))
	for _, c := range calls {
		names[c.CallID] = c.Name
	}

	for i := range messages {
		m := &messages[i]

		name, pending := names[m.ToolCallID]
		if m.Role != llm.RoleTool || !pending {
			continue
		}

		res, ok := byID[m.ToolCallID]
		if !ok {
			return fmt.Errorf("agentrun: no result for durable tool call %q", m.ToolCallID)
		}

		text := res.Result
		if res.Error != "" {
			// What phero tells the model about an in-process failure.
			text = fmt.Sprintf("Error executing tool '%s': %s", name, res.Error)
		}

		m.Parts, m.ToolError = []llm.ContentPart{llm.Text(text)}, res.Error != ""
	}

	return nil
}

// start prepares ag and ctx for this hop and returns the run's input: on a
// resumed hop, which continues from the stored messages, only the human's
// replies.
func (d *durableRun) start(ctx context.Context, ag *agent.Agent, ctl *control, limit int, input string,
) (context.Context, string, error) {
	ag.SetMemory(d.mem)
	ctx = context.WithValue(ctx, deferralsKey{}, d.defs)

	if d.prev == nil {
		return ctx, input, nil
	}

	left := limit - d.prev.Iterations
	if left <= 0 {
		return nil, "", agent.ErrMaxIterationsReached
	}

	ag.SetMaxIterations(left)

	ctl.next, ctl.reason = d.prev.Route, d.prev.Reason

	return ctx, d.transcript, nil
}

// deferred is the result of a hop that deferred calls: on to the tools node,
// with the state the next hop resumes from.
func (d *durableRun) deferred(job *worker.Job, res *agent.Result, ctl *control, usage map[string]float64,
) *worker.Result {
	st := toolHop{Messages: d.mem.turn(), Calls: d.defs.calls}
	st.Route, st.Reason = ctl.route()

	if d.prev != nil {
		st.Iterations, st.Saved = d.prev.Iterations, d.prev.Saved
	}

	if res != nil && res.Summary != nil {
		st.Iterations += res.Summary.Iterations
	}

	return &worker.Result{Next: spec.ToolsNode(job.Node), Writes: map[string]any{d.channel: st}, Usage: usage}
}

// clearHop adds to writes the clearing of job's stored durable hop, if it has
// one: an approved review ends the step without finish.
func clearHop(job *worker.Job, writes map[string]any) map[string]any {
	ch := spec.ToolsChannel(job.Node)
	if v := job.Context.Channels[ch]; len(v) == 0 || string(v) == jsonNull {
		return writes
	}

	if writes == nil {
		writes = map[string]any{}
	}

	writes[ch] = nil

	return writes
}

// finish saves the step's turn, but what is already saved, to the agent's
// own memory, and returns the write that clears the tools channel.
func (d *durableRun) finish(ctx context.Context) (map[string]any, error) {
	if inner := d.mem.inner; inner != nil {
		turn := d.mem.turn()
		if d.prev != nil {
			turn = turn[d.prev.Saved:]
		}

		if len(turn) > 0 {
			if err := inner.Save(ctx, turn); err != nil {
				return nil, fmt.Errorf("agentrun: memory: %w", err)
			}
		}
	}

	return map[string]any{d.channel: nil}, nil
}

// hopMem is the memory of a durable run: the agent's own memory, then the
// step's messages of the previous hops. It keeps what the run adds, and
// saves nothing to the agent's memory until the step ends (finish).
type hopMem struct {
	inner memory.Memory
	// query retrieves from inner: the step prompt, also on a resumed hop,
	// whose run has no input.
	query string
	prior []llm.Message
	// saved counts the leading prior messages inner already returns.
	saved int

	mu    sync.Mutex
	added []llm.Message
}

func (m *hopMem) Save(_ context.Context, messages []llm.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.added = append(m.added, messages...)

	return nil
}

// shortcut: a snapshot store is read as a plain memory and compaction does
// not span hops; make hopMem a SnapshotStore if durable steps need them.
func (m *hopMem) Retrieve(ctx context.Context, _ string) ([]llm.Message, error) {
	var base []llm.Message

	if m.inner != nil {
		var err error
		if base, err = m.inner.Retrieve(ctx, m.query); err != nil {
			return nil, err
		}
	}

	return slices.Concat(base, m.prior[m.saved:]), nil
}

func (m *hopMem) Clear(context.Context) error { return ErrClearUnsupported }

func (m *hopMem) turn() []llm.Message {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Concat(m.prior, m.added)
}

// ToolHandler returns the worker handler of a's tools nodes: each job runs
// one durable call (job.Item, a ToolCall) of a's tools and outputs its
// ToolResult. A tool's error is its result, as in-process; a cancelled or
// timed-out call, or a panic (the worker recovers it), fails the job's
// attempt, retried under the step's retry policy like the step itself.
func ToolHandler(a Agent) worker.Handler {
	return func(ctx context.Context, job *worker.Job) (*worker.Result, error) {
		var c ToolCall
		if err := json.Unmarshal(job.Context.Item, &c); err != nil {
			return nil, worker.Permanent(fmt.Errorf("agentrun: durable tool call: %w", err))
		}

		i := slices.IndexFunc(a.Tools, func(t *llm.Tool) bool { return t.Name() == c.Name })
		if i < 0 {
			return nil, worker.Permanent(fmt.Errorf("agentrun: agent %q has no tool %q", a.Name, c.Name))
		}

		ctx = jobctx.With(ctx, jobInfo(job, a.Name))
		ctx = llm.ContextWithToolCall(ctx, llm.ToolCall{
			ID: c.CallID, Type: llm.ToolTypeFunction, Function: llm.FunctionCall{Name: c.Name, Arguments: c.Arguments},
		})

		out, err := a.Tools[i].Handle(ctx, c.Arguments)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		res := ToolResult{CallID: c.CallID}
		if err != nil {
			res.Error = err.Error()
		} else if res.Result, err = toolText(out); err != nil {
			return nil, worker.Permanent(err)
		}

		return &worker.Result{Output: res}, nil
	}
}

// toolText is a tool's result as the model reads it.
func toolText(v any) (string, error) {
	switch v := v.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case []llm.ContentPart:
		return llm.TextContent(v...), nil
	}

	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("agentrun: tool result: %w", err)
	}

	return string(b), nil
}
