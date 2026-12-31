/*
 * Copyright 2026 CloudWeGo Authors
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
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/schema"
)

func TestCheckpointToolStreamCancellationKeepsFanInSiblings(t *testing.T) {
	t.Run("before join", func(t *testing.T) { testCheckpointFanIn(t, false) })
	t.Run("external interrupt", func(t *testing.T) { testCheckpointFanIn(t, true) })
}

func testCheckpointFanIn(t *testing.T, external bool) {
	ctx := context.Background()
	var pause func(...GraphInterruptOption)
	if external {
		ctx, pause = WithGraphInterrupt(ctx)
	}
	toolCalls := 0
	work := newStreamableTool(&schema.ToolInfo{Name: "work"}, func(context.Context, *struct{}) (*schema.StreamReader[string], error) {
		toolCalls++
		r, w := schema.Pipe[string](2)
		if toolCalls == 1 {
			w.Send("partial", nil)
			w.Send("", core.ErrStreamCanceled)
		} else {
			w.Send("done", nil)
		}
		w.Close()
		return r, nil
	})
	tools, err := NewToolNode(ctx, &ToolsNodeConfig{Tools: []tool.BaseTool{work}})
	require.NoError(t, err)

	g := NewGraph[*schema.Message, map[string]any]()
	require.NoError(t, g.AddToolsNode("tools", tools, WithOutputKey("tools")))
	// Both sibling streams have the same writer goroutine. Draining one
	// to EOF before reading the other would block the checkpoint.
	left, wl := schema.Pipe[string](0)
	right, wr := schema.Pipe[string](0)
	// An inner source ending must not terminate the entire right edge.
	right = schema.MergeNamedStreamReaders(map[string]*schema.StreamReader[string]{
		"":      schema.StreamReaderFromArray([]string{"b"}),
		"right": right,
	})
	var calls int32
	for key, input := range map[string]*schema.StreamReader[string]{"left": left, "right": right} {
		reader, name := input, key
		require.NoError(t, g.AddLambdaNode(key, StreamableLambda(func(context.Context, *schema.Message) (*schema.StreamReader[string], error) {
			atomic.AddInt32(&calls, 1)
			if external && name == "left" {
				pause()
			}
			return reader, nil
		}), WithOutputKey(key)))
	}
	// This branch has no output key, but it never joins this batch.
	require.NoError(t, g.AddLambdaNode("unused", InvokableLambda(func(context.Context, *schema.Message) (map[string]any, error) {
		return nil, errors.New("unexpected branch")
	})))
	require.NoError(t, g.AddBranch(START, NewGraphMultiBranch(func(context.Context, *schema.Message) (map[string]bool, error) {
		return map[string]bool{}, nil
	}, map[string]bool{"unused": true})))
	require.NoError(t, g.AddPassthroughNode("join"))
	require.NoError(t, g.AddEdge("unused", "join"))
	for _, key := range []string{"tools", "left", "right"} {
		require.NoError(t, g.AddEdge(START, key))
		require.NoError(t, g.AddEdge(key, "join"))
	}
	require.NoError(t, g.AddEdge("join", END))
	opts := []GraphCompileOption{WithCheckPointStore(newInMemoryStore())}
	pauses := 1
	if !external {
		opts = append(opts, WithInterruptBeforeNodes([]string{"join"}))
		pauses++
	}
	run, err := g.Compile(ctx, opts...)
	require.NoError(t, err)
	cp := WithCheckPointID("fan-in")
	input := schema.AssistantMessage("", []schema.ToolCall{{
		ID: "call", Type: "function", Function: schema.FunctionCall{Name: "work", Arguments: "{}"},
	}})

	go func() {
		defer wl.Close()
		defer wr.Close()
		for i := 0; i < 64; i++ {
			if wl.Send("a", nil) || wr.Send("b", nil) {
				return
			}
		}
	}()
	// A static breakpoint also pauses before consuming the replacement.
	for i := 0; i < pauses; i++ {
		_, err = run.Stream(ctx, input, cp)
		info, ok := ExtractInterruptInfo(err)
		require.True(t, ok, "expected interrupt, got %v", err)
		if !external {
			require.Equal(t, []string{"join"}, info.BeforeNodes)
		}
		ctx = context.Background()
		input = nil
	}

	out, err := run.Stream(ctx, nil, cp)
	require.NoError(t, err)
	got, err := concatStreamReader(out)
	require.NoError(t, err)
	require.Equal(t, 2, toolCalls)
	require.EqualValues(t, 2, atomic.LoadInt32(&calls))
	require.Equal(t, strings.Repeat("a", 64), got["left"])
	require.Equal(t, strings.Repeat("b", 65), got["right"])
	require.Equal(t, []*schema.Message{schema.ToolMessage(`"done"`, "call", schema.WithToolName("work"))}, got["tools"])
}

func TestCheckpointToolFanInKeyedInput(t *testing.T) {
	for _, mode := range []string{"stream", "invoke"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			calls, siblings := 0, 0
			work := newStreamableTool(&schema.ToolInfo{Name: "work"}, func(context.Context, *struct{}) (*schema.StreamReader[string], error) {
				calls++
				reader, writer := schema.Pipe[string](2)
				if calls == 1 {
					writer.Send("partial", nil)
					writer.Send("", core.ErrStreamCanceled)
				} else {
					writer.Send("done", nil)
				}
				writer.Close()
				return reader, nil
			})
			tools, err := NewToolNode(ctx, &ToolsNodeConfig{Tools: []tool.BaseTool{work}})
			require.NoError(t, err)
			g := NewGraph[map[string]any, map[string]any]()
			require.NoError(t, g.AddToolsNode("tools", tools, WithInputKey("request"), WithOutputKey("calls")))
			require.NoError(t, g.AddLambdaNode("peer", InvokableLambda(func(context.Context, map[string]any) (string, error) {
				siblings++
				return "saved", nil
			}), WithOutputKey("answer")))
			require.NoError(t, g.AddPassthroughNode("join"))
			for _, node := range []string{"tools", "peer"} {
				require.NoError(t, g.AddEdge(START, node))
				require.NoError(t, g.AddEdge(node, "join"))
			}
			require.NoError(t, g.AddEdge("join", END))
			run, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithInterruptBeforeNodes([]string{"join"}))
			require.NoError(t, err)
			cp := WithCheckPointID("keyed")
			msg := schema.AssistantMessage("", []schema.ToolCall{{ID: "id", Function: schema.FunctionCall{Name: "work", Arguments: "{}"}}})
			_, err = run.Stream(ctx, map[string]any{"request": msg}, cp)
			_, ok := ExtractInterruptInfo(err)
			require.True(t, ok, "%v", err)
			var value map[string]any
			if mode == "stream" {
				_, err = run.Stream(ctx, nil, cp)
				_, ok = ExtractInterruptInfo(err)
				require.True(t, ok, "%v", err)
				out, e := run.Stream(ctx, nil, cp)
				require.NoError(t, e)
				value, err = concatStreamReader(out)
			} else {
				_, err = run.Invoke(ctx, nil, cp)
				_, ok = ExtractInterruptInfo(err)
				require.True(t, ok, "%v", err)
				value, err = run.Invoke(ctx, nil, cp)
			}
			require.NoError(t, err)
			require.Equal(t, "saved", value["answer"])
			require.Equal(t, []*schema.Message{schema.ToolMessage(`"done"`, "id", schema.WithToolName("work"))}, value["calls"])
			require.Equal(t, 1, siblings)
			require.Equal(t, 2, calls)
		})
	}
}

func TestCheckpointToolFanInPropagatesSiblingError(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[*schema.Message, map[string]any]()
	work := newStreamableTool(&schema.ToolInfo{Name: "work"}, func(context.Context, *struct{}) (*schema.StreamReader[string], error) {
		r, w := schema.Pipe[string](1)
		w.Send("", core.ErrStreamCanceled)
		w.Close()
		return r, nil
	})
	tools, err := NewToolNode(ctx, &ToolsNodeConfig{Tools: []tool.BaseTool{work}})
	require.NoError(t, err)
	require.NoError(t, g.AddToolsNode("tools", tools, WithOutputKey("tools")))
	failed := errors.New("sibling failed")
	require.NoError(t, g.AddLambdaNode("fail", StreamableLambda(func(context.Context, *schema.Message) (*schema.StreamReader[map[string]any], error) {
		r, w := schema.Pipe[map[string]any](1)
		w.Send(nil, failed)
		w.Close()
		return r, nil
	}), WithOutputKey("fail")))
	require.NoError(t, g.AddPassthroughNode("join"))
	for _, key := range []string{"tools", "fail"} {
		require.NoError(t, g.AddEdge(START, key))
		require.NoError(t, g.AddEdge(key, "join"))
	}
	require.NoError(t, g.AddEdge("join", END))
	run, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithInterruptAfterNodes([]string{"fail"}))
	require.NoError(t, err)
	input := schema.AssistantMessage("", []schema.ToolCall{{
		ID: "call", Type: "function", Function: schema.FunctionCall{Name: "work", Arguments: "{}"},
	}})
	_, err = run.Stream(ctx, input, WithCheckPointID("fan-in"))
	require.ErrorIs(t, err, failed)
}

func TestCheckpointToolFanInFallbacks(t *testing.T) {
	tools := &chanCall{action: &composableRunnable{
		nodeInfo: &nodeInfo{outputKey: "calls"},
		meta:     &executorMeta{component: ComponentOfToolsNode},
	}}
	peer := &chanCall{action: &composableRunnable{nodeInfo: &nodeInfo{outputKey: "answer"}}}
	r := &runner{
		chanSubscribeTo:       map[string]*chanCall{"tools": tools, "peer": peer},
		dataPredecessors:      map[string][]string{"tools": {START}, "peer": {START}},
		preNodeHandlerManager: &preNodeHandlerManager{},
		edgeHandlerManager:    &edgeHandlerManager{},
	}
	from := []string{"tools", "peer"}
	require.NotNil(t, r.keyedToolFanIn("join", from))

	// With a bounded wait, let the converter stop at the first cancellation.
	ctx, interrupt := WithGraphInterrupt(context.Background())
	input := schema.StreamReaderFromArray([]map[string]any{{"answer": "ok"}})
	cp := &checkpoint{
		Inputs:   map[string]any{"join": packStreamReader(input)},
		Channels: map[string]channel{"join": &pregelChannel{mergedFrom: from}},
	}
	require.NoError(t, r.splitCanceledToolInputs(ctx, cp))
	require.Same(t, input, cp.Inputs["join"].(streamReaderPacker[map[string]any]).sr)
	interrupt(WithGraphInterruptTimeout(0))
	require.NoError(t, r.splitCanceledToolInputs(ctx, cp))
	require.Same(t, input, cp.Inputs["join"].(streamReaderPacker[map[string]any]).sr)
	input.Close()

	r.dataPredecessors["peer"] = []string{"forward"}
	r.dataPredecessors["forward"] = []string{"peer", "tools"}
	require.Nil(t, r.keyedToolFanIn("join", from))
	r.dataPredecessors["forward"] = []string{"peer", START}
	require.NotNil(t, r.keyedToolFanIn("join", from))
	tools.postProcessor = &composableRunnable{}
	require.Nil(t, r.keyedToolFanIn("join", from))
	tools.postProcessor = nil
	tools.action.nodeInfo.inputKey = "assistant"
	require.NotNil(t, r.keyedToolFanIn("join", from))
	tools.preProcessor = &composableRunnable{}
	require.Nil(t, r.keyedToolFanIn("join", from))
	tools.preProcessor = nil
	tools.action.nodeInfo.inputKey = ""
	peer.action.nodeInfo.outputKey = "calls"
	require.Nil(t, r.keyedToolFanIn("join", from))
}

func TestCheckpointToolFanInPreservesFirstRetryOnForwardedCancellation(t *testing.T) {
	root := AddressSegment{Type: AddressSegmentNode, ID: "root"}
	child := AddressSegment{Type: AddressSegmentNode, ID: "inner"}
	node := AddressSegment{Type: AddressSegmentNode, ID: "tools"}
	direct := &toolStreamCheckpointError{nodeKey: node.ID, signal: &core.InterruptSignal{ID: "first", Address: Address{root, node}}}
	forwarded := &toolStreamCheckpointError{nodeKey: node.ID, signal: &core.InterruptSignal{ID: "second", Address: Address{root, child, node}}}
	sr, w := schema.Pipe[map[string]any](2)
	w.Send(nil, direct)
	w.Send(nil, forwarded)
	w.Close()
	sr = schema.MergeStreamReaders([]*schema.StreamReader[map[string]any]{sr, schema.StreamReaderFromArray([]map[string]any{})})

	fanIn := &toolFanIn{sources: []string{node.ID}, tools: map[string]bool{node.ID: true}}
	cp := &checkpoint{Inputs: map[string]any{"join": packStreamReader(sr)}}
	require.True(t, fanIn.owns(Address{root}, direct))
	require.False(t, fanIn.owns(Address{root}, forwarded))
	require.False(t, fanIn.owns(Address{child}, direct))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	value, err := cp.Inputs["join"].(checkpointReader).collectCheckpoint(ctx, Address{root}, cp, fanIn)
	require.NoError(t, err)
	replay := value.(streamReaderPacker[map[string]any]).sr
	defer replay.Close()
	_, err = replay.Recv()
	require.ErrorIs(t, err, direct)
}

func TestCheckpointToolFanInConcurrentTargets(t *testing.T) {
	for _, fail := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		left, wl := schema.Pipe[map[string]any](0)
		right, wr := schema.Pipe[map[string]any](0)
		plain, wp := schema.Pipe[string](0)
		ltool, ltw := schema.Pipe[map[string]any](1)
		rtool, rtw := schema.Pipe[map[string]any](1)
		tools := &chanCall{action: &composableRunnable{
			nodeInfo: &nodeInfo{outputKey: "tool"},
			meta:     &executorMeta{component: ComponentOfToolsNode},
		}}
		peer := func(name string) *chanCall {
			return &chanCall{action: &composableRunnable{nodeInfo: &nodeInfo{outputKey: name}}}
		}
		r := &runner{
			chanSubscribeTo:       map[string]*chanCall{"tool": tools, "a": peer("a"), "b": peer("")},
			preNodeHandlerManager: &preNodeHandlerManager{},
			edgeHandlerManager:    &edgeHandlerManager{},
		}
		cp := &checkpoint{
			Inputs: map[string]any{
				"x":     packStreamReader(schema.MergeStreamReaders([]*schema.StreamReader[map[string]any]{ltool, left})),
				"y":     packStreamReader(schema.MergeStreamReaders([]*schema.StreamReader[map[string]any]{rtool, right})),
				"plain": packStreamReader(plain),
			},
			Channels: map[string]channel{
				"x": &pregelChannel{Values: make(map[string]any), mergedFrom: []string{"tool", "a"}},
				"y": &pregelChannel{Values: make(map[string]any), mergedFrom: []string{"tool", "b"}},
			},
		}
		failed := errors.New("failed input")
		done := make(chan error, 1)
		go func() { done <- r.splitCanceledToolInputs(ctx, cp) }()
		if fail {
			wl.Send(nil, failed)
			ltw.Close()
			rtw.Close()
			require.ErrorIs(t, <-done, failed)
			require.True(t, wr.Send(nil, nil))
			require.True(t, wp.Send("", nil))
			wp.Close()
			wl.Close()
			wr.Close()
		} else {
			retry := &toolStreamCheckpointError{nodeKey: "tool", signal: &core.InterruptSignal{Address: Address{{Type: AddressSegmentNode, ID: "tool"}}}}
			ltw.Send(nil, retry)
			rtw.Send(nil, retry)
			ltw.Close()
			rtw.Close()
			// All targets share one unbuffered writer. The merge with
			// an unkeyed peer and the ordinary task must drain too.
			for n := 0; n < 3; n++ {
				wp.Send("p", nil)
				wl.Send(map[string]any{"a": "a"}, nil)
				wr.Send(map[string]any{"b": "b"}, nil)
			}
			wl.Close()
			wr.Close()
			wp.Close()
			require.NoError(t, <-done)
			require.Len(t, cp.Inputs, 1)
			plainValue, err := concatStreamReader(cp.Inputs["plain"].(streamReaderPacker[string]).sr)
			require.NoError(t, err)
			require.Equal(t, "ppp", plainValue)
			for target, source := range map[string]string{"x": "a", "y": "b"} {
				values := cp.Channels[target].(*pregelChannel).Values
				got, err := concatStreamReader(values[source].(streamReaderPacker[map[string]any]).sr)
				require.NoError(t, err)
				require.Equal(t, strings.Repeat(source, 3), got[source])
				values["tool"].(streamReader).close()
			}
		}
		cancel()
	}
}
