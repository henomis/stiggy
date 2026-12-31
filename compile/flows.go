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

package compile

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/henomis/packtrail"
	"github.com/henomis/packtrail/flow"

	"github.com/henomis/stiggy/spec"
)

func (c *compiler) flows() []*flow.Flow {
	out := make([]*flow.Flow, 0, len(c.fleet.Flows))

	for _, name := range sortedKeys(c.fleet.Flows) {
		f := c.fleet.Flows[name]
		path := "flows." + name

		if f == nil {
			c.errorf(path, "flow is nil")

			continue
		}

		before := len(c.errs)

		c.checkName(path, "flow", name)

		for _, ch := range sortedKeys(f.Channels) {
			if strings.HasPrefix(ch, spec.MemoryChannelPrefix) {
				c.errorf(path+".channels."+ch, "channel names starting with %q are reserved for agent memory",
					spec.MemoryChannelPrefix)
			}

			if strings.HasPrefix(ch, spec.ToolsChannelPrefix) {
				c.errorf(path+".channels."+ch, "channel names starting with %q are reserved for durable tool calls",
					spec.ToolsChannelPrefix)
			}
		}

		if f.Name != name {
			c.errorf(path+".name", "name %q does not match the flow key %q", f.Name, name)
		}

		fc := newFlowCtx(f)
		for i := range f.Nodes {
			c.node(path, fc, &f.Nodes[i], i)
		}

		// stiggy's own checks cover its fields with better messages; packtrail
		// would repeat some of them (a bad route is also a dangling dynamic
		// edge), so it only runs on flows stiggy accepts.
		if len(c.errs) > before {
			continue
		}

		// Clone normalizes the flow the way packtrail stores it (JSON shapes)
		// and validates the copy.
		clone, err := c.withDurableTools(path, fc, c.withMemoryChannels(f)).Clone()
		if err != nil {
			c.packtrailErrors(path, err)

			continue
		}

		out = append(out, clone)
	}

	return out
}

// withMemoryChannels returns f with the hidden channel of every agent with
// execution memory that runs in it; f itself is not modified.
func (c *compiler) withMemoryChannels(f *flow.Flow) *flow.Flow {
	var add []string

	for i := range f.Nodes {
		step, ok, err := spec.StepOf(&f.Nodes[i])
		if err != nil || !ok || step.Agent == "" {
			continue
		}

		a := c.fleet.Agents[step.Agent]
		if a.Memory.TypeOrDefault() == spec.MemoryExecution {
			add = append(add, spec.MemoryChannel(step.Agent))
		}
	}

	if len(add) == 0 {
		return f
	}

	out := *f
	out.Channels = make(map[string]flow.Channel, len(f.Channels)+len(add))

	maps.Copy(out.Channels, f.Channels)

	// Keep memory out of the execution output, so it is what it would be
	// without memory: the user's channels, or the last node's result.
	if f.Output == "" {
		out.Output = userOutput(f.Channels)
	}

	for _, ch := range add {
		out.Channels[ch] = flow.Channel{Reducer: flow.ReducerAppend}
	}

	return &out
}

// withDurableTools returns f with, for each agent task node X whose agent
// has a durable tool, a hidden map node X-tools that runs the calls X
// deferred (one job each) and routes back to X, and the hidden channel that
// carries them; f itself is not modified. Map nodes and fan-out branches
// cannot route to X-tools, so their tools stay in-process.
func (c *compiler) withDurableTools(path string, fc *flowCtx, f *flow.Flow) *flow.Flow {
	var out *flow.Flow

	for i := range f.Nodes {
		n := &f.Nodes[i]

		step, ok, err := spec.StepOf(n)
		if err != nil || !ok || step.Agent == "" || n.Type != flow.NodeTask || fc.branches[n.ID] ||
			!c.hasDurableTool(step.Agent) {
			continue
		}

		id := spec.ToolsNode(n.ID)
		if fc.ids[id] {
			c.errorf(nodePath(path, n, i), "node %q is reserved for the durable tool calls of %q", id, n.ID)

			continue
		}

		// The calls run as jobs of the hidden map node, which packtrail
		// neither bounds nor caches: a step's limit or cache would not cover them.
		if n.Concurrency != nil {
			c.errorf(nodePath(path, n, i)+".concurrency", "not supported on a step whose agent uses a durable tool")
		}

		if n.Cache != nil {
			c.errorf(nodePath(path, n, i)+".cache", "not supported on a step whose agent uses a durable tool")
		}

		if out == nil {
			out = cloneFlow(f)
		}

		ch, kind := spec.ToolsChannel(n.ID), spec.ToolKind(step.Agent)
		out.Channels[ch] = flow.Channel{Reducer: flow.ReducerReplace}

		out.Nodes[i].Dynamic = append(slices.Clip(n.Dynamic), id)
		out.Nodes = append(out.Nodes, flow.Node{
			ID: id, Type: flow.NodeMap, Kind: kind, Over: fmt.Sprintf("channels[%q].calls", ch), Next: n.ID,
			// A call gets the attempts, time and failure route it would get
			// in-process: its step's.
			Retry: n.Retry, Timeout: n.Timeout,
			// The agent's bound on calls of one answer run at once; 0 is packtrail's default.
			MaxParallel: c.fleet.Agents[step.Agent].MaxParallelTools, OnFailure: n.OnFailure,
		})
		c.kinds[kind] = Worker{Kind: kind, ToolsOf: step.Agent}
	}

	if out == nil {
		return f
	}

	return out
}

// cloneFlow copies f deep enough to add channels and nodes, keeping the
// output what it would be without the hidden channels.
func cloneFlow(f *flow.Flow) *flow.Flow {
	out := *f
	out.Channels = maps.Clone(f.Channels)
	out.Nodes = slices.Clone(f.Nodes)

	if out.Channels == nil {
		out.Channels = map[string]flow.Channel{}
	}

	if f.Output == "" {
		out.Output = userOutput(f.Channels)
	}

	// The hidden node routes into its step, so packtrail could no longer
	// infer the start: pin the one the user's flow has.
	if f.Start == "" {
		if v, err := f.Clone(); err == nil {
			out.Start = v.StartNode()
		}
	}

	return &out
}

// hasDurableTool reports whether agent uses a durable tool.
func (c *compiler) hasDurableTool(agent string) bool {
	return slices.ContainsFunc(c.fleet.Agents[agent].Tools, func(t string) bool { return c.fleet.Tools[t].Durable })
}

// userOutput is the output expression of a flow whose own channels are
// channels: those channels as an object, or the last node's result when it
// declares none.
func userOutput(channels map[string]flow.Channel) string {
	if len(channels) == 0 {
		return "results[last_node]"
	}

	fields := make([]string, 0, len(channels))
	for _, ch := range sortedKeys(channels) {
		fields = append(fields, fmt.Sprintf("%q: channels[%q]", ch, ch))
	}

	return "{" + strings.Join(fields, ", ") + "}"
}

// flowCtx holds what node checks need to know about their flow.
type flowCtx struct {
	ids      map[string]bool
	branches map[string]bool
	channels map[string]flow.Channel
}

func newFlowCtx(f *flow.Flow) *flowCtx {
	fc := &flowCtx{ids: map[string]bool{}, branches: map[string]bool{}, channels: f.Channels}

	for _, n := range f.Nodes {
		fc.ids[n.ID] = true

		if n.Type == flow.NodeFanout {
			for _, b := range n.Branches {
				fc.branches[b] = true
			}
		}
	}

	return fc
}

func nodePath(flowPath string, n *flow.Node, i int) string {
	if n.ID == "" {
		return flowPath + ".nodes." + strconv.Itoa(i)
	}

	return flowPath + ".nodes." + n.ID
}

func (c *compiler) node(flowPath string, fc *flowCtx, n *flow.Node, i int) {
	path := nodePath(flowPath, n, i)

	if (n.Type == flow.NodeSubflow || n.Type == flow.NodeMap) && n.Flow != "" {
		if !c.flowKnown(n.Flow) {
			c.errorf(path+".flow", "unknown flow %q", n.Flow)
		}
	}

	step, ok, err := spec.StepOf(n)

	switch {
	case err != nil:
		c.errorf(path+".meta", "%v", err)

		return
	case !ok:
		if spec.IsStiggyKind(n.Kind) {
			c.errorf(path+".kind", "kind %q uses a prefix reserved for stiggy steps (%s, %s); use agent or activity",
				n.Kind, spec.AgentKindPrefix, spec.ActivityKindPrefix)
		}

		return
	}

	c.stepTarget(path, n, step)
	c.stepAgentOnly(path, step)
	c.stepPrompt(path, step)
	c.stepContext(path, fc, step)
	c.stepWrites(path, fc, n, step)
	c.stepRoutes(path, fc, n, step)
}

func (c *compiler) stepTarget(path string, n *flow.Node, s spec.Step) {
	switch {
	case countTargets(s) != 1:
		c.errorf(path, "a step runs exactly one of agent, activity or remote")

		return
	case n.Kind != s.Kind() || !slices.Equal(n.Dynamic, s.DynamicTargets()):
		c.errorf(path, "kind and dynamic edges disagree with the step; build the node with spec.ApplyStep")

		return
	}

	if s.Agent != "" {
		if _, ok := c.fleet.Agents[s.Agent]; !ok {
			c.errorf(path+".agent", "unknown agent %q", s.Agent)

			return
		}

		c.kinds[n.Kind] = Worker{Kind: n.Kind, Agent: s.Agent}

		return
	}

	if s.Remote != "" {
		c.stepRemote(path, n, s)

		return
	}

	// The activity becomes part of a worker kind: check the kind, which is the
	// longer token.
	if err := packtrail.ValidateName("activity kind", n.Kind); err != nil {
		c.errorf(path+".activity", "%v", err)

		return
	}

	if !c.cat.HasActivity(s.Activity) {
		c.errorf(path+".activity", "unknown activity %q", s.Activity)

		return
	}

	c.kinds[n.Kind] = Worker{Kind: n.Kind, Activity: s.Activity}
}

func countTargets(s spec.Step) int {
	n := 0

	for _, t := range []string{s.Agent, s.Activity, s.Remote} {
		if t != "" {
			n++
		}
	}

	return n
}

// stepRemote checks a step that prompts a remote agent. A remote answers
// with text only, so the fields that need stiggy's tools are refused.
func (c *compiler) stepRemote(path string, n *flow.Node, s spec.Step) {
	if _, ok := c.fleet.Remotes[s.Remote]; !ok {
		c.errorf(path+".remote", "unknown remote %q", s.Remote)

		return
	}

	if len(s.Routes) > 0 {
		c.errorf(path+".routes", "routes need stiggy's route tools; a remote agent cannot use them")
	}

	if s.HumanInput {
		c.errorf(path+".human_input", "human_input applies to stiggy agents only")
	}

	c.kinds[n.Kind] = Worker{Kind: n.Kind, Remote: s.Remote}
}

// stepAgentOnly rejects the agent-only fields on activity steps.
func (c *compiler) stepAgentOnly(path string, s spec.Step) {
	if s.Activity == "" {
		return
	}

	for _, f := range []struct {
		name string
		set  bool
	}{
		{fieldPrompt, s.Prompt != ""},
		{"routes", len(s.Routes) > 0},
		{fieldExpectedOutput, s.ExpectedOutput != ""},
		{"context", len(s.Context) > 0},
		{"human_input", s.HumanInput},
	} {
		if f.set {
			c.errorf(path+"."+f.name, "%s applies to agent steps only", f.name)
		}
	}
}

func (c *compiler) stepContext(path string, fc *flowCtx, s spec.Step) {
	for _, id := range s.Context {
		if !fc.ids[id] {
			c.errorf(path+".context", "unknown node %q", id)
		}
	}

	if dup := firstDuplicate(s.Context); dup != "" {
		c.errorf(path+".context", "node %q listed twice", dup)
	}
}

// Step fields that are prompt templates.
const (
	fieldPrompt         = "prompt"
	fieldExpectedOutput = "expected_output"
)

func (c *compiler) stepPrompt(path string, s spec.Step) {
	for _, f := range [][2]string{{fieldPrompt, s.Prompt}, {fieldExpectedOutput, s.ExpectedOutput}} {
		if f[1] == "" {
			continue
		}

		if _, err := spec.ParsePrompt(f[0], f[1]); err != nil {
			c.errorf(path+"."+f[0], "%v", err)
		}
	}
}

func (c *compiler) stepWrites(path string, fc *flowCtx, n *flow.Node, s spec.Step) {
	for _, ch := range sortedKeys(s.Writes) {
		if _, ok := fc.channels[ch]; !ok {
			c.errorf(path+".writes", "channel %q is not declared in the flow's channels", ch)
		}

		fields, err := spec.ParseWritePath(s.Writes[ch])
		if err != nil {
			c.errorf(path+".writes", "channel %q: %v", ch, err)

			continue
		}

		if msg := unresolvable(n, s, fields); msg != "" {
			c.errorf(path+".writes", "channel %q: %s can never resolve: %s", ch, s.Writes[ch], msg)
		}
	}
}

// unresolvable says why a write path can never find its field in the step's
// output, "" when it may. At run time a missing field is retryable (the
// model may add it on the next attempt), so a path that cannot resolve would
// re-run the agent, tools included, until its retries run out. An activity's
// output is whatever its Go code returns, so it is not checked.
func unresolvable(n *flow.Node, s spec.Step, fields []string) string {
	if s.Activity != "" || len(fields) == 0 {
		return ""
	}

	if n.OutputSchema == nil {
		if len(fields) == 1 && fields[0] == spec.OutputText {
			return ""
		}

		return fmt.Sprintf(
			"without an output_schema the output is {%q: answer}; write output or output.%s, or add an output_schema",
			spec.OutputText, spec.OutputText)
	}

	b, err := json.Marshal(n.OutputSchema)
	if err != nil {
		return ""
	}

	var schema struct {
		Properties           map[string]any `json:"properties"`
		AdditionalProperties any            `json:"additionalProperties"`
	}

	if json.Unmarshal(b, &schema) != nil || schema.AdditionalProperties != false {
		return ""
	}

	if _, ok := schema.Properties[fields[0]]; ok {
		return ""
	}

	return fmt.Sprintf("the output_schema has no property %q and allows no others", fields[0])
}

func (c *compiler) stepRoutes(path string, fc *flowCtx, n *flow.Node, s spec.Step) {
	if len(s.Routes) == 0 {
		return
	}

	rpath := path + ".routes"

	// packtrail only accepts an agent-chosen next from a task that owns its
	// own control flow: a map item or a fan-out branch cannot route.
	switch {
	case n.Type == flow.NodeMap:
		c.errorf(rpath, "routes are not allowed on a map node: a map item cannot choose the next node")
	case fc.branches[n.ID]:
		c.errorf(rpath, "routes are not allowed on a fan-out branch: a branch cannot choose the next node")
	}

	if dup := firstDuplicate(s.Routes); dup != "" {
		c.errorf(rpath, "route %q listed twice", dup)
	}

	for _, r := range s.Routes {
		switch {
		case r == spec.RouteHuman && fc.ids[spec.RouteHuman]:
			c.errorf(rpath, "route %q is ambiguous: it is reserved for human handoff and also a node id",
				spec.RouteHuman)
		case r == spec.RouteHuman:
		case !fc.ids[r]:
			c.errorf(rpath, "unknown node %q", r)
		}
	}
}

// packtrailErrors turns packtrail's validation errors into path-located
// errors.
func (c *compiler) packtrailErrors(flowPath string, err error) {
	verrs := flow.ValidationErrors(err)
	if len(verrs) == 0 {
		c.errorf(flowPath, "%v", err)

		return
	}

	for _, ve := range verrs {
		path := flowPath
		if ve.Node != "" {
			path += ".nodes." + ve.Node
		}

		msg := ve.Msg
		if ve.Field != "" {
			path += "." + fieldPath(ve.Field)
			msg = ve.Field + ": " + msg
		}

		c.add(path, msg)
	}
}

// fieldPath converts packtrail's field notation ("rules[1].when") to the
// dotted paths config.Source records ("rules.1.when").
func fieldPath(field string) string {
	r := strings.NewReplacer("[", ".", "]", "")

	return r.Replace(field)
}
