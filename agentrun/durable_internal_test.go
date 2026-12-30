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
	"testing"

	"github.com/henomis/packtrail/worker"
	"github.com/henomis/phero/v2/llm"
)

func TestToolHandler(t *testing.T) {
	type in struct {
		N int `json:"n"`
	}

	double, err := llm.NewTool("double", "Doubles n.", func(_ context.Context, i *in) (map[string]int, error) {
		if i.N < 0 {
			return nil, errors.New("negative")
		}

		return map[string]int{"n": 2 * i.N}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	h := ToolHandler(Agent{Name: "a", Tools: []*llm.Tool{double}})

	run := func(c ToolCall) (*worker.Result, error) {
		item, merr := json.Marshal(c)
		if merr != nil {
			t.Fatal(merr)
		}

		return h(context.Background(), &worker.Job{Context: worker.Context{Item: item}})
	}

	res, err := run(ToolCall{CallID: "c1", Name: "double", Arguments: `{"n":21}`})
	if err != nil || res.Output != (ToolResult{CallID: "c1", Result: `{"n":42}`}) {
		t.Fatalf("ok call = %+v, %v", res, err)
	}

	// A tool's error is the call's result, for the model to read.
	res, err = run(ToolCall{CallID: "c2", Name: "double", Arguments: `{"n":-1}`})
	if err != nil || res.Output.(ToolResult).Error == "" {
		t.Fatalf("failed call = %+v, %v", res, err)
	}

	if _, err = run(ToolCall{CallID: "c3", Name: "ghost"}); !worker.IsPermanent(err) {
		t.Fatalf("unknown tool: %v, want a permanent error", err)
	}
}
