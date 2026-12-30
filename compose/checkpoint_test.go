/*
 * Copyright 2024 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package compose

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/internal/callbacks"
	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/internal/generic"
	"github.com/cloudwego/eino/internal/serialization"
	"github.com/cloudwego/eino/schema"
)

type inMemoryStore struct {
	m map[string][]byte
}

func (i *inMemoryStore) Get(_ context.Context, checkPointID string) ([]byte, bool, error) {
	v, ok := i.m[checkPointID]
	return v, ok, nil
}

func (i *inMemoryStore) Set(_ context.Context, checkPointID string, checkPoint []byte) error {
	i.m[checkPointID] = checkPoint
	return nil
}

func newInMemoryStore() *inMemoryStore {
	return &inMemoryStore{
		m: make(map[string][]byte),
	}
}

type checkpointTypedNilInput struct {
	Value string
}

type checkpointGobSerializer struct{}

func (g *checkpointGobSerializer) Marshal(v any) ([]byte, error) {
	buf := new(bytes.Buffer)
	err := gob.NewEncoder(buf).Encode(v)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (g *checkpointGobSerializer) Unmarshal(data []byte, v any) error {
	return gob.NewDecoder(bytes.NewBuffer(data)).Decode(v)
}

func TestCheckpointGobSerializerNormalizesTypedNilInput(t *testing.T) {
	store := newInMemoryStore()
	cpr := newCheckPointer(nil, nil, store, &checkpointGobSerializer{})
	cp := &checkpoint{
		Channels:       map[string]channel{},
		Inputs:         map[string]any{"node": (*checkpointTypedNilInput)(nil)},
		SkipPreHandler: map[string]bool{},
	}

	err := cpr.set(context.Background(), "cp", cp)
	assert.NoError(t, err)
	if err != nil {
		return
	}

	got, existed, err := cpr.get(context.Background(), "cp")
	assert.NoError(t, err)
	assert.True(t, existed)
	assert.Contains(t, got.Inputs, "node")
	assert.Nil(t, got.Inputs["node"])
}

func TestRunnableInvokeAcceptsNilForPointerInput(t *testing.T) {
	lambda := InvokableLambda(func(ctx context.Context, input *checkpointTypedNilInput) (string, error) {
		assert.Nil(t, input)
		return "ok", nil
	})

	out, err := lambda.executor.i(context.Background(), nil)
	assert.NoError(t, err)
	assert.Equal(t, "ok", out)
}

type testStruct struct {
	A string
}

func init() {
	schema.Register[testStruct]()
	schema.RegisterName[*checkpointTypedNilInput]("compose_checkpoint_typed_nil_input")
}

func TestSimpleCheckPoint(t *testing.T) {
	store := newInMemoryStore()

	g := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) (state *testStruct) {
		return &testStruct{A: ""}
	}))

	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	assert.NoError(t, err)
	err = g.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "2", nil
	}), WithStatePreHandler(func(ctx context.Context, in string, state *testStruct) (string, error) {
		return in + state.A, nil
	}))
	assert.NoError(t, err)
	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", "2")
	assert.NoError(t, err)
	err = g.AddEdge("2", END)
	assert.NoError(t, err)
	ctx := context.Background()
	r, err := g.Compile(ctx, WithNodeTriggerMode(AllPredecessor), WithCheckPointStore(store), WithInterruptAfterNodes([]string{"1"}), WithInterruptBeforeNodes([]string{"2"}), WithGraphName("root"))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "start", WithCheckPointID("1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, &testStruct{A: ""}, info.State)
	assert.Equal(t, []string{"2"}, info.BeforeNodes)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	assert.Empty(t, info.RerunNodesExtra)
	assert.Empty(t, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
	}))

	rCtx := ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	result, err := r.Invoke(rCtx, "start", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "start1state2", result)

	/*	_, err = r.Stream(ctx, "start", WithCheckPointID("2"))
		assert.NotNil(t, err)
		info, ok = ExtractInterruptInfo(err)
		assert.True(t, ok)
		assert.Equal(t, &testStruct{A: ""}, info.State)
		assert.Equal(t, []string{"2"}, info.BeforeNodes)
		assert.Equal(t, []string{"1"}, info.AfterNodes)
		assert.Empty(t, info.RerunNodesExtra)
		assert.Empty(t, info.SubGraphs)
		assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
			Info: &testStruct{
				A: "",
			},
			IsRootCause: true,
		}))

		rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
		streamResult, err := r.Stream(rCtx, "start", WithCheckPointID("2"))
		assert.NoError(t, err)
		result = ""
		for {
			chunk, err := streamResult.Recv()
			if err == io.EOF {
				break
			}
			assert.NoError(t, err)
			result += chunk
		}

		assert.Equal(t, "start1state2", result)*/
}

func TestCustomStructInAn2y(t *testing.T) {
	store := newInMemoryStore()
	g := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) (state *testStruct) {
		return &testStruct{A: ""}
	}))
	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output *testStruct, err error) {
		return &testStruct{A: input + "1"}, nil
	}), WithOutputKey("1"))
	assert.NoError(t, err)
	err = g.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input map[string]any) (output string, err error) {
		return input["1"].(*testStruct).A + "2", nil
	}), WithStatePreHandler(func(ctx context.Context, in map[string]any, state *testStruct) (map[string]any, error) {
		in["1"].(*testStruct).A += state.A
		return in, nil
	}))
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", "2")
	assert.NoError(t, err)
	err = g.AddEdge("2", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(store), WithInterruptAfterNodes([]string{"1"}),
		WithGraphName("root"))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "start", WithCheckPointID("1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, &testStruct{A: ""}, info.State)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	assert.Empty(t, info.RerunNodesExtra)
	assert.Empty(t, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
	}))
	rCtx := ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	result, err := r.Invoke(rCtx, "start", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "start1state2", result)

	_, err = r.Stream(ctx, "start", WithCheckPointID("2"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, &testStruct{A: ""}, info.State)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	assert.Empty(t, info.RerunNodesExtra)
	assert.Empty(t, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
	}))

	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	streamResult, err := r.Stream(rCtx, "start", WithCheckPointID("2"))
	assert.NoError(t, err)
	result = ""
	for {
		chunk, err := streamResult.Recv()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		result += chunk
	}

	assert.Equal(t, "start1state2", result)
}

func TestSubGraph(t *testing.T) {
	subG := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) (state *testStruct) {
		return &testStruct{A: ""}
	}))
	err := subG.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	assert.NoError(t, err)
	err = subG.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "2", nil
	}), WithStatePreHandler(func(ctx context.Context, in string, state *testStruct) (string, error) {
		return in + state.A, nil
	}))
	assert.NoError(t, err)

	err = subG.AddEdge(START, "1")
	assert.NoError(t, err)
	err = subG.AddEdge("1", "2")
	assert.NoError(t, err)
	err = subG.AddEdge("2", END)
	assert.NoError(t, err)

	g := NewGraph[string, string]()
	err = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	assert.NoError(t, err)
	err = g.AddGraphNode("2", subG, WithGraphCompileOptions(WithInterruptAfterNodes([]string{"1"})))
	assert.NoError(t, err)
	err = g.AddLambdaNode("3", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "3", nil
	}))
	assert.NoError(t, err)
	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", "2")
	assert.NoError(t, err)
	err = g.AddEdge("2", "3")
	assert.NoError(t, err)
	err = g.AddEdge("3", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithGraphName("root"))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "start", WithCheckPointID("1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: ""},
			AfterNodes:      []string{"1"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))

	rCtx := ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	result, err := r.Invoke(rCtx, "start", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "start11state23", result)

	_, err = r.Stream(ctx, "start", WithCheckPointID("2"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: ""},
			AfterNodes:      []string{"1"},
			RerunNodesExtra: make(map[string]any),
			SubGraphs:       map[string]*InterruptInfo{},
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))

	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	streamResult, err := r.Stream(rCtx, "start", WithCheckPointID("2"))
	assert.NoError(t, err)
	result = ""
	for {
		chunk, err := streamResult.Recv()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		result += chunk
	}

	assert.Equal(t, "start11state23", result)
}

type testGraphCallback struct {
	onStartTimes       int
	onEndTimes         int
	onStreamStartTimes int
	onStreamEndTimes   int
	onErrorTimes       int
}

func (t *testGraphCallback) OnStart(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
	if info.Component == ComponentOfGraph {
		t.onStartTimes++
	}
	return ctx
}

func (t *testGraphCallback) OnEnd(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackOutput) context.Context {
	if info.Component == ComponentOfGraph {
		t.onEndTimes++
	}
	return ctx
}

func (t *testGraphCallback) OnError(ctx context.Context, info *callbacks.RunInfo, _ error) context.Context {
	if info.Component == ComponentOfGraph {
		t.onErrorTimes++
	}
	return ctx
}

func (t *testGraphCallback) OnStartWithStreamInput(ctx context.Context, info *callbacks.RunInfo, input *schema.StreamReader[callbacks.CallbackInput]) context.Context {
	input.Close()
	if info.Component == ComponentOfGraph {
		t.onStreamStartTimes++
	}
	return ctx
}

func (t *testGraphCallback) OnEndWithStreamOutput(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
	output.Close()
	if info.Component == ComponentOfGraph {
		t.onStreamEndTimes++
	}
	return ctx
}

func TestNestedSubGraph(t *testing.T) {
	sSubG := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) (state *testStruct) {
		return &testStruct{A: ""}
	}))
	err := sSubG.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	assert.NoError(t, err)
	err = sSubG.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "2", nil
	}), WithStatePreHandler(func(ctx context.Context, in string, state *testStruct) (string, error) {
		return in + state.A, nil
	}))
	assert.NoError(t, err)

	err = sSubG.AddEdge(START, "1")
	assert.NoError(t, err)
	err = sSubG.AddEdge("1", "2")
	assert.NoError(t, err)
	err = sSubG.AddEdge("2", END)
	assert.NoError(t, err)

	subG := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) (state *testStruct) {
		return &testStruct{A: ""}
	}))
	err = subG.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	assert.NoError(t, err)
	err = subG.AddGraphNode("2", sSubG, WithGraphCompileOptions(WithInterruptAfterNodes([]string{"1"})), WithStatePreHandler(func(ctx context.Context, in string, state *testStruct) (string, error) {
		return in + state.A, nil
	}), WithOutputKey("2"))
	assert.NoError(t, err)
	err = subG.AddLambdaNode("3", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "3", nil
	}), WithOutputKey("3"))
	assert.NoError(t, err)
	err = subG.AddLambdaNode("4", InvokableLambda(func(ctx context.Context, input map[string]any) (output string, err error) {
		return input["2"].(string) + "4\n" + input["3"].(string) + "4\n" + input["state"].(string) + "4\n", nil
	}), WithStatePreHandler(func(ctx context.Context, in map[string]any, state *testStruct) (map[string]any, error) {
		in["state"] = state.A
		return in, nil
	}))
	assert.NoError(t, err)
	err = subG.AddEdge(START, "1")
	assert.NoError(t, err)
	err = subG.AddEdge("1", "2")
	assert.NoError(t, err)
	err = subG.AddEdge("1", "3")
	assert.NoError(t, err)
	err = subG.AddEdge("3", "4")
	assert.NoError(t, err)
	err = subG.AddEdge("2", "4")
	assert.NoError(t, err)
	err = subG.AddEdge("4", END)
	assert.NoError(t, err)

	g := NewGraph[string, string]()
	err = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	assert.NoError(t, err)
	err = g.AddGraphNode("2", subG, WithGraphCompileOptions(WithInterruptAfterNodes([]string{"1", "3"}), WithInterruptBeforeNodes([]string{"4"})))
	assert.NoError(t, err)
	err = g.AddLambdaNode("3", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "3", nil
	}))
	assert.NoError(t, err)
	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", "2")
	assert.NoError(t, err)
	err = g.AddEdge("2", "3")
	assert.NoError(t, err)
	err = g.AddEdge("3", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithGraphName("root"))
	assert.NoError(t, err)

	tGCB := &testGraphCallback{}
	_, err = r.Invoke(ctx, "start", WithCheckPointID("1"), WithCallbacks(tGCB))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: ""},
			AfterNodes:      []string{"1"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))

	rCtx := ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Invoke(rCtx, "start", WithCheckPointID("1"), WithCallbacks(tGCB))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			AfterNodes:      []string{"3"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs: map[string]*InterruptInfo{
				"2": {
					State:           &testStruct{A: ""},
					AfterNodes:      []string{"1"},
					RerunNodesExtra: make(map[string]interface{}),
					SubGraphs:       make(map[string]*InterruptInfo),
				},
			},
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
				{
					Type: AddressSegmentNode,
					ID:   "2",
				},
			},
			Info: &testStruct{
				A: "state",
			},
			Parent: &InterruptCtx{
				ID: "runnable:root",
				Address: Address{
					{
						Type: AddressSegmentRunnable,
						ID:   "root",
					},
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Invoke(rCtx, "start", WithCheckPointID("1"), WithCallbacks(tGCB))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			BeforeNodes:     []string{"4"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "state",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state2"})
	result, err := r.Invoke(rCtx, "start", WithCheckPointID("1"), WithCallbacks(tGCB))
	assert.NoError(t, err)
	assert.Equal(t, `start11state1state24
start1134
state24
3`, result)

	_, err = r.Stream(ctx, "start", WithCheckPointID("2"), WithCallbacks(tGCB))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: ""},
			AfterNodes:      []string{"1"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Stream(rCtx, "start", WithCheckPointID("2"), WithCallbacks(tGCB))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			AfterNodes:      []string{"3"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs: map[string]*InterruptInfo{
				"2": {
					State:           &testStruct{A: ""},
					AfterNodes:      []string{"1"},
					RerunNodesExtra: make(map[string]interface{}),
					SubGraphs:       make(map[string]*InterruptInfo),
				},
			},
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
				{
					Type: AddressSegmentNode,
					ID:   "2",
				},
			},
			Info: &testStruct{
				A: "state",
			},
			Parent: &InterruptCtx{
				Address: Address{
					{
						Type: AddressSegmentRunnable,
						ID:   "root",
					},
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Stream(rCtx, "start", WithCheckPointID("2"), WithCallbacks(tGCB))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			BeforeNodes:     []string{"4"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "state",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state2"})
	streamResult, err := r.Stream(rCtx, "start", WithCheckPointID("2"), WithCallbacks(tGCB))
	assert.NoError(t, err)
	result = ""
	for {
		chunk, err := streamResult.Recv()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		result += chunk
	}
	assert.Equal(t, `start11state1state24
start1134
state24
3`, result)

	assert.Equal(t, 10, tGCB.onStartTimes)       // 3+sSubG*1*3+subG*2*2+g*0
	assert.Equal(t, 3, tGCB.onEndTimes)          // success*3
	assert.Equal(t, 10, tGCB.onStreamStartTimes) // 3+sSubG*1*3+subG*2*2+g*0
	assert.Equal(t, 3, tGCB.onStreamEndTimes)    // success*3
	assert.Equal(t, 14, tGCB.onErrorTimes)       // 2*(sSubG*1*3+subG*2*2+g*0)

	// dag
	r, err = g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithNodeTriggerMode(AllPredecessor),
		WithGraphName("root"))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "start", WithCheckPointID("1"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: ""},
			AfterNodes:      []string{"1"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Invoke(rCtx, "start", WithCheckPointID("1"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			AfterNodes:      []string{"3"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs: map[string]*InterruptInfo{
				"2": {
					State:           &testStruct{A: ""},
					AfterNodes:      []string{"1"},
					RerunNodesExtra: make(map[string]interface{}),
					SubGraphs:       make(map[string]*InterruptInfo),
				},
			},
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		ID: "runnable:root;node:2;node:2",
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
				{
					Type: AddressSegmentNode,
					ID:   "2",
				},
			},
			Info: &testStruct{
				A: "state",
			},
			Parent: &InterruptCtx{
				Address: Address{
					{
						Type: AddressSegmentRunnable,
						ID:   "root",
					},
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Invoke(rCtx, "start", WithCheckPointID("1"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			BeforeNodes:     []string{"4"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "state",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state2"})
	result, err = r.Invoke(rCtx, "start", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, `start11state1state24
start1134
state24
3`, result)

	_, err = r.Stream(ctx, "start", WithCheckPointID("2"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: ""},
			AfterNodes:      []string{"1"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Stream(rCtx, "start", WithCheckPointID("2"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			AfterNodes:      []string{"3"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs: map[string]*InterruptInfo{
				"2": {
					State:           &testStruct{A: ""},
					AfterNodes:      []string{"1"},
					RerunNodesExtra: make(map[string]interface{}),
					SubGraphs:       make(map[string]*InterruptInfo),
				},
			},
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
				{
					Type: AddressSegmentNode,
					ID:   "2",
				},
			},
			Info: &testStruct{
				A: "state",
			},
			Parent: &InterruptCtx{
				Address: Address{
					{
						Type: AddressSegmentRunnable,
						ID:   "root",
					},
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state"})
	_, err = r.Stream(rCtx, "start", WithCheckPointID("2"))
	assert.NotNil(t, err)
	info, ok = ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, map[string]*InterruptInfo{
		"2": {
			State:           &testStruct{A: "state"},
			BeforeNodes:     []string{"4"},
			RerunNodesExtra: make(map[string]interface{}),
			SubGraphs:       make(map[string]*InterruptInfo),
		},
	}, info.SubGraphs)
	assert.True(t, info.InterruptContexts[0].EqualsWithoutID(&InterruptCtx{
		Address: Address{
			{
				Type: AddressSegmentRunnable,
				ID:   "root",
			},
			{
				Type: AddressSegmentNode,
				ID:   "2",
			},
		},
		Info: &testStruct{
			A: "state",
		},
		IsRootCause: true,
		Parent: &InterruptCtx{
			Address: Address{
				{
					Type: AddressSegmentRunnable,
					ID:   "root",
				},
			},
		},
	}))
	rCtx = ResumeWithData(ctx, info.InterruptContexts[0].ID, &testStruct{A: "state2"})
	streamResult, err = r.Stream(rCtx, "start", WithCheckPointID("2"))
	assert.NoError(t, err)
	result = ""
	for {
		chunk, err := streamResult.Recv()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		result += chunk
	}
	assert.Equal(t, `start11state1state24
start1134
state24
3`, result)
}

func TestDAGInterrupt(t *testing.T) {
	g := NewGraph[string, map[string]any]()
	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		time.Sleep(time.Millisecond * 100)
		return input, nil
	}), WithOutputKey("1"))
	assert.NoError(t, err)
	err = g.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		time.Sleep(time.Millisecond * 200)
		return input, nil
	}), WithOutputKey("2"))
	assert.NoError(t, err)
	err = g.AddPassthroughNode("3")
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge(START, "2")
	assert.NoError(t, err)
	err = g.AddEdge("1", "3")
	assert.NoError(t, err)
	err = g.AddEdge("2", "3")
	assert.NoError(t, err)
	err = g.AddEdge("3", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithInterruptAfterNodes([]string{"1", "2"}))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "input", WithCheckPointID("1"))
	info, existed := ExtractInterruptInfo(err)
	assert.True(t, existed)
	assert.Equal(t, []string{"1", "2"}, info.AfterNodes)

	result, err := r.Invoke(ctx, "", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"1": "input", "2": "input"}, result)
}

func TestRerunNodeInterrupt(t *testing.T) {
	g := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) (state *testStruct) {
		return &testStruct{}
	}))

	times := 0
	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		defer func() { times++ }()
		if times%2 == 0 {
			return "", NewInterruptAndRerunErr("test extra")
		}
		return input, nil
	}), WithStatePreHandler(func(ctx context.Context, in string, state *testStruct) (string, error) {
		return state.A, nil
	}))
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "input", WithCheckPointID("1"))
	info, existed := ExtractInterruptInfo(err)
	assert.True(t, existed)
	assert.Equal(t, []string{"1"}, info.RerunNodes)

	result, err := r.Invoke(ctx, "", WithCheckPointID("1"), WithStateModifier(func(ctx context.Context, path NodePath, state any) error {
		state.(*testStruct).A = "state"
		return nil
	}))
	assert.NoError(t, err)
	assert.Equal(t, "state", result)

	_, err = r.Stream(ctx, "input", WithCheckPointID("2"))
	info, existed = ExtractInterruptInfo(err)
	assert.True(t, existed)
	assert.Equal(t, []string{"1"}, info.RerunNodes)
	assert.Equal(t, "test extra", info.RerunNodesExtra["1"].(string))

	streamResult, err := r.Stream(ctx, "", WithCheckPointID("2"), WithStateModifier(func(ctx context.Context, path NodePath, state any) error {
		state.(*testStruct).A = "state"
		return nil
	}))
	assert.NoError(t, err)
	chunk, err := streamResult.Recv()
	assert.NoError(t, err)
	assert.Equal(t, "state", chunk)
	_, err = streamResult.Recv()
	assert.Equal(t, io.EOF, err)
}

type myInterface interface {
	A()
}

func TestInterfaceResume(t *testing.T) {
	g := NewGraph[myInterface, string]()
	times := 0
	assert.NoError(t, g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input myInterface) (output string, err error) {
		if times == 0 {
			times++
			return "", NewInterruptAndRerunErr("test extra")
		}
		return "success", nil
	})))
	assert.NoError(t, g.AddEdge(START, "1"))
	assert.NoError(t, g.AddEdge("1", END))

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, nil, WithCheckPointID("1"))
	info, existed := ExtractInterruptInfo(err)
	assert.True(t, existed)
	assert.Equal(t, []string{"1"}, info.RerunNodes)
	result, err := r.Invoke(ctx, nil, WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "success", result)
}

func TestEarlyFailCallback(t *testing.T) {
	g := NewGraph[string, string]()
	assert.NoError(t, g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input, nil
	})))
	assert.NoError(t, g.AddEdge(START, "1"))
	assert.NoError(t, g.AddEdge("1", END))

	ctx := context.Background()
	r, err := g.Compile(ctx, WithNodeTriggerMode(AllPredecessor))
	assert.NoError(t, err)
	tGCB := &testGraphCallback{}
	_, _ = r.Invoke(ctx, "", WithCallbacks(tGCB), WithRuntimeMaxSteps(1))
	assert.Equal(t, 1, tGCB.onStartTimes)
	assert.Equal(t, 1, tGCB.onErrorTimes)
	assert.Equal(t, 0, tGCB.onEndTimes)
}

func TestGraphStartInterrupt(t *testing.T) {
	subG := NewGraph[string, string]()
	_ = subG.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "sub1", nil
	}))
	_ = subG.AddEdge(START, "1")
	_ = subG.AddEdge("1", END)

	g := NewGraph[string, string]()
	_ = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	_ = g.AddGraphNode("2", subG, WithGraphCompileOptions(WithInterruptBeforeNodes([]string{"1"})))
	_ = g.AddEdge(START, "1")
	_ = g.AddEdge("1", "2")
	_ = g.AddEdge("2", END)

	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "input", WithCheckPointID("1"))
	info, existed := ExtractInterruptInfo(err)
	assert.True(t, existed)
	assert.Equal(t, []string{"1"}, info.SubGraphs["2"].BeforeNodes)
	result, err := r.Invoke(ctx, "", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "input1sub1", result)
}

func TestWithForceNewRun(t *testing.T) {
	g := NewGraph[string, string]()
	_ = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	_ = g.AddEdge(START, "1")
	_ = g.AddEdge("1", END)
	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(&failStore{t: t}))
	assert.NoError(t, err)
	result, err := r.Invoke(ctx, "input", WithCheckPointID("1"), WithForceNewRun())
	assert.NoError(t, err)
	assert.Equal(t, "input1", result)
}

type failStore struct {
	t *testing.T
}

func (f *failStore) Get(_ context.Context, _ string) ([]byte, bool, error) {
	f.t.Fatalf("cannot call store")
	return nil, false, errors.New("fail")
}

func (f *failStore) Set(_ context.Context, _ string, _ []byte) error {
	f.t.Fatalf("cannot call store")
	return errors.New("fail")
}

func TestPreHandlerInterrupt(t *testing.T) {
	type state struct{}
	assert.NoError(t, serialization.GenericRegister[state]("_eino_TestPreHandlerInterrupt_state"))
	g := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) state {
		return state{}
	}))
	times := 0
	_ = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}), WithStatePreHandler(func(ctx context.Context, in string, state state) (string, error) {
		if times == 0 {
			times++
			return "", NewInterruptAndRerunErr("")
		}
		return in, nil
	}))
	_ = g.AddEdge(START, "1")
	_ = g.AddEdge("1", END)
	ctx := context.Background()
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)
	_, err = r.Invoke(ctx, "input", WithCheckPointID("1"))
	info, existed := ExtractInterruptInfo(err)
	assert.True(t, existed)
	assert.Equal(t, []string{"1"}, info.RerunNodes)
	result, err := r.Invoke(ctx, "", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "1", result)
}

func TestSubGraphPreHandlerInterrupt(t *testing.T) {
	ctx := context.Background()
	var preInputs, childInputs []string
	child := NewWorkflow[string, string]()
	child.AddLambdaNode("echo", InvokableLambda(func(_ context.Context, in string) (string, error) {
		childInputs = append(childInputs, in)
		return in, nil
	})).AddInput(START)
	child.End().AddInput("echo")

	parent := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	parent.AddGraphNode("child", child, WithStatePreHandler(func(ctx context.Context, in string, _ int) (string, error) {
		preInputs = append(preInputs, in)
		if resumed, _, _ := GetResumeContext[string](ctx); resumed {
			_, _, saved := GetInterruptState[string](ctx)
			return "approved:" + saved, nil
		}
		return "", StatefulInterrupt(ctx, "approve", in)
	})).AddInput(START)
	parent.End().AddInput("child")

	r, err := parent.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)
	externalCtx, _ := WithGraphInterrupt(ctx)
	for _, tc := range []struct {
		name        string
		ctx         context.Context
		resumeInput string
	}{
		{"internal", ctx, ""},
		{"with graph interrupt", externalCtx, "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preInputs, childInputs = nil, nil
			cp := WithCheckPointID(tc.name)
			_, err := r.Invoke(tc.ctx, "hello", cp)
			info, ok := ExtractInterruptInfo(err)
			require.True(t, ok, "expected approval interrupt, got %v", err)
			require.Empty(t, childInputs)
			require.Empty(t, info.SubGraphs)
			require.Equal(t, []string{"child"}, info.RerunNodes)
			require.Len(t, info.InterruptContexts, 1)
			require.Equal(t, "approve", info.InterruptContexts[0].Info)

			out, err := r.Invoke(Resume(ctx, info.InterruptContexts[0].ID), "", cp)
			require.NoError(t, err)
			require.Equal(t, "approved:hello", out)
			require.Equal(t, []string{"hello", tc.resumeInput}, preInputs)
			require.Equal(t, []string{"approved:hello"}, childInputs)
		})
	}
}

func TestNestedSubGraphPreHandlerInterrupt(t *testing.T) {
	ctx := AppendAddressSegment(context.Background(), AddressSegmentNode, "owner")
	leaf := NewWorkflow[string, string]()
	leaf.AddPassthroughNode("echo").AddInput(START)
	leaf.End().AddInput("echo")

	middle := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	middle.AddGraphNode("nested", leaf, WithStatePreHandler(func(ctx context.Context, _ string, _ int) (string, error) {
		if resumed, _, answer := GetResumeContext[string](ctx); resumed {
			return answer, nil
		}
		return "", Interrupt(ctx, "approve")
	})).AddInput(START)
	middle.End().AddInput("nested")

	var outerInputs []string
	parent := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	parent.AddGraphNode("nested", middle, WithStatePreHandler(func(_ context.Context, in string, _ int) (string, error) {
		outerInputs = append(outerInputs, in)
		return in, nil
	})).AddInput(START)
	parent.End().AddInput("nested")

	r, err := parent.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithSerializer(&checkpointGobSerializer{}))
	require.NoError(t, err)
	cp := WithCheckPointID("nested")
	_, err = r.Stream(ctx, "hello", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected approval interrupt, got %v", err)
	require.Len(t, info.InterruptContexts, 1)
	require.Contains(t, info.SubGraphs, "nested")
	require.Equal(t, []string{"nested"}, info.SubGraphs["nested"].RerunNodes)

	// A same-named node under a different parent cannot use this interrupt.
	id := info.InterruptContexts[0].ID
	other := AppendAddressSegment(context.Background(), AddressSegmentNode, "other")
	_, err = r.Stream(ResumeWithData(other, id, "approved"), "", cp)
	require.ErrorContains(t, err, `invalid checkpoint: subgraph node "nested"`)

	stream, err := r.Stream(ResumeWithData(ctx, id, "approved"), "", cp)
	require.NoError(t, err)
	defer stream.Close()
	out, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "approved", out)
	require.Equal(t, []string{"hello"}, outerInputs)
}

func TestSubGraphPreHandlerRejectsEarlierIteration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fanOut     bool
		descendant bool
		persist    bool
		wantErr    string
	}{
		{name: "forwarded error", wantErr: "without a nested checkpoint or persisted input"},
		{name: "two interruptions at the same address", fanOut: true, wantErr: "has conflicting interrupts at"},
		{name: "conflict with persisted input", fanOut: true, persist: true, wantErr: "has conflicting interrupts in stream"},
		{name: "interruption below the same address", fanOut: true, descendant: true, wantErr: "has conflicting interrupts at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.persist {
				ctx, _ = WithGraphInterrupt(ctx)
			}
			child := NewWorkflow[string, string]()
			child.AddPassthroughNode("echo").AddInput(START)
			child.End().AddInput("echo")

			middle := NewGraph[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
			require.NoError(t, middle.AddGraphNode("child", child,
				WithStreamStatePreHandler(func(ctx context.Context, in *schema.StreamReader[string], _ int) (*schema.StreamReader[string], error) {
					defer in.Close()
					value, err := in.Recv()
					if err != nil {
						return nil, err
					}
					if value == "again" && tc.fanOut {
						return nil, StatefulInterrupt(ctx, "before", value)
					}
					if _, err = in.Recv(); err != io.EOF {
						return nil, err
					}
					return schema.StreamReaderFromArray([]string{value}), nil
				}),
				WithStreamStatePostHandler(func(ctx context.Context, in *schema.StreamReader[string], _ int) (*schema.StreamReader[string], error) {
					defer in.Close()
					if tc.descendant {
						ctx = AppendAddressSegment(ctx, AddressSegmentTool, "tool")
					}
					reader, writer := schema.Pipe[string](2)
					writer.Send("again", nil)
					writer.Send("", StatefulInterrupt(ctx, "after", "done"))
					writer.Close()
					return reader, nil
				})))
			require.NoError(t, middle.AddEdge(START, "child"))
			require.NoError(t, middle.AddEdge("child", END))

			// The next pre-handler or a parallel observer reads the previous
			// iteration's late interrupt. Only the parent sees both branches.
			parent := NewGraph[string, string]()
			require.NoError(t, parent.AddGraphNode("loop", middle))
			require.NoError(t, parent.AddLambdaNode("observer", CollectableLambda(func(_ context.Context, in *schema.StreamReader[string]) (string, error) {
				defer in.Close()
				if _, err := in.Recv(); err != nil {
					return "", err
				}
				return in.Recv()
			})))
			require.NoError(t, parent.AddEdge(START, "loop"))
			require.NoError(t, parent.AddBranch("loop", NewStreamGraphMultiBranch(func(_ context.Context, in *schema.StreamReader[string]) (map[string]bool, error) {
				defer in.Close()
				if _, err := in.Recv(); err != nil {
					return nil, err
				}
				return map[string]bool{"loop": true, "observer": tc.fanOut}, nil
			}, map[string]bool{"loop": true, "observer": true})))
			require.NoError(t, parent.AddEdge("observer", END))

			store := newInMemoryStore()
			r, err := parent.Compile(ctx, WithCheckPointStore(store))
			require.NoError(t, err)
			_, err = r.Stream(ctx, "start", WithCheckPointID("loop"))
			require.ErrorContains(t, err, `invalid checkpoint: subgraph node "child"`)
			require.ErrorContains(t, err, tc.wantErr)
			require.Empty(t, store.m)
		})
	}
}

func TestSubGraphPreHandlerRejectsLateCompositeInterrupt(t *testing.T) {
	ctx := context.Background()
	child := AppendAddressSegment(ctx, AddressSegmentNode, "child")
	var current *core.InterruptSignal
	require.ErrorAs(t, Interrupt(child, "before"), &current)
	addrs, states := core.SignalToPersistenceMaps(current)
	cp := &checkpoint{
		PreHandlerInterrupts: map[string]string{"child": current.ID},
		InterruptID2Addr:     addrs,
		InterruptID2State:    states,
	}

	// The outer signal has a different address. Only its child conflicts.
	late := CompositeInterrupt(ctx, "wrapper", nil, Interrupt(child, "after"))
	var signal *core.InterruptSignal
	require.ErrorAs(t, late, &signal)
	for _, err := range []error{late, &subGraphInterruptError{signal: signal}} {
		require.ErrorContains(t, cp.streamConversionError(err), "has conflicting interrupts in stream")
	}
	other := AppendAddressSegment(ctx, AddressSegmentNode, "sibling")
	unrelated := CompositeInterrupt(ctx, "wrapper", nil, Interrupt(other, "elsewhere"))
	require.ErrorIs(t, cp.streamConversionError(unrelated), unrelated)
}

func TestSubGraphPostHandlerCannotRestartChild(t *testing.T) {
	ctx := context.Background()
	child := NewWorkflow[string, string]()
	child.AddPassthroughNode("echo").AddInput(START)
	child.End().AddInput("echo")

	parent := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	parent.AddGraphNode("child", child, WithStatePreHandler(func(_ context.Context, in string, _ int) (string, error) {
		return in, nil
	}), WithStatePostHandler(func(ctx context.Context, out string, _ int) (string, error) {
		return "", StatefulInterrupt(ctx, "after child", out)
	})).AddInput(START)
	parent.End().AddInput("child")

	r, err := parent.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)
	_, err = r.Invoke(ctx, "hello", WithCheckPointID("request"))
	require.ErrorContains(t, err, `invalid checkpoint: subgraph node "child"`)
}

func TestCancelInterrupt(t *testing.T) {
	g := NewGraph[string, string]()
	_ = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		time.Sleep(3 * time.Second)
		return input + "1", nil
	}))
	_ = g.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "2", nil
	}))
	_ = g.AddEdge(START, "1")
	_ = g.AddEdge("1", "2")
	_ = g.AddEdge("2", END)
	ctx := context.Background()

	// pregel
	r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)
	// interrupt after nodes
	canceledCtx, cancel := WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(time.Hour))
	}()
	_, err = r.Invoke(canceledCtx, "input", WithCheckPointID("1"))
	assert.Error(t, err)
	info, success := ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	result, err := r.Invoke(ctx, "input", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "input12", result)
	// infinite timeout
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	_, err = r.Invoke(canceledCtx, "input", WithCheckPointID("2"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	result, err = r.Invoke(ctx, "input", WithCheckPointID("2"))
	assert.NoError(t, err)
	assert.Equal(t, "input12", result)

	// interrupt rerun nodes - with auto-enabled PersistRerunInput, input is preserved
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()
	_, err = r.Invoke(canceledCtx, "input", WithCheckPointID("3"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, []string{"1"}, info.RerunNodes)
	result, err = r.Invoke(ctx, "input", WithCheckPointID("3"))
	assert.NoError(t, err)
	assert.Equal(t, "input12", result)

	// dag
	g = NewGraph[string, string]()
	_ = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		time.Sleep(3 * time.Second)
		return input + "1", nil
	}))
	_ = g.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "2", nil
	}))
	_ = g.AddEdge(START, "1")
	_ = g.AddEdge("1", "2")
	_ = g.AddEdge("2", END)
	r, err = g.Compile(ctx, WithNodeTriggerMode(AllPredecessor), WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)
	// interrupt after nodes
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(time.Hour))
	}()
	_, err = r.Invoke(canceledCtx, "input", WithCheckPointID("1"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	result, err = r.Invoke(ctx, "input", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, "input12", result)
	// infinite timeout
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	_, err = r.Invoke(canceledCtx, "input", WithCheckPointID("2"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, []string{"1"}, info.AfterNodes)
	result, err = r.Invoke(ctx, "input", WithCheckPointID("2"))
	assert.NoError(t, err)
	assert.Equal(t, "input12", result)

	// interrupt rerun nodes - with auto-enabled PersistRerunInput, input is preserved
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()
	_, err = r.Invoke(canceledCtx, "input", WithCheckPointID("3"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, []string{"1"}, info.RerunNodes)
	result, err = r.Invoke(ctx, "input", WithCheckPointID("3"))
	assert.NoError(t, err)
	assert.Equal(t, "input12", result)

	// dag multi canceled nodes
	gg := NewGraph[string, map[string]any]()
	_ = gg.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "1", nil
	}))
	_ = gg.AddLambdaNode("2", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		time.Sleep(3 * time.Second)
		return input + "2", nil
	}), WithOutputKey("2"))
	_ = gg.AddLambdaNode("3", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		time.Sleep(3 * time.Second)
		return input + "3", nil
	}), WithOutputKey("3"))
	_ = gg.AddLambdaNode("4", InvokableLambda(func(ctx context.Context, input map[string]any) (output map[string]any, err error) {
		return input, nil
	}))
	_ = gg.AddEdge(START, "1")
	_ = gg.AddEdge("1", "2")
	_ = gg.AddEdge("1", "3")
	_ = gg.AddEdge("2", "4")
	_ = gg.AddEdge("3", "4")
	_ = gg.AddEdge("4", END)
	ctx = context.Background()
	rr, err := gg.Compile(ctx, WithNodeTriggerMode(AllPredecessor), WithCheckPointStore(newInMemoryStore()))
	assert.NoError(t, err)
	// interrupt after nodes
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(time.Hour))
	}()
	_, err = rr.Invoke(canceledCtx, "input", WithCheckPointID("1"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, 2, len(info.AfterNodes))
	result2, err := rr.Invoke(ctx, "input", WithCheckPointID("1"))
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{
		"2": "input12",
		"3": "input13",
	}, result2)

	// interrupt rerun nodes - with auto-enabled PersistRerunInput, input is preserved
	canceledCtx, cancel = WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()
	_, err = rr.Invoke(canceledCtx, "input", WithCheckPointID("2"))
	assert.Error(t, err)
	info, success = ExtractInterruptInfo(err)
	assert.True(t, success)
	assert.Equal(t, 2, len(info.RerunNodes))
	result2, err = rr.Invoke(ctx, "input", WithCheckPointID("2"))
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{
		"2": "input12",
		"3": "input13",
	}, result2)
}

func TestPersistRerunInputNonStream(t *testing.T) {
	store := newInMemoryStore()

	var mu sync.Mutex
	var receivedInput string
	var callCount int

	g := NewGraph[string, string]()

	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		mu.Lock()
		callCount++
		currentCount := callCount
		receivedInput = input
		mu.Unlock()

		if currentCount == 1 {
			time.Sleep(2 * time.Second)
		}
		return input + "_processed", nil
	}))
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(store),
	)
	assert.NoError(t, err)

	canceledCtx, cancel := WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()

	_, err = r.Invoke(canceledCtx, "test_input", WithCheckPointID("cp1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, []string{"1"}, info.RerunNodes)

	mu.Lock()
	assert.Equal(t, "test_input", receivedInput)
	mu.Unlock()

	result, err := r.Invoke(ctx, "", WithCheckPointID("cp1"))
	assert.NoError(t, err)
	assert.Equal(t, "test_input_processed", result)

	mu.Lock()
	assert.Equal(t, "test_input", receivedInput)
	assert.Equal(t, 2, callCount)
	mu.Unlock()
}

func TestPersistRerunInputStream(t *testing.T) {
	store := newInMemoryStore()

	var mu sync.Mutex
	var receivedInput string
	var callCount int

	g := NewGraph[string, string]()

	err := g.AddLambdaNode("1", TransformableLambda(func(ctx context.Context, input *schema.StreamReader[string]) (output *schema.StreamReader[string], err error) {
		mu.Lock()
		callCount++
		currentCount := callCount
		mu.Unlock()

		var sb string
		for {
			chunk, err := input.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			sb += chunk
		}

		mu.Lock()
		receivedInput = sb
		mu.Unlock()

		if currentCount == 1 {
			time.Sleep(2 * time.Second)
		}

		return schema.StreamReaderFromArray([]string{sb + "_processed"}), nil
	}))
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(store),
	)
	assert.NoError(t, err)

	inputStream := schema.StreamReaderFromArray([]string{"chunk1", "chunk2", "chunk3"})

	canceledCtx, cancel := WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()

	_, err = r.Transform(canceledCtx, inputStream, WithCheckPointID("cp1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, []string{"1"}, info.RerunNodes)

	mu.Lock()
	assert.Equal(t, "chunk1chunk2chunk3", receivedInput)
	mu.Unlock()

	emptyInputStream := schema.StreamReaderFromArray([]string{})

	resultStream, err := r.Transform(ctx, emptyInputStream, WithCheckPointID("cp1"))
	assert.NoError(t, err)

	var result string
	for {
		chunk, err := resultStream.Recv()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		result += chunk
	}

	assert.Equal(t, "chunk1chunk2chunk3_processed", result)

	mu.Lock()
	assert.Equal(t, "chunk1chunk2chunk3", receivedInput)
	assert.Equal(t, 2, callCount)
	mu.Unlock()
}

type testPersistRerunInputState struct {
	Prefix string
}

func TestPersistRerunInputWithPreHandler(t *testing.T) {
	store := newInMemoryStore()

	var mu sync.Mutex
	var receivedInput string
	var callCount int

	schema.Register[testPersistRerunInputState]()

	g := NewGraph[string, string](WithGenLocalState(func(ctx context.Context) *testPersistRerunInputState {
		return &testPersistRerunInputState{Prefix: "prefix_"}
	}))

	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		mu.Lock()
		callCount++
		currentCount := callCount
		receivedInput = input
		mu.Unlock()

		if currentCount == 1 {
			time.Sleep(2 * time.Second)
		}
		return input + "_processed", nil
	}), WithStatePreHandler(func(ctx context.Context, in string, s *testPersistRerunInputState) (string, error) {
		return s.Prefix + in, nil
	}))
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(store),
	)
	assert.NoError(t, err)

	canceledCtx, cancel := WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()

	_, err = r.Invoke(canceledCtx, "test_input", WithCheckPointID("cp1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	if ok {
		assert.Equal(t, []string{"1"}, info.RerunNodes)
	}

	mu.Lock()
	assert.Equal(t, "prefix_test_input", receivedInput)
	mu.Unlock()

	result, err := r.Invoke(ctx, "", WithCheckPointID("cp1"))
	assert.NoError(t, err)
	assert.Equal(t, "prefix_test_input_processed", result)

	mu.Lock()
	assert.Equal(t, "prefix_test_input", receivedInput)
	assert.Equal(t, 2, callCount)
	mu.Unlock()
}

func TestPersistRerunInputBackwardCompatibility(t *testing.T) {
	store := newInMemoryStore()

	var receivedInput string
	var callCount int

	g := NewGraph[string, string]()

	err := g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		callCount++
		receivedInput = input
		if len(input) > 0 {
			return "", StatefulInterrupt(ctx, "interrupt", input)
		}

		_, _, restoredInput := GetInterruptState[string](ctx)
		return restoredInput + "_processed", nil
	}))
	assert.NoError(t, err)

	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(store),
	)
	assert.NoError(t, err)

	_, err = r.Invoke(ctx, "test_input", WithCheckPointID("cp1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok)
	assert.Equal(t, []string{"1"}, info.RerunNodes)

	assert.Equal(t, "test_input", receivedInput)

	result, err := r.Invoke(ctx, "", WithCheckPointID("cp1"))
	assert.NoError(t, err)
	assert.Equal(t, "test_input_processed", result)
	assert.Equal(t, "", receivedInput)
	assert.Equal(t, 2, callCount)
}

func TestPersistRerunInputSubGraph(t *testing.T) {
	store := newInMemoryStore()

	var mu sync.Mutex
	var receivedInput string
	var callCount int

	subG := NewGraph[string, string]()
	err := subG.AddLambdaNode("sub1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		mu.Lock()
		callCount++
		currentCount := callCount
		receivedInput = input
		mu.Unlock()

		if currentCount == 1 {
			time.Sleep(2 * time.Second)
		}
		return input + "_sub_processed", nil
	}))
	assert.NoError(t, err)
	err = subG.AddEdge(START, "sub1")
	assert.NoError(t, err)
	err = subG.AddEdge("sub1", END)
	assert.NoError(t, err)

	g := NewGraph[string, string]()
	err = g.AddLambdaNode("1", InvokableLambda(func(ctx context.Context, input string) (output string, err error) {
		return input + "_main", nil
	}))
	assert.NoError(t, err)
	err = g.AddGraphNode("2", subG)
	assert.NoError(t, err)
	err = g.AddEdge(START, "1")
	assert.NoError(t, err)
	err = g.AddEdge("1", "2")
	assert.NoError(t, err)
	err = g.AddEdge("2", END)
	assert.NoError(t, err)

	ctx := context.Background()
	r, err := g.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(store),
	)
	assert.NoError(t, err)

	canceledCtx, cancel := WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()

	_, err = r.Invoke(canceledCtx, "test", WithCheckPointID("cp1"))
	assert.NotNil(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok, "Expected interrupt error, got: %v", err)
	if len(info.SubGraphs) > 0 {
		assert.Contains(t, info.SubGraphs, "2")
		subInfo := info.SubGraphs["2"]
		assert.Equal(t, []string{"sub1"}, subInfo.RerunNodes)
	} else {
		assert.Equal(t, []string{"2"}, info.RerunNodes)
	}

	mu.Lock()
	assert.Equal(t, "test_main", receivedInput)
	mu.Unlock()

	result, err := r.Invoke(ctx, "", WithCheckPointID("cp1"))
	assert.NoError(t, err)
	assert.Equal(t, "test_main_sub_processed", result)

	mu.Lock()
	assert.Equal(t, "test_main", receivedInput)
	assert.Equal(t, 2, callCount)
	mu.Unlock()
}

func TestStreamingSubGraphReinterruptPreservesNestedCheckpoint(t *testing.T) {
	ctx := context.Background()
	store := newInMemoryStore()
	var sideEffectCount int32

	interruptingNode := StreamableLambda(func(ctx context.Context, input string) (*schema.StreamReader[string], error) {
		wasInterrupted, hasState, state := GetInterruptState[string](ctx)
		if !wasInterrupted {
			return nil, StatefulInterrupt(ctx, "first approval", "awaiting_first_approval")
		}
		if !hasState {
			return nil, errors.New("missing interrupt state")
		}

		switch state {
		case "awaiting_first_approval":
			r, w := schema.Pipe[string](1)
			go func() {
				defer w.Close()
				w.Send("", StatefulInterrupt(ctx, "second approval", "awaiting_second_approval"))
			}()
			return r, nil
		case "awaiting_second_approval":
			atomic.AddInt32(&sideEffectCount, 1)
			return schema.StreamReaderFromArray([]string{"done"}), nil
		default:
			return nil, fmt.Errorf("unexpected interrupt state %q", state)
		}
	})

	inner := NewGraph[string, string]()
	require.NoError(t, inner.AddLambdaNode("ToolNode", interruptingNode))
	require.NoError(t, inner.AddLambdaNode("ConsumeToolOutput", CollectableLambda(
		func(_ context.Context, input *schema.StreamReader[string]) (string, error) {
			return concatStreamReader(input)
		},
	)))
	require.NoError(t, inner.AddEdge(START, "ToolNode"))
	require.NoError(t, inner.AddEdge("ToolNode", "ConsumeToolOutput"))
	require.NoError(t, inner.AddEdge("ConsumeToolOutput", END))

	outer := NewGraph[string, string]()
	require.NoError(t, outer.AddGraphNode("node_1", inner))
	require.NoError(t, outer.AddEdge(START, "node_1"))
	require.NoError(t, outer.AddEdge("node_1", END))

	runnable, err := outer.Compile(ctx, WithCheckPointStore(store))
	require.NoError(t, err)

	_, err = runnable.Stream(ctx, "input", WithCheckPointID("stream-reinterrupt"))
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok)
	require.Contains(t, info.SubGraphs, "node_1")
	firstID := info.InterruptContexts[0].ID

	resumeCtx := ResumeWithData(ctx, firstID, "approved_1")
	_, err = runnable.Stream(resumeCtx, "", WithCheckPointID("stream-reinterrupt"))
	info, ok = ExtractInterruptInfo(err)
	require.True(t, ok)
	require.Contains(t, info.SubGraphs, "node_1")
	assert.NotContains(t, info.RerunNodes, "node_1")
	assert.Contains(t, info.SubGraphs["node_1"].RerunNodes, "ToolNode")
	secondID := info.InterruptContexts[0].ID

	resumeCtx = ResumeWithData(ctx, secondID, "approved_2")
	output, err := runnable.Stream(resumeCtx, "", WithCheckPointID("stream-reinterrupt"))
	require.NoError(t, err)
	result, err := concatStreamReader(output)
	require.NoError(t, err)
	assert.Equal(t, "done", result)
	assert.Equal(t, int32(1), atomic.LoadInt32(&sideEffectCount))
}

func TestCheckpointConvertsPendingStartStream(t *testing.T) {
	ctx := context.Background()
	graph := NewGraph[map[string]any, map[string]any]()
	require.NoError(t, graph.AddLambdaNode("interrupt", InvokableLambda(
		func(ctx context.Context, _ map[string]any) (map[string]any, error) {
			interrupted, _, _ := GetInterruptState[string](ctx)
			if interrupted {
				return map[string]any{"right": "done"}, nil
			}
			return nil, StatefulInterrupt(ctx, "pause", "state")
		},
	)))
	require.NoError(t, graph.AddLambdaNode("join", InvokableLambda(
		func(_ context.Context, input map[string]any) (map[string]any, error) {
			return input, nil
		},
	)))
	require.NoError(t, graph.AddEdge(START, "interrupt"))
	require.NoError(t, graph.AddEdge(START, "join"))
	require.NoError(t, graph.AddEdge("interrupt", "join"))
	require.NoError(t, graph.AddEdge("join", END))

	runnable, err := graph.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(newInMemoryStore()),
	)
	require.NoError(t, err)

	require.NotPanics(t, func() {
		_, err = runnable.Stream(ctx, map[string]any{"left": "input"}, WithCheckPointID("pending-start"))
	})
	_, ok := ExtractInterruptInfo(err)
	require.True(t, ok)

	output, err := runnable.Stream(ctx, nil, WithCheckPointID("pending-start"))
	require.NoError(t, err)
	result, err := concatStreamReader(output)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"left":  "input",
		"right": "done",
	}, result)
}

func TestCheckpointConversionValidation(t *testing.T) {
	t.Run("non-stream conversion is a no-op", func(t *testing.T) {
		require.NoError(t, convert(nil, nil, false, nil))
		require.NoError(t, restore(nil, nil, false))
	})

	t.Run("unregistered node", func(t *testing.T) {
		values := map[string]any{"node": "input"}
		require.ErrorContains(t, convert(values, nil, true, nil), "node[node] have not been registered")
		require.ErrorContains(t, restore(values, nil, true), "node[node] have not been registered")
	})

	t.Run("missing converter", func(t *testing.T) {
		values := map[string]any{
			"node": packStreamReader(schema.StreamReaderFromArray([]string{"input"})),
		}
		pairs := map[string]streamConvertPair{"node": {}}
		require.ErrorContains(t, convert(values, pairs, true, nil), "node[node] has no stream converter")
		require.ErrorContains(t, restore(map[string]any{"node": "input"}, pairs, true), "node[node] has no stream converter")
	})

	t.Run("invalid value", func(t *testing.T) {
		pairs := map[string]streamConvertPair{"node": defaultStreamConvertPair[string]()}
		require.ErrorContains(t, convert(map[string]any{"node": "input"}, pairs, true, nil), "value of [node] isn't stream")
		require.ErrorContains(t, restore(map[string]any{"node": 1}, pairs, true), "cannot convert value[int]")
	})
}

func TestCheckpointStreamConversionIgnoresOnlyRecordedInterrupt(t *testing.T) {
	ctx := context.Background()
	recordedErr := StatefulInterrupt(ctx, "recorded", "state")
	recordedSignal := &core.InterruptSignal{}
	require.ErrorAs(t, recordedErr, &recordedSignal)
	id2Addr, id2State := core.SignalToPersistenceMaps(recordedSignal)

	newCheckpoint := func(streamErr error) (*checkpoint, *checkPointer) {
		r, w := schema.Pipe[string](2)
		w.Send("partial", nil)
		w.Send("", streamErr)
		w.Close()
		return &checkpoint{
				Inputs:            map[string]any{"node": packStreamReader(r)},
				InterruptID2Addr:  id2Addr,
				InterruptID2State: id2State,
			}, newCheckPointer(map[string]streamConvertPair{
				"node": defaultStreamConvertPair[string](),
			}, nil, nil, nil)
	}

	cp, pointer := newCheckpoint(recordedErr)
	require.NoError(t, pointer.convertCheckPoint(cp, true, recordedSignal))
	assert.Equal(t, "partial", cp.Inputs["node"])

	cp, pointer = newCheckpoint(&subGraphInterruptError{signal: recordedSignal})
	require.NoError(t, pointer.convertCheckPoint(cp, true, recordedSignal))
	assert.Equal(t, "partial", cp.Inputs["node"])

	cp, pointer = newCheckpoint(core.ErrStreamCanceled)
	err := pointer.convertCheckPoint(cp, true, recordedSignal)
	require.ErrorContains(t, err, core.ErrStreamCanceled.Error())

	cp, pointer = newCheckpoint(errors.New("ordinary stream failure"))
	err = pointer.convertCheckPoint(cp, true, recordedSignal)
	require.ErrorContains(t, err, "ordinary stream failure")
}

func TestAttack_CheckpointStreamConversionRejectsUnrecordedInterrupt(t *testing.T) {
	ctx := context.Background()
	recordedErr := StatefulInterrupt(ctx, "recorded", "recorded-state")
	recordedSignal := &core.InterruptSignal{}
	require.ErrorAs(t, recordedErr, &recordedSignal)
	id2Addr, id2State := core.SignalToPersistenceMaps(recordedSignal)

	unrecordedErr := StatefulInterrupt(ctx, "unrecorded", "unrecorded-state")
	r, w := schema.Pipe[string](1)
	w.Send("", unrecordedErr)
	w.Close()
	cp := &checkpoint{
		Inputs:            map[string]any{"node": packStreamReader(r)},
		InterruptID2Addr:  id2Addr,
		InterruptID2State: id2State,
	}
	pointer := newCheckPointer(map[string]streamConvertPair{
		"node": defaultStreamConvertPair[string](),
	}, nil, nil, nil)

	err := pointer.convertCheckPoint(cp, true, recordedSignal)
	require.Error(t, err)
	_, isInterrupt := IsInterruptRerunError(err)
	assert.True(t, isInterrupt)
}

func TestAttack_CheckpointStreamConversionRejectsUnrecordedStreamCancellation(t *testing.T) {
	r, w := schema.Pipe[string](1)
	w.Send("", core.ErrStreamCanceled)
	w.Close()
	cp := &checkpoint{
		Inputs: map[string]any{"node": packStreamReader(r)},
	}
	pointer := newCheckPointer(map[string]streamConvertPair{
		"node": defaultStreamConvertPair[string](),
	}, nil, nil, nil)

	err := pointer.convertCheckPoint(cp, true, nil)
	require.ErrorContains(t, err, core.ErrStreamCanceled.Error())
}

func TestCheckpointToolStreamCancellationRerunsProducerOnce(t *testing.T) {
	input := &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			ID: "call-stream",
			Function: schema.FunctionCall{
				Name:      "wait",
				Arguments: `{"input":"work"}`,
			},
		}},
	}
	state := &toolsInterruptAndRerunState{
		Input:         input,
		ExecutedTools: map[string]string{"call-stable": "stable tool"},
		RerunTools:    []string{"call-stream"},
	}
	toolSignal := &core.InterruptSignal{
		ID:      "tool-stream",
		Address: Address{{Type: AddressSegmentNode, ID: "tools"}},
		InterruptInfo: core.InterruptInfo{
			IsRootCause: true,
		},
		InterruptState: core.InterruptState{State: state},
	}
	rootSignal := &core.InterruptSignal{ID: "root"}
	id2Addr, id2State := core.SignalToPersistenceMaps(rootSignal)

	inputs := make(map[string]any)
	inputPairs := make(map[string]streamConvertPair)
	for _, consumer := range []string{"consumer-a", "consumer-b"} {
		reader, writer := schema.Pipe[string](2)
		writer.Send("partial", nil)
		writer.Send("", &toolStreamCheckpointError{
			nodeKey: "tools",
			input:   input,
			signal:  toolSignal,
		})
		writer.Close()
		inputs[consumer] = packStreamReader(reader)
		inputPairs[consumer] = defaultStreamConvertPair[string]()
	}
	cp := &checkpoint{
		Inputs:            inputs,
		RerunNodes:        []string{"consumer-a", "consumer-b"},
		InterruptID2Addr:  id2Addr,
		InterruptID2State: id2State,
	}
	pointer := newCheckPointer(inputPairs, nil, nil, nil)

	require.NoError(t, pointer.convertCheckPoint(cp, true, rootSignal))
	assert.Equal(t, []string{"tools"}, cp.RerunNodes)
	assert.Equal(t, map[string]any{"tools": input}, cp.Inputs)
	require.Len(t, rootSignal.Subs, 1)
	assert.Same(t, toolSignal, rootSignal.Subs[0])
	assert.Equal(t, toolSignal.Address, cp.InterruptID2Addr[toolSignal.ID])
	assert.Equal(t, state, cp.InterruptID2State[toolSignal.ID].State)
}

func TestAttack_InterruptOriginUsesCurrentGraphBoundary(t *testing.T) {
	ctx := AppendAddressSegment(context.Background(), AddressSegmentRunnable, "root")
	taskCtx := AppendAddressSegment(ctx, AddressSegmentNode, "node_1")
	r := &runner{chanSubscribeTo: map[string]*chanCall{
		"node_1":   {},
		"ToolNode": {},
	}}
	completedTask := &task{ctx: taskCtx, nodeKey: "node_1"}

	t.Run("selects node at current graph boundary", func(t *testing.T) {
		interruptAddress := Address{
			{Type: AddressSegmentRunnable, ID: "root"},
			{Type: AddressSegmentNode, ID: "node_1"},
			{Type: AddressSegmentNode, ID: "ToolNode"},
			{Type: AddressSegmentTool, ID: "permission"},
		}
		assert.Equal(t, "node_1", r.interruptOriginNodeKey(completedTask, interruptAddress))
	})

	t.Run("falls back when address belongs to another graph", func(t *testing.T) {
		interruptAddress := Address{
			{Type: AddressSegmentRunnable, ID: "other"},
			{Type: AddressSegmentNode, ID: "ToolNode"},
		}
		assert.Equal(t, "node_1", r.interruptOriginNodeKey(completedTask, interruptAddress))
	})

	t.Run("falls back when task has no execution address", func(t *testing.T) {
		assert.Equal(t, "node_1", r.interruptOriginNodeKey(&task{
			ctx:     context.Background(),
			nodeKey: "node_1",
		}, nil))
	})

	t.Run("falls back when addressed node is not in current graph", func(t *testing.T) {
		interruptAddress := Address{
			{Type: AddressSegmentRunnable, ID: "root"},
			{Type: AddressSegmentNode, ID: "missing"},
		}
		assert.Equal(t, "node_1", r.interruptOriginNodeKey(completedTask, interruptAddress))
	})
}

func TestAttack_FanOutLateInterruptIsDeduplicated(t *testing.T) {
	ctx := context.Background()
	producer := StreamableLambda(func(ctx context.Context, _ string) (*schema.StreamReader[string], error) {
		interruptErr := StatefulInterrupt(ctx, "approval", "state")
		r, w := schema.Pipe[string](1)
		w.Send("", interruptErr)
		w.Close()
		return r, nil
	})
	consumer := func(_ context.Context, input *schema.StreamReader[string]) (string, error) {
		return concatStreamReader(input)
	}

	graph := NewGraph[string, string]()
	require.NoError(t, graph.AddLambdaNode("ToolNode", producer))
	require.NoError(t, graph.AddLambdaNode("consumer_a", CollectableLambda(consumer)))
	require.NoError(t, graph.AddLambdaNode("consumer_b", CollectableLambda(consumer)))
	require.NoError(t, graph.AddEdge(START, "ToolNode"))
	require.NoError(t, graph.AddEdge("ToolNode", "consumer_a"))
	require.NoError(t, graph.AddEdge("ToolNode", "consumer_b"))
	require.NoError(t, graph.AddEdge("consumer_a", END))
	require.NoError(t, graph.AddEdge("consumer_b", END))

	runnable, err := graph.Compile(ctx, WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)
	_, err = runnable.Stream(ctx, "input", WithCheckPointID("fan-out-interrupt"))
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok)
	assert.Equal(t, []string{"ToolNode"}, info.RerunNodes)
	require.Len(t, info.InterruptContexts, 1)
}

func TestAttack_EmptyIDInterruptSignalsRemainDistinct(t *testing.T) {
	first := &core.InterruptSignal{}
	second := &core.InterruptSignal{}
	tempInfo := newInterruptTempInfo()

	tempInfo.appendSignal(first)
	tempInfo.appendSignal(second)
	tempInfo.appendSignal(first)

	assert.Equal(t, []*core.InterruptSignal{first, second}, tempInfo.signals)
}

func TestRestoreRejectsInputlessSubGraphRerunCheckpoint(t *testing.T) {
	ctx := context.Background()
	store := newInMemoryStore()
	var childExecuted bool

	child := NewGraph[string, string]()
	require.NoError(t, child.AddLambdaNode("child", InvokableLambda(func(_ context.Context, input string) (string, error) {
		childExecuted = true
		return input, nil
	})))
	require.NoError(t, child.AddEdge(START, "child"))
	require.NoError(t, child.AddEdge("child", END))

	parent := NewGraph[string, string]()
	require.NoError(t, parent.AddGraphNode("nested", child))
	require.NoError(t, parent.AddEdge(START, "nested"))
	require.NoError(t, parent.AddEdge("nested", END))

	runnable, err := parent.Compile(ctx, WithCheckPointStore(store))
	require.NoError(t, err)

	data, err := (&serialization.InternalSerializer{}).Marshal(&checkpoint{
		Inputs:     map[string]any{},
		RerunNodes: []string{"nested"},
		SubGraphs:  map[string]*checkpoint{},
	})
	require.NoError(t, err)
	require.NoError(t, store.Set(ctx, "malformed", data))

	_, err = runnable.Invoke(ctx, "", WithCheckPointID("malformed"))
	require.ErrorContains(t, err, `invalid checkpoint: subgraph node "nested" is marked for rerun without a nested checkpoint or persisted input`)
	assert.False(t, childExecuted)

	nestedStore := newInMemoryStore()
	middle := NewGraph[string, string]()
	require.NoError(t, middle.AddGraphNode("nested", child))
	require.NoError(t, middle.AddEdge(START, "nested"))
	require.NoError(t, middle.AddEdge("nested", END))

	root := NewGraph[string, string]()
	require.NoError(t, root.AddGraphNode("middle", middle))
	require.NoError(t, root.AddEdge(START, "middle"))
	require.NoError(t, root.AddEdge("middle", END))

	nestedRunnable, err := root.Compile(ctx, WithCheckPointStore(nestedStore))
	require.NoError(t, err)
	data, err = (&serialization.InternalSerializer{}).Marshal(&checkpoint{
		Inputs:     map[string]any{},
		RerunNodes: []string{"middle"},
		SubGraphs: map[string]*checkpoint{
			"middle": {
				Inputs:     map[string]any{},
				RerunNodes: []string{"nested"},
				SubGraphs:  map[string]*checkpoint{},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, nestedStore.Set(ctx, "nested-malformed", data))

	_, err = nestedRunnable.Invoke(ctx, "", WithCheckPointID("nested-malformed"))
	require.ErrorContains(t, err, `invalid checkpoint: subgraph node "nested" is marked for rerun without a nested checkpoint or persisted input`)
	assert.False(t, childExecuted)
}

type longRunningToolInput struct {
	Input string `json:"input"`
}

func TestToolsNodeWithExternalGraphInterrupt(t *testing.T) {
	store := newInMemoryStore()
	ctx := context.Background()

	var mu sync.Mutex
	var callCount int

	longRunningToolInfo := &schema.ToolInfo{
		Name: "long_running_tool",
		Desc: "A tool that takes a long time to run",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"input": {Type: "string", Desc: "input"},
		}),
	}

	longRunningTool := newCheckpointTestTool(longRunningToolInfo, func(ctx context.Context, in *longRunningToolInput) (string, error) {
		mu.Lock()
		callCount++
		currentCount := callCount
		mu.Unlock()

		if currentCount == 1 {
			time.Sleep(2 * time.Second)
		}
		return "result_" + in.Input, nil
	})

	toolsNode, err := NewToolNode(ctx, &ToolsNodeConfig{
		Tools: []tool.BaseTool{longRunningTool},
	})
	assert.NoError(t, err)

	g := NewGraph[*schema.Message, []*schema.Message]()
	err = g.AddToolsNode("tools", toolsNode)
	assert.NoError(t, err)
	err = g.AddEdge(START, "tools")
	assert.NoError(t, err)
	err = g.AddEdge("tools", END)
	assert.NoError(t, err)

	r, err := g.Compile(ctx,
		WithNodeTriggerMode(AllPredecessor),
		WithCheckPointStore(store),
	)
	assert.NoError(t, err)

	inputMsg := &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			ID:   "call_1",
			Type: "function",
			Function: schema.FunctionCall{
				Name:      "long_running_tool",
				Arguments: `{"input": "test"}`,
			},
		}},
	}

	canceledCtx, cancel := WithGraphInterrupt(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel(WithGraphInterruptTimeout(0))
	}()

	_, err = r.Invoke(canceledCtx, inputMsg, WithCheckPointID("cp1"))
	assert.Error(t, err)
	info, ok := ExtractInterruptInfo(err)
	assert.True(t, ok, "Expected interrupt error, got: %v", err)
	if ok {
		assert.Equal(t, []string{"tools"}, info.RerunNodes)
	}

	result, err := r.Invoke(ctx, &schema.Message{}, WithCheckPointID("cp1"))
	assert.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Equal(t, `"result_test"`, result[0].Content)

	mu.Lock()
	assert.Equal(t, 2, callCount)
	mu.Unlock()
}

type checkpointTestTool[I, O any] struct {
	info *schema.ToolInfo
	fn   func(ctx context.Context, in I) (O, error)
}

func newCheckpointTestTool[I, O any](info *schema.ToolInfo, f func(ctx context.Context, in I) (O, error)) tool.InvokableTool {
	return &checkpointTestTool[I, O]{
		info: info,
		fn:   f,
	}
}

func (f *checkpointTestTool[I, O]) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return f.info, nil
}

func (f *checkpointTestTool[I, O]) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	t := generic.NewInstance[I]()
	err := sonic.UnmarshalString(argumentsInJSON, t)
	if err != nil {
		return "", err
	}
	o, err := f.fn(ctx, t)
	if err != nil {
		return "", err
	}
	return sonic.MarshalString(o)
}
