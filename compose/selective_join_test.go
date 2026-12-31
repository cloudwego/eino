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
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/schema"
)

func newSelectiveJoinGraph(t *testing.T) *Graph[string, map[string]any] {
	t.Helper()
	g := NewGraph[string, map[string]any]()
	require.NoError(t, g.AddLambdaNode("fast", concatLambda("1"), WithOutputKey("fast")))
	require.NoError(t, g.AddLambdaNode("slow", concatLambda("2")))
	require.NoError(t, g.AddLambdaNode("tail", concatLambda("3"), WithOutputKey("tail")))
	require.NoError(t, g.AddPassthroughNode("join"))
	require.NoError(t, g.AddEdge(START, "fast"))
	require.NoError(t, g.AddEdge(START, "slow"))
	require.NoError(t, g.AddEdge("fast", "join"))
	require.NoError(t, g.AddEdge("slow", "tail"))
	require.NoError(t, g.AddEdge("tail", "join"))
	require.NoError(t, g.AddEdge("join", END))
	return g
}

func TestSelectiveJoin(t *testing.T) {
	ctx := context.Background()
	ordinary, err := newSelectiveJoinGraph(t).Compile(ctx)
	require.NoError(t, err)
	out, err := ordinary.Invoke(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"fast": "a1"}, out)

	g := newSelectiveJoinGraph(t)
	r, err := g.Compile(ctx, WithNodeTriggerMode(AnyPredecessor), WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	out, err = r.Invoke(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"fast": "a1", "tail": "a23"}, out)
}

func TestSelectiveJoinDirectEdgeWinsOverSkippedBranch(t *testing.T) {
	ctx := context.Background()
	g := newSelectiveJoinGraph(t)
	require.NoError(t, g.AddBranch("fast", NewGraphMultiBranch(func(context.Context, map[string]any) (map[string]bool, error) {
		return nil, nil
	}, map[string]bool{"join": true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	out, err := r.Invoke(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"fast": "a1", "tail": "a23"}, out)
}

func TestSelectiveJoinEnd(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[map[string]string, map[string]string]()
	require.NoError(t, g.AddLambdaNode("more", mapLambda("more", "b")))
	require.NoError(t, g.AddEdge(START, "more"))
	require.NoError(t, g.AddEdge(START, END))
	require.NoError(t, g.AddEdge("more", END))
	r, err := g.Compile(ctx, WithAllPredecessorNodes(END))
	require.NoError(t, err)
	out, err := r.Invoke(ctx, map[string]string{"start": "a"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"start": "a", "more": "b"}, out)
}

func TestSelectiveJoinCheckpoint(t *testing.T) {
	ctx := context.Background()
	g := newSelectiveJoinGraph(t)
	// The loop was never entered. Its back edge cannot report a skip.
	require.NoError(t, g.AddLambdaNode("loop", concatLambda("loop")))
	require.NoError(t, g.AddLambdaNode("skip", concatLambda("4"), WithOutputKey("skip")))
	require.NoError(t, g.AddBranch(START, NewGraphMultiBranch(func(context.Context, string) (map[string]bool, error) {
		return nil, nil
	}, map[string]bool{"loop": true})))
	require.NoError(t, g.AddEdge("loop", "loop"))
	require.NoError(t, g.AddEdge("loop", "skip"))
	require.NoError(t, g.AddEdge("skip", "join"))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore()),
		WithInterruptBeforeNodes([]string{"tail"}),
		WithFanInMergeConfig(map[string]FanInMergeConfig{"join": {StreamMergeWithSourceEOF: true}}))
	require.NoError(t, err)
	t.Run("invoke", func(t *testing.T) {
		cp := WithCheckPointID("invoke")
		_, err := r.Invoke(ctx, "a", cp)
		info, ok := ExtractInterruptInfo(err)
		require.True(t, ok, "%v", err)
		require.Equal(t, []string{"tail"}, info.BeforeNodes)
		out, err := r.Invoke(ctx, "", cp)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"fast": "a1", "tail": "a23"}, out)
	})
	t.Run("stream", func(t *testing.T) {
		cp := WithCheckPointID("stream")
		_, err := r.Stream(ctx, "a", cp)
		info, ok := ExtractInterruptInfo(err)
		require.True(t, ok, "%v", err)
		require.Equal(t, []string{"tail"}, info.BeforeNodes)
		out, err := r.Stream(ctx, "", cp)
		require.NoError(t, err)
		defer out.Close()
		var names []string
		var chunks []map[string]any
		for {
			chunk, err := out.Recv()
			if err == io.EOF {
				break
			}
			if name, ok := schema.GetSourceName(err); ok {
				names = append(names, name)
				continue
			}
			require.NoError(t, err)
			chunks = append(chunks, chunk)
		}
		require.ElementsMatch(t, []string{"fast", "tail"}, names)
		require.ElementsMatch(t, []map[string]any{{"fast": "a1"}, {"tail": "a23"}}, chunks)
	})
}

func TestSelectiveJoinOverlappingBatches(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[int, map[string]any]()
	require.NoError(t, g.AddLambdaNode("source", InvokableLambda(func(_ context.Context, i int) (int, error) {
		return i + 1, nil
	})))
	for _, key := range []string{"fast", "slow"} {
		require.NoError(t, g.AddLambdaNode(key, InvokableLambda(func(_ context.Context, i int) (int, error) {
			return i, nil
		}), WithOutputKey(key)))
	}
	require.NoError(t, g.AddPassthroughNode("delay"))
	require.NoError(t, g.AddPassthroughNode("join"))
	require.NoError(t, g.AddEdge(START, "source"))
	require.NoError(t, g.AddEdge("source", "fast"))
	require.NoError(t, g.AddEdge("source", "delay"))
	require.NoError(t, g.AddEdge("delay", "slow"))
	require.NoError(t, g.AddEdge("fast", "join"))
	require.NoError(t, g.AddEdge("slow", "join"))
	require.NoError(t, g.AddBranch("source", NewGraphMultiBranch(func(_ context.Context, i int) (map[string]bool, error) {
		if i < 2 {
			return map[string]bool{"source": true}, nil
		}
		return nil, nil
	}, map[string]bool{"source": true})))
	var received []map[string]any
	require.NoError(t, g.AddBranch("join", NewGraphMultiBranch(func(_ context.Context, m map[string]any) (map[string]bool, error) {
		received = append(received, m)
		if m["slow"] == 2 {
			return map[string]bool{END: true}, nil
		}
		return nil, nil
	}, map[string]bool{END: true})))

	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	_, err = r.Invoke(ctx, 0)
	require.Equal(t, []map[string]any{{"fast": 1, "slow": 1}, {"fast": 2, "slow": 2}}, received)
	require.NoError(t, err)
}

func TestSelectiveJoinSkippedBranchCanRunAgain(t *testing.T) {
	for _, test := range []struct {
		name  string
		nodes []string
	}{
		{"via any", []string{"join"}},
		{"via all", []string{"inner", "join"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			g := NewGraph[int, int]()
			require.NoError(t, g.AddPassthroughNode("route"))
			for _, key := range []string{"left", "right", "keep"} {
				require.NoError(t, g.AddLambdaNode(key, InvokableLambda(func(_ context.Context, i int) (int, error) {
					return i, nil
				}), WithOutputKey(key)))
			}
			require.NoError(t, g.AddPassthroughNode("tail"))
			require.NoError(t, g.AddPassthroughNode("inner"))
			var received []map[string]any
			require.NoError(t, g.AddLambdaNode("join", InvokableLambda(func(_ context.Context, m map[string]any) (int, error) {
				received = append(received, m)
				return m["keep"].(int) + 1, nil
			})))
			require.NoError(t, g.AddEdge(START, "route"))
			require.NoError(t, g.AddEdge("route", "keep"))
			require.NoError(t, g.AddBranch("route", NewGraphMultiBranch(func(_ context.Context, i int) (map[string]bool, error) {
				if i == 2 {
					return map[string]bool{"left": true}, nil
				}
				return nil, nil
			}, map[string]bool{"left": true, "right": true})))
			require.NoError(t, g.AddEdge("left", "tail"))
			require.NoError(t, g.AddEdge("tail", "inner"))
			require.NoError(t, g.AddEdge("right", "inner"))
			require.NoError(t, g.AddEdge("inner", "join"))
			require.NoError(t, g.AddEdge("keep", "join"))
			require.NoError(t, g.AddBranch("join", NewGraphBranch(func(_ context.Context, i int) (string, error) {
				if i < 4 {
					return "route", nil
				}
				return END, nil
			}, map[string]bool{"route": true, END: true})))
			r, err := g.Compile(ctx, WithAllPredecessorNodes(test.nodes...))
			require.NoError(t, err)
			_, err = r.Invoke(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, []map[string]any{{"keep": 1}, {"keep": 2, "left": 2}, {"keep": 3}}, received)
		})
	}
}

func TestSelectiveJoinLoopEntrances(t *testing.T) {
	for _, entry := range []string{"neither", "left", "right"} {
		t.Run(entry, func(t *testing.T) {
			ctx := context.Background()
			g := NewGraph[string, map[string]any]()
			require.NoError(t, g.AddLambdaNode("left", concatLambda("L")))
			require.NoError(t, g.AddLambdaNode("right", concatLambda("R")))
			require.NoError(t, g.AddLambdaNode("keep", concatLambda("K"), WithOutputKey("keep")))
			require.NoError(t, g.AddLambdaNode("exit", concatLambda("!"), WithOutputKey("exit")))
			require.NoError(t, g.AddPassthroughNode("join"))
			for _, edge := range [][2]string{{START, "keep"}, {"keep", "join"}, {"left", "right"}, {"right", "exit"}, {"exit", "join"}, {"join", END}} {
				require.NoError(t, g.AddEdge(edge[0], edge[1]))
			}
			require.NoError(t, g.AddBranch(START, NewGraphMultiBranch(func(context.Context, string) (map[string]bool, error) {
				if entry == "neither" {
					return nil, nil
				}
				return map[string]bool{entry: true}, nil
			}, map[string]bool{"left": true, "right": true})))
			require.NoError(t, g.AddBranch("right", NewGraphMultiBranch(func(context.Context, string) (map[string]bool, error) {
				return nil, nil
			}, map[string]bool{"left": true})))
			r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
			require.NoError(t, err)
			got, err := r.Invoke(ctx, "a")
			require.NoError(t, err)
			want := map[string]any{"keep": "aK"}
			if entry != "neither" {
				want["exit"] = map[string]string{"left": "aLR!", "right": "aR!"}[entry]
			}
			require.Equal(t, want, got)
		})
	}
}

func TestSelectiveJoinRepeatedLoopEntry(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[string, map[string]any]()
	for _, key := range []string{"a", "b"} {
		require.NoError(t, g.AddLambdaNode(key, concatLambda(key)))
	}
	require.NoError(t, g.AddPassthroughNode("join"))
	for _, key := range []string{"x", "y"} {
		require.NoError(t, g.AddLambdaNode(key, concatLambda(key), WithOutputKey(key)))
		require.NoError(t, g.AddEdge(key, "join"))
	}
	require.NoError(t, g.AddEdge("a", "b"))
	require.NoError(t, g.AddEdge("join", END))
	require.NoError(t, g.AddBranch(START, NewGraphBranch(func(context.Context, string) (string, error) {
		return "a", nil
	}, map[string]bool{"a": true, "b": true})))
	require.NoError(t, g.AddBranch("b", NewGraphMultiBranch(func(_ context.Context, s string) (map[string]bool, error) {
		if s == "ab" {
			return map[string]bool{"a": true}, nil
		}
		return map[string]bool{"x": true, "y": true}, nil
	}, map[string]bool{"a": true, "x": true, "y": true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	got, err := r.Invoke(ctx, "")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"x": "ababx", "y": "ababy"}, got)
}

func TestSelectiveJoinOnFeedbackPath(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[string, string]()
	require.NoError(t, g.AddPassthroughNode("a"))
	require.NoError(t, g.AddPassthroughNode("b"))
	require.NoError(t, g.AddLambdaNode("join", InvokableLambda(func(_ context.Context, m map[string]any) (string, error) {
		return m["x"].(string), nil
	})))
	for _, key := range []string{"x", "y"} {
		require.NoError(t, g.AddLambdaNode(key, concatLambda(key), WithOutputKey(key)))
		require.NoError(t, g.AddEdge("a", key))
		require.NoError(t, g.AddEdge(key, "join"))
	}
	require.NoError(t, g.AddEdge("join", "b"))
	require.NoError(t, g.AddBranch(START, NewGraphBranch(func(context.Context, string) (string, error) {
		return "a", nil
	}, map[string]bool{"a": true, "b": true})))
	require.NoError(t, g.AddBranch("b", NewGraphBranch(func(_ context.Context, s string) (string, error) {
		if s == "x" {
			return "a", nil
		}
		return END, nil
	}, map[string]bool{"a": true, END: true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithInterruptBeforeNodes([]string{"b"}), WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)
	cp := WithCheckPointID("feedback")
	for i := 0; i < 2; i++ {
		_, err = r.Stream(ctx, "", cp)
		_, ok := ExtractInterruptInfo(err)
		require.True(t, ok, "%v", err)
	}
	out, err := r.Stream(ctx, "", cp)
	require.NoError(t, err)
	got, err := concatStreamReader(out)
	require.NoError(t, err)
	require.Equal(t, "xx", got)
}

func TestSelectiveJoinOrdinaryPairs(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[string, map[string]any]()
	require.NoError(t, g.AddPassthroughNode("join"))
	require.NoError(t, g.AddPassthroughNode("delay"))
	require.NoError(t, g.AddEdge(START, "delay"))
	// Each side runs twice on independent paths. The right side starts
	// one step later, so left(2) arrives alongside right(1).
	for side, start := range map[string]string{"L": START, "R": "delay"} {
		require.NoError(t, g.AddLambdaNode(side, concatLambda(side), WithOutputKey(side)))
		require.NoError(t, g.AddLambdaNode(side+"1", concatLambda("1")))
		require.NoError(t, g.AddLambdaNode(side+"2", concatLambda("2")))
		require.NoError(t, g.AddPassthroughNode(side+"slow"))
		for _, edge := range [][2]string{{start, side + "1"}, {start, side + "2"}, {side + "1", side},
			{side + "2", side + "slow"}, {side + "slow", side}, {side, "join"}} {
			require.NoError(t, g.AddEdge(edge[0], edge[1]))
		}
	}
	var got []map[string]any
	require.NoError(t, g.AddBranch("join", NewGraphMultiBranch(func(_ context.Context, m map[string]any) (map[string]bool, error) {
		got = append(got, m)
		if len(got) == 2 {
			return map[string]bool{END: true}, nil
		}
		return nil, nil
	}, map[string]bool{END: true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	_, err = r.Invoke(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"L": "1L", "R": "1R"}, {"L": "2L", "R": "2R"}}, got)
}

func TestSelectiveJoinLateSkip(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[int, int]()
	require.NoError(t, g.AddPassthroughNode("route"))
	require.NoError(t, g.AddPassthroughNode("delay"))
	require.NoError(t, g.AddPassthroughNode("delay2"))
	require.NoError(t, g.AddPassthroughNode("either"))
	for _, key := range []string{"left", "right", "keep"} {
		require.NoError(t, g.AddLambdaNode(key, InvokableLambda(func(_ context.Context, i int) (int, error) {
			return i, nil
		}), WithOutputKey(key)))
	}
	var received []map[string]any
	require.NoError(t, g.AddLambdaNode("join", InvokableLambda(func(_ context.Context, m map[string]any) (int, error) {
		received = append(received, m)
		return m["keep"].(int) + 1, nil
	})))
	require.NoError(t, g.AddEdge(START, "route"))
	require.NoError(t, g.AddEdge("route", "keep"))
	require.NoError(t, g.AddEdge("route", "delay"))
	require.NoError(t, g.AddEdge("delay", "delay2"))
	require.NoError(t, g.AddBranch("route", NewGraphMultiBranch(func(_ context.Context, i int) (map[string]bool, error) {
		if i == 1 {
			return map[string]bool{"left": true}, nil
		}
		return nil, nil
	}, map[string]bool{"left": true})))
	require.NoError(t, g.AddBranch("delay2", NewGraphMultiBranch(func(_ context.Context, i int) (map[string]bool, error) {
		if i == 2 {
			return map[string]bool{"right": true}, nil
		}
		return nil, nil
	}, map[string]bool{"right": true})))
	require.NoError(t, g.AddEdge("left", "either"))
	require.NoError(t, g.AddEdge("right", "either"))
	require.NoError(t, g.AddEdge("either", "join"))
	require.NoError(t, g.AddEdge("keep", "join"))
	require.NoError(t, g.AddBranch("join", NewGraphBranch(func(_ context.Context, i int) (string, error) {
		if i < 3 {
			return "route", nil
		}
		return END, nil
	}, map[string]bool{"route": true, END: true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	_, err = r.Invoke(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"keep": 1, "left": 1}, {"keep": 2, "right": 2}}, received)
}

func TestSelectiveJoinCompile(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{START, "unknown"} {
		_, err := newSelectiveJoinGraph(t).Compile(ctx, WithAllPredecessorNodes(key))
		require.ErrorContains(t, err, key)
	}

	opt := WithAllPredecessorNodes("join")
	c := NewChain[string, string]().AppendLambda(concatLambda("a"), WithNodeKey("join"))
	_, err := c.Compile(ctx, opt)
	require.ErrorContains(t, err, "Chain")

	w := NewWorkflow[string, string]()
	w.AddLambdaNode("join", concatLambda("a")).AddInput(START)
	w.End().AddInput("join")
	_, err = w.Compile(ctx, opt)
	require.ErrorContains(t, err, "Workflow")

	_, err = newSelectiveJoinGraph(t).Compile(ctx, WithNodeTriggerMode(AllPredecessor), opt)
	require.NoError(t, err)
}

func TestSelectiveJoinUnreachablePredecessor(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[string, string]()
	reader, writer := schema.Pipe[string](1)
	defer writer.Close()
	require.NoError(t, g.AddLambdaNode("entry", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) {
		return reader, nil
	})))
	require.NoError(t, g.AddLambdaNode("join", concatLambda("b")))
	require.NoError(t, g.AddEdge(START, "entry"))
	require.NoError(t, g.AddEdge("entry", "join"))
	require.NoError(t, g.AddEdge("join", "join"))
	require.NoError(t, g.AddEdge("join", END))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"))
	require.NoError(t, err)
	_, err = r.Stream(ctx, "")
	require.ErrorContains(t, err, "no tasks to execute")
	if !writer.Send("unused", nil) {
		reader.Close()
		t.Fatal("pending reader left open after the graph stopped")
	}
}

func TestSelectiveJoinFailedStreamCheckpoint(t *testing.T) {
	ctx := context.Background()
	for _, location := range []string{"pending join", "ordinary channel", "task input"} {
		t.Run(location, func(t *testing.T) {
			g := NewGraph[string, map[string]any]()
			bad, writer := schema.Pipe[string](2)
			defer writer.Close()
			writer.Send("", io.ErrUnexpectedEOF)
			require.NoError(t, g.AddLambdaNode("failed", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) {
				return bad, nil
			}), WithOutputKey("failed")))
			require.NoError(t, g.AddPassthroughNode("tail"))
			require.NoError(t, g.AddPassthroughNode("join"))
			require.NoError(t, g.AddEdge(START, "failed"))
			require.NoError(t, g.AddEdge("tail", "join"))
			require.NoError(t, g.AddEdge("join", END))
			var unconverted *schema.StreamWriter[string]
			if location == "pending join" {
				other, w := schema.Pipe[string](1)
				defer w.Close()
				unconverted = w
				require.NoError(t, g.AddLambdaNode("other", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) {
					return other, nil
				}), WithOutputKey("other")))
				require.NoError(t, g.AddEdge("other", "tail"))
				require.NoError(t, g.AddEdge("failed", "join"))
			} else {
				require.NoError(t, g.AddLambdaNode("other", InvokableLambda(func(ctx context.Context, s string) (string, error) {
					if location == "ordinary channel" {
						return "", Interrupt(ctx, "pause")
					}
					return s, nil
				}), WithOutputKey("other")))
				require.NoError(t, g.AddEdge("failed", "tail"))
				require.NoError(t, g.AddEdge("other", "join"))
			}
			require.NoError(t, g.AddEdge(START, "other"))
			r, err := g.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithInterruptBeforeNodes([]string{"tail"}), WithAllPredecessorNodes("join"))
			require.NoError(t, err)
			_, err = r.Stream(ctx, "a", WithCheckPointID("failed"))
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.True(t, writer.Send("", nil), "consumed reader left open")
			if unconverted != nil {
				require.True(t, unconverted.Send("", nil), "unconverted reader left open")
			}
		})
	}
}

func TestSelectiveJoinInterleavedCheckpoint(t *testing.T) {
	// One writer alternates between two batches and a ready task. No reader
	// can reach EOF while the others are waiting for their first read.
	first, a := schema.Pipe[string](0)
	second, b := schema.Pipe[string](0)
	task, c := schema.Pipe[string](0)
	pending := map[int]pregelBatch{
		0: {Values: map[string]any{"fast": packStreamReader(first)}},
		1: {Values: map[string]any{"fast": packStreamReader(second)}},
	}
	cp := &checkpoint{
		Channels: map[string]channel{"join": &pregelChannel{selective: true, Order: &pregelOrder{Pending: pending}}},
		Inputs:   map[string]any{"tail": packStreamReader(task)},
	}
	store := newCheckPointer(map[string]streamConvertPair{"tail": defaultStreamConvertPair[string]()},
		map[string]streamConvertPair{"fast": defaultStreamConvertPair[string]()}, nil, nil)
	done := make(chan error, 1)
	go func() {
		defer a.Close()
		defer b.Close()
		defer c.Close()
		a.Send("one", nil)
		b.Send("two", nil)
		c.Send("tail", nil)
	}()
	go func() { done <- store.convertCheckPoint(context.Background(), cp, true, nil) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("checkpoint serialized dependent stream reads")
	}
	require.Equal(t, "one", pending[0].Values["fast"])
	require.Equal(t, "two", pending[1].Values["fast"])
	require.Equal(t, "tail", cp.Inputs["tail"])
}

func TestSelectiveJoinCheckpointNilChunkBeforeError(t *testing.T) {
	sr, w := schema.Pipe[any](2)
	w.Send(nil, nil)
	w.Send(nil, io.ErrUnexpectedEOF)
	w.Close()
	cp := &checkpoint{
		Channels: map[string]channel{"join": &pregelChannel{selective: true}},
		Inputs:   map[string]any{"join": packStreamReader(sr)},
	}
	store := newCheckPointer(map[string]streamConvertPair{"join": defaultStreamConvertPair[any]()}, nil, nil, nil)
	require.ErrorIs(t, store.convertCheckPoint(context.Background(), cp, true, nil), io.ErrUnexpectedEOF)
}

func TestSelectiveJoinCheckpointConverterPanic(t *testing.T) {
	idle, w := schema.Pipe[string](1)
	defer w.Close()
	cp := &checkpoint{
		Channels: map[string]channel{"join": &pregelChannel{selective: true}},
		Inputs: map[string]any{
			"join": packStreamReader(idle),
			"bad":  packStreamReader(schema.StreamReaderFromArray([]string{"a", "b"})),
		},
	}
	bad := defaultStreamConvertPair[string]()
	bad.concatStream = func(sr streamReader, _ func(error) bool) (any, error) {
		defer sr.close()
		panic("concat failed")
	}
	store := newCheckPointer(map[string]streamConvertPair{
		"bad": bad, "join": defaultStreamConvertPair[string](),
	}, nil, nil, nil)
	require.PanicsWithValue(t, "concat failed", func() {
		_ = store.convertCheckPoint(context.Background(), cp, true, nil)
	})
	require.True(t, w.Send("unused", nil), "idle reader left behind after conversion panicked")
}

func TestSelectiveJoinCancelDuringCheckpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle, w := schema.Pipe[string](0)
	defer w.Close()
	cp := &checkpoint{Channels: map[string]channel{
		"join": &pregelChannel{selective: true, Values: map[string]any{"fast": packStreamReader(idle)}},
	}}
	store := newCheckPointer(nil, map[string]streamConvertPair{"fast": defaultStreamConvertPair[string]()}, nil, nil)
	done := make(chan error, 1)
	go func() { done <- store.convertCheckPoint(ctx, cp, true, nil) }()
	require.False(t, w.Send("first", nil))
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.True(t, w.Send("unused", nil), "reader left behind after cancellation")
	case <-time.After(3 * time.Second):
		t.Fatal("checkpoint waited for another chunk after cancellation")
	}
}

func TestSelectiveJoinCheckpointStreamValues(t *testing.T) {
	for _, tc := range []struct {
		name, before string
		chunks       []any
		want         string
	}{
		{"ready", "join", []any{map[string]any{"a": "x"}, map[string]any{"a": "y"}}, "xy"},
		{"pending", "tail", []any{map[string]any{"a": "x"}, map[string]any{"a": "y"}}, "xy"},
		{"empty ready", "join", nil, ""},
		{"empty pending", "tail", nil, ""},
		{"both empty", "join", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := NewGraph[string, map[string]any]()
			require.NoError(t, g.AddLambdaNode("a", StreamableLambda(func(context.Context, string) (*schema.StreamReader[any], error) {
				return schema.StreamReaderFromArray(tc.chunks), nil
			})))
			require.NoError(t, g.AddPassthroughNode("slow"))
			tail := concatLambda("z")
			if tc.name == "both empty" {
				tail = StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) {
					return schema.StreamReaderFromArray([]string{}), nil
				})
			}
			require.NoError(t, g.AddLambdaNode("tail", tail, WithOutputKey("b")))
			called := 0
			require.NoError(t, g.AddLambdaNode("join", InvokableLambda(func(_ context.Context, m map[string]any) (map[string]any, error) { called++; return m, nil })))
			for _, edge := range [][2]string{{START, "a"}, {START, "slow"}, {"slow", "tail"}, {"a", "join"}, {"tail", "join"}, {"join", END}} {
				require.NoError(t, g.AddEdge(edge[0], edge[1]))
			}
			r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore()), WithInterruptBeforeNodes([]string{tc.before}))
			require.NoError(t, err)
			cp := WithCheckPointID("stream-values")
			_, err = r.Stream(ctx, "", cp)
			_, ok := ExtractInterruptInfo(err)
			require.True(t, ok, "expected interrupt, got %v", err)

			// Resume without streaming. A saved empty source has reported
			// but contributes no map fields.
			got, err := r.Invoke(ctx, "", cp)
			require.NoError(t, err)
			require.Equal(t, 1, called)
			if tc.name == "both empty" {
				require.Empty(t, got)
				return
			}
			want := map[string]any{"b": "z"}
			if tc.want != "" {
				want["a"] = tc.want
			}
			require.Equal(t, want, got)
		})
	}
}

func TestSelectiveJoinTwoBatchesReadyTogether(t *testing.T) {
	t.Run("skip and value together", func(t *testing.T) { testSelectiveJoinDelayedSkip(t, false) })
	t.Run("skip after value", func(t *testing.T) { testSelectiveJoinDelayedSkip(t, true) })
}

func testSelectiveJoinDelayedSkip(t *testing.T, late bool) {
	t.Helper()
	ctx := context.Background()
	g := NewGraph[int, map[string]any]()
	require.NoError(t, g.AddLambdaNode("source", InvokableLambda(func(_ context.Context, i int) (int, error) { return i + 1, nil })))
	for _, key := range []string{"slow", "fast", "keep"} {
		require.NoError(t, g.AddLambdaNode(key, InvokableLambda(func(_ context.Context, i int) (int, error) { return i, nil }), WithOutputKey(key)))
	}
	for _, key := range []string{"one", "two", "three", "either", "join"} {
		require.NoError(t, g.AddPassthroughNode(key))
	}
	require.NoError(t, g.AddEdge(START, "source"))
	require.NoError(t, g.AddEdge("source", "keep"))
	require.NoError(t, g.AddEdge("source", "one"))
	require.NoError(t, g.AddEdge("one", "two"))
	require.NoError(t, g.AddEdge("two", "three"))
	require.NoError(t, g.AddEdge("fast", "either"))
	require.NoError(t, g.AddEdge("slow", "either"))
	require.NoError(t, g.AddEdge("either", "join"))
	require.NoError(t, g.AddEdge("keep", "join"))
	require.NoError(t, g.AddBranch("source", NewGraphBranch(func(_ context.Context, i int) (string, error) {
		if i == 1 {
			return "source", nil
		}
		return "fast", nil
	}, map[string]bool{"source": true, "fast": true})))
	last := "three"
	if late {
		require.NoError(t, g.AddPassthroughNode("four"))
		require.NoError(t, g.AddEdge(last, "four"))
		last = "four"
	}
	require.NoError(t, g.AddBranch(last, NewGraphMultiBranch(func(_ context.Context, i int) (map[string]bool, error) {
		return nil, nil
	}, map[string]bool{"slow": true})))
	var received []map[string]any
	require.NoError(t, g.AddBranch("join", NewGraphMultiBranch(func(_ context.Context, m map[string]any) (map[string]bool, error) {
		received = append(received, m)
		if m["keep"] == 2 {
			return map[string]bool{END: true}, nil
		}
		return nil, nil
	}, map[string]bool{END: true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore()),
		WithInterruptBeforeNodes([]string{"join"}))
	require.NoError(t, err)
	cp := WithCheckPointID("two")
	for i := 0; i < 2; i++ {
		_, err = r.Invoke(ctx, 0, cp)
		info, ok := ExtractInterruptInfo(err)
		require.True(t, ok, "%v", err)
		require.Equal(t, []string{"join"}, info.BeforeNodes)
	}
	_, err = r.Invoke(ctx, 0, cp)
	require.NoError(t, err)
	require.Equal(t, []map[string]any{{"keep": 1}, {"keep": 2, "fast": 2}}, received)
}

func TestSelectiveJoinSkipCannotPassAnEarlierValue(t *testing.T) {
	ctx := context.Background()
	for _, nested := range []bool{false, true} {
		g := NewGraph[int, map[string]any]()
		require.NoError(t, g.AddLambdaNode("source", InvokableLambda(func(_ context.Context, n int) (int, error) { return n + 1, nil })))
		for _, k := range []string{"keep", "picked"} {
			require.NoError(t, g.AddLambdaNode(k, InvokableLambda(func(_ context.Context, n int) (int, error) { return n, nil }), WithOutputKey(k)))
		}
		require.NoError(t, g.AddPassthroughNode("join"))
		require.NoError(t, g.AddEdge(START, "source"))
		require.NoError(t, g.AddEdge("source", "keep"))
		require.NoError(t, g.AddEdge("keep", "join"))
		picked := map[string]bool{"picked": true}
		joins := []string{"join"}
		if nested {
			require.NoError(t, g.AddLambdaNode("other", InvokableLambda(func(_ context.Context, n int) (int, error) { return n, nil }), WithOutputKey("other")))
			require.NoError(t, g.AddPassthroughNode("inner"))
			require.NoError(t, g.AddPassthroughNode("delay"))
			require.NoError(t, g.AddEdge("picked", "delay"))
			require.NoError(t, g.AddEdge("delay", "inner"))
			require.NoError(t, g.AddEdge("other", "inner"))
			require.NoError(t, g.AddEdge("inner", "join"))
			picked["other"] = true
			joins = append(joins, "inner")
		} else {
			require.NoError(t, g.AddEdge("picked", "join"))
		}
		require.NoError(t, g.AddBranch("source", NewGraphMultiBranch(func(_ context.Context, n int) (map[string]bool, error) {
			if n%2 == 1 {
				return picked, nil
			}
			return nil, nil
		}, picked)))
		require.NoError(t, g.AddBranch("source", NewGraphMultiBranch(func(_ context.Context, n int) (map[string]bool, error) {
			if n < 4 {
				return map[string]bool{"source": true}, nil
			}
			return nil, nil
		}, map[string]bool{"source": true})))
		var got []map[string]any
		require.NoError(t, g.AddBranch("join", NewGraphMultiBranch(func(_ context.Context, in map[string]any) (map[string]bool, error) {
			got = append(got, in)
			if len(got) == 4 {
				return map[string]bool{END: true}, nil
			}
			return nil, nil
		}, map[string]bool{END: true})))
		r, err := g.Compile(ctx, WithAllPredecessorNodes(joins...))
		require.NoError(t, err)
		_, err = r.Invoke(ctx, 0)
		require.NoError(t, err)
		want := []map[string]any{{"keep": 1, "picked": 1}, {"keep": 2}, {"keep": 3, "picked": 3}, {"keep": 4}}
		if nested {
			want[0]["other"] = 1
			want[2]["other"] = 3
		}
		require.Equal(t, want, got)
	}
}

func TestSelectiveJoinMixedInputs(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		keys  []string
		split bool
	}{
		{"default", nil, false},
		{"unrelated", []string{"side"}, false},
		{"single predecessor", []string{END}, false},
		{"ambiguous", []string{"join"}, false},
		{"ordered", []string{"either", "join"}, false},
		{"split", []string{"join"}, true},
		{"split ordered", []string{"either", "join"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGraph[int, map[string]any]()
			require.NoError(t, g.AddLambdaNode("source", InvokableLambda(func(_ context.Context, n int) (int, error) { return n + 1, nil })))
			for _, key := range []string{"keep", "left", "right"} {
				require.NoError(t, g.AddLambdaNode(key, InvokableLambda(func(_ context.Context, n int) (int, error) { return n, nil }), WithOutputKey(key)))
			}
			for _, key := range []string{"delay", "either", "join"} {
				require.NoError(t, g.AddPassthroughNode(key))
			}
			for _, edge := range [][2]string{{START, "source"}, {"source", "keep"}, {"keep", "join"}, {"left", "delay"}, {"delay", "either"}, {"right", "either"}, {"either", "join"}} {
				require.NoError(t, g.AddEdge(edge[0], edge[1]))
			}
			if tc.name == "unrelated" {
				require.NoError(t, g.AddPassthroughNode("side"))
				require.NoError(t, g.AddEdge("left", "side"))
				require.NoError(t, g.AddEdge("right", "side"))
			}
			// The extra step on the left delivers left(1) alongside right(2)
			// or, in the split case, one step after right(1).
			require.NoError(t, g.AddBranch("source", NewGraphMultiBranch(func(_ context.Context, n int) (map[string]bool, error) {
				if tc.split {
					if n == 1 {
						return map[string]bool{"source": true, "left": true, "right": true}, nil
					}
					return nil, nil
				}
				if n == 1 {
					return map[string]bool{"source": true, "left": true}, nil
				}
				return map[string]bool{"right": true}, nil
			}, map[string]bool{"source": true, "left": true, "right": true})))
			exits := map[string]bool{END: true}
			if tc.split {
				// A possible but unused outer loop does not make the two
				// forward paths into "either" feedback edges.
				require.NoError(t, g.AddLambdaNode("back", InvokableLambda(func(context.Context, map[string]any) (int, error) { return 0, nil })))
				require.NoError(t, g.AddEdge("back", "source"))
				exits["back"] = true
			}
			var received []map[string]any
			require.NoError(t, g.AddBranch("join", NewGraphMultiBranch(func(_ context.Context, in map[string]any) (map[string]bool, error) {
				received = append(received, in)
				if (tc.split && in["keep"] == 2) || (!tc.split && in["right"] != nil) {
					return map[string]bool{END: true}, nil
				}
				return nil, nil
			}, exits)))
			var opts []GraphCompileOption
			if tc.keys != nil {
				opts = append(opts, WithAllPredecessorNodes(tc.keys...))
			}
			r, err := g.Compile(ctx, opts...)
			require.NoError(t, err)
			_, err = r.Invoke(ctx, 0)
			if tc.name == "ambiguous" || tc.name == "split" {
				require.ErrorContains(t, err, `node "either"`)
				require.ErrorContains(t, err, "different batches")
				require.ErrorContains(t, err, "WithAllPredecessorNodes")
				require.Empty(t, received)
				return
			}
			require.NoError(t, err)
			if tc.split {
				require.Equal(t, []map[string]any{{"keep": 1, "left": 1, "right": 1}, {"keep": 2}}, received)
			} else if tc.name == "ordered" {
				require.Equal(t, []map[string]any{{"keep": 1, "left": 1}, {"keep": 2, "right": 2}}, received)
			} else {
				require.Equal(t, []map[string]any{{"keep": 1}, {"keep": 2}, {"left": 1, "right": 2}}, received)
			}
		})
	}
}

func TestSelectiveJoinCanceledToolKeepsItsBatch(t *testing.T) {
	for _, mode := range []string{"direct", "ordinary", "selected"} {
		t.Run(mode, func(t *testing.T) {
			t.Run("pending", func(t *testing.T) {
				testSelectiveJoinToolRetry(t, mode, WithInterruptBeforeNodes([]string{"tail"}))
			})
			t.Run("ready before join", func(t *testing.T) {
				testSelectiveJoinToolRetry(t, mode, WithInterruptBeforeNodes([]string{"join"}))
			})
			t.Run("ready after tail", func(t *testing.T) {
				testSelectiveJoinToolRetry(t, mode, WithInterruptAfterNodes([]string{"tail"}))
			})
		})
	}
	t.Run("completed transform", func(t *testing.T) {
		testSelectiveJoinToolRetry(t, "transform", WithInterruptBeforeNodes([]string{"join"}))
	})
}

func newSelectiveRetryTool(t *testing.T, calls *[]string) *ToolsNode {
	t.Helper()
	return selectiveToolWithCancellations(t, calls, 1)
}

func selectiveToolWithCancellations(t *testing.T, calls *[]string, cancellations int) *ToolsNode {
	t.Helper()
	local := &enhancedStreamableTool{
		info: &schema.ToolInfo{Name: "work", Desc: "local"},
		fn: func(_ context.Context, arg *schema.ToolArgument) (*schema.StreamReader[*schema.ToolResult], error) {
			*calls = append(*calls, arg.Text)
			reader, writer := schema.Pipe[*schema.ToolResult](2)
			writer.Send(&schema.ToolResult{Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: "result"}}}, nil)
			if len(*calls) <= cancellations {
				writer.Send(nil, core.ErrStreamCanceled)
			}
			writer.Close()
			return reader, nil
		},
	}
	tools, err := NewToolNode(context.Background(), &ToolsNodeConfig{Tools: []tool.BaseTool{local}})
	require.NoError(t, err)
	return tools
}

func TestSelectiveJoinRepeatedToolCancellation(t *testing.T) {
	for _, resume := range []string{"stream", "invoke", "retry from before"} {
		t.Run(resume, func(t *testing.T) {
			ctx := context.Background()
			g := NewGraph[map[string]any, map[string]any](WithGenLocalState(func(context.Context) string { return "state" }))
			var calls []string
			siblings, prepared := 0, 0
			require.NoError(t, g.AddToolsNode("tools", selectiveToolWithCancellations(t, &calls, 2),
				WithInputKey("request"), WithOutputKey("tools"),
				WithStatePreHandler(func(_ context.Context, in map[string]any, _ string) (map[string]any, error) {
					prepared++
					// Only the original input has the extra field. The tool's
					// checkpoint already holds the prepared message.
					if in["label"] != "keep" {
						return nil, io.ErrUnexpectedEOF
					}
					return in, nil
				})))
			require.NoError(t, g.AddLambdaNode("other", InvokableLambda(func(context.Context, map[string]any) (string, error) {
				siblings++
				return "kept", nil
			}), WithOutputKey("other")))
			require.NoError(t, g.AddPassthroughNode("join"))
			for _, name := range []string{"tools", "other"} {
				require.NoError(t, g.AddEdge(START, name))
				require.NoError(t, g.AddEdge(name, "join"))
			}
			require.NoError(t, g.AddEdge("join", END))
			stop := WithInterruptAfterNodes([]string{"tools"})
			if resume == "retry from before" {
				stop = WithInterruptBeforeNodes([]string{"join"})
			}
			r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore()), stop)
			require.NoError(t, err)
			cp := WithCheckPointID("repeat")
			in := map[string]any{"label": "keep", "request": schema.AssistantMessage("", []schema.ToolCall{{
				ID: "call", Function: schema.FunctionCall{Name: "work", Arguments: "{}"},
			}})}
			if resume == "retry from before" {
				_, err = r.Stream(ctx, in, cp)
				info, ok := ExtractInterruptInfo(err)
				require.True(t, ok, "%v", err)
				require.Equal(t, []string{"join"}, info.BeforeNodes)

				// The before-node breakpoint fires only once for this batch.
				// A second cancellation reaches the live reader. The last
				// checkpoint must still have the original sibling and input.
				out, e := r.Stream(ctx, nil, cp)
				require.NoError(t, e)
				_, e = concatStreamReader(out)
				_, canceled := IsInterruptRerunError(e)
				require.True(t, canceled, "%v", e)
			} else {
				// Each execution hits the after-node breakpoint, including
				// the successful retry. None may consume the batch.
				for i := 0; i < 3; i++ {
					_, err = r.Stream(ctx, in, cp)
					info, ok := ExtractInterruptInfo(err)
					require.True(t, ok, "%v", err)
					require.Equal(t, []string{"tools"}, info.AfterNodes)
					in = nil
				}
			}
			var result map[string]any
			if resume != "invoke" {
				out, e := r.Stream(ctx, nil, cp)
				require.NoError(t, e)
				result, err = concatStreamReader(out)
			} else {
				result, err = r.Invoke(ctx, nil, cp)
			}
			require.NoError(t, err)
			require.Equal(t, "kept", result["other"])
			require.Len(t, result["tools"], 1)
			require.Equal(t, "call", result["tools"].([]*schema.Message)[0].ToolCallID)
			require.Equal(t, 1, siblings)
			require.Equal(t, 1, prepared)
			require.Equal(t, []string{"{}", "{}", "{}"}, calls)
		})
	}
}

func TestSelectiveJoinNestedToolCannotRetryFromParent(t *testing.T) {
	for _, key := range []string{"tools", "inner"} {
		t.Run(key, func(t *testing.T) {
			ctx := context.Background()
			var calls []string
			child := NewGraph[*schema.Message, map[string]any]()
			effects := 0
			require.NoError(t, child.AddLambdaNode("effect", InvokableLambda(func(_ context.Context, in *schema.Message) (*schema.Message, error) {
				effects++
				return in, nil
			})))
			require.NoError(t, child.AddToolsNode(key, newSelectiveRetryTool(t, &calls), WithOutputKey("tools")))
			require.NoError(t, child.AddEdge(START, "effect"))
			require.NoError(t, child.AddEdge("effect", key))
			require.NoError(t, child.AddEdge(key, END))

			g := NewGraph[*schema.Message, map[string]any]()
			require.NoError(t, g.AddGraphNode("tools", child))
			require.NoError(t, g.AddLambdaNode("other", InvokableLambda(func(context.Context, *schema.Message) (string, error) {
				return "other", nil
			}), WithOutputKey("other")))
			require.NoError(t, g.AddPassthroughNode("join"))
			for _, name := range []string{"tools", "other"} {
				require.NoError(t, g.AddEdge(START, name))
				require.NoError(t, g.AddEdge(name, "join"))
			}
			require.NoError(t, g.AddEdge("join", END))
			store := newInMemoryStore()
			r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(store),
				WithInterruptBeforeNodes([]string{"join"}))
			require.NoError(t, err)
			input := schema.AssistantMessage("", []schema.ToolCall{{ID: "id", Function: schema.FunctionCall{Name: "work", Arguments: "{}"}}})
			_, err = r.Stream(ctx, input, WithCheckPointID("nested"))
			require.ErrorContains(t, err, "not a direct tool of this graph")
			require.Empty(t, store.m)
			require.Equal(t, 1, effects)
			require.Len(t, calls, 1)
		})
	}
}

func TestSelectiveJoinInterleavedToolFanout(t *testing.T) {
	for _, source := range []string{"tools", "independent"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			var calls, otherCalls, delivered []string
			g := NewGraph[*schema.Message, map[string]any]()
			require.NoError(t, g.AddToolsNode("tools", newSelectiveRetryTool(t, &calls), WithOutputKey("tools")))
			require.NoError(t, g.AddPassthroughNode("join"))
			if source == "independent" {
				require.NoError(t, g.AddToolsNode(source, newSelectiveRetryTool(t, &otherCalls), WithOutputKey("tools")))
				require.NoError(t, g.AddEdge(START, source))
			}
			require.NoError(t, g.AddLambdaNode("audit", InvokableLambda(func(_ context.Context, in map[string]any) (map[string]any, error) {
				delivered = append(delivered, in["tools"].([]*schema.Message)[0].ToolCallID)
				return in, nil
			})))
			require.NoError(t, g.AddBranch("audit", NewGraphMultiBranch(func(context.Context, map[string]any) (map[string]bool, error) {
				return nil, nil
			}, map[string]bool{END: true})))
			left, a := schema.Pipe[string](0)
			right, b := schema.Pipe[string](0)
			for key, sr := range map[string]*schema.StreamReader[string]{"left": left, "right": right} {
				reader := sr
				require.NoError(t, g.AddLambdaNode(key, StreamableLambda(func(context.Context, *schema.Message) (*schema.StreamReader[string], error) {
					return reader, nil
				}), WithOutputKey(key)))
				require.NoError(t, g.AddEdge(START, key))
				require.NoError(t, g.AddEdge(key, "join"))
			}
			for _, edge := range [][2]string{{START, "tools"}, {"tools", "join"}, {source, "audit"}, {"join", END}} {
				require.NoError(t, g.AddEdge(edge[0], edge[1]))
			}
			r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore()), WithInterruptBeforeNodes([]string{"join"}))
			require.NoError(t, err)
			go func() {
				defer a.Close()
				defer b.Close()
				for i := 0; i < 3; i++ {
					if a.Send("a", nil) || b.Send("b", nil) {
						return
					}
				}
			}()
			cp := WithCheckPointID("fanout")
			input := schema.AssistantMessage("", []schema.ToolCall{{ID: "call", Function: schema.FunctionCall{Name: "work", Arguments: "{}"}}})
			_, err = r.Stream(ctx, input, cp)
			_, ok := ExtractInterruptInfo(err)
			require.True(t, ok, "%v", err)
			out, err := r.Stream(ctx, nil, cp)
			require.NoError(t, err)
			value, err := concatStreamReader(out)
			require.NoError(t, err)
			require.Equal(t, "aaa", value["left"])
			require.Equal(t, "bbb", value["right"])
			require.Contains(t, value, "tools")
			require.Equal(t, []string{"call"}, delivered)
			require.Len(t, calls, 2)
			if source == "independent" {
				require.Len(t, otherCalls, 2)
			}
		})
	}
}

func TestSelectiveJoinCheckpointStopsIdleInput(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[*schema.Message, map[string]any]()
	var calls []string
	require.NoError(t, g.AddToolsNode("tools", newSelectiveRetryTool(t, &calls), WithOutputKey("tools")))
	require.NoError(t, g.AddPassthroughNode("join"))
	bad, failed := schema.Pipe[map[string]any](1)
	failed.Send(nil, io.ErrUnexpectedEOF)
	failed.Close()
	idle, writer := schema.Pipe[map[string]any](1)
	defer writer.Close()
	for key, sr := range map[string]*schema.StreamReader[map[string]any]{"bad": bad, "idle": idle} {
		reader := sr
		require.NoError(t, g.AddLambdaNode(key, StreamableLambda(func(context.Context, *schema.Message) (*schema.StreamReader[map[string]any], error) {
			return reader, nil
		})))
	}
	for _, key := range []string{"tools", "bad", "idle"} {
		require.NoError(t, g.AddEdge(START, key))
		require.NoError(t, g.AddEdge(key, "join"))
	}
	require.NoError(t, g.AddEdge("join", END))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore()), WithInterruptBeforeNodes([]string{"join"}))
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		input := schema.AssistantMessage("", []schema.ToolCall{{ID: "call", Function: schema.FunctionCall{Name: "work", Arguments: "{}"}}})
		_, runErr := r.Stream(ctx, input, WithCheckPointID("error"))
		done <- runErr
	}()
	select {
	case err = <-done:
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.True(t, writer.Send(nil, nil), "idle input left open")
	case <-time.After(3 * time.Second):
		t.Fatal("checkpoint waited for an idle sibling after a stream error")
	}
}

func TestSelectiveJoinToolCopiesShareOnlyOneRetry(t *testing.T) {
	for _, separate := range []bool{false, true} {
		values := make(map[string]any)
		pairs := make(map[string]streamConvertPair)
		cp := &checkpoint{
			Channels: map[string]channel{"tools": &pregelChannel{selective: true, toolInfo: &nodeInfo{}}},
			Inputs:   make(map[string]any),
		}
		input := schema.AssistantMessage("first", nil)
		addr := Address{{Type: AddressSegmentNode, ID: "tools"}}
		signal := &core.InterruptSignal{ID: "first", Address: addr}
		for _, key := range []string{"left", "right"} {
			if separate && key == "right" {
				input = schema.AssistantMessage("second", nil)
				signal = &core.InterruptSignal{ID: "second", Address: addr}
			}
			reader, writer := schema.Pipe[string](2)
			writer.Send("partial", nil)
			writer.Send("", &toolStreamCheckpointError{nodeKey: "tools", input: input, signal: signal})
			writer.Close()
			values[key] = packStreamReader(reader)
			pairs[key] = defaultStreamConvertPair[string]()
			cp.Channels[key] = &pregelChannel{Order: &pregelOrder{}, Forwarded: "tools"}
		}
		cp.Channels["join"] = &pregelChannel{Order: &pregelOrder{Pending: map[int]pregelBatch{0: {Values: values}}}}
		err := newCheckPointer(nil, pairs, nil, nil).convertCheckPoint(context.Background(), cp, true, nil)
		if separate {
			require.ErrorContains(t, err, `cannot retry multiple canceled invocations through node "tools"`)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, []string{"tools"}, cp.RerunNodes)
		require.Equal(t, map[string]any{"tools": input}, cp.Inputs)
	}
}

func TestSelectiveJoinQueuedTool(t *testing.T) {
	for _, mode := range []string{"direct", "relay", "dynamic"} {
		t.Run(mode, func(t *testing.T) { testSelectiveJoinQueuedTool(t, mode) })
	}
}

func testSelectiveJoinQueuedTool(t *testing.T, mode string) {
	t.Helper()
	ctx := context.Background()
	g := NewGraph[*schema.Message, map[string]any]()
	ids := []string{"one", "two", "three"}
	var calls []string
	var got []map[string]any
	next := 0
	require.NoError(t, g.AddLambdaNode("source", InvokableLambda(func(context.Context, *schema.Message) (*schema.Message, error) {
		id := ids[next]
		next++
		return schema.AssistantMessage(id, []schema.ToolCall{{ID: id, Function: schema.FunctionCall{
			Name: "work", Arguments: `{"id":"` + id + `"}`,
		}}}), nil
	})))
	require.NoError(t, g.AddToolsNode("tools", newSelectiveRetryTool(t, &calls), WithOutputKey("tools")))
	require.NoError(t, g.AddLambdaNode("slow", InvokableLambda(func(_ context.Context, m *schema.Message) (string, error) {
		return m.Content, nil
	})))
	paused := false
	require.NoError(t, g.AddLambdaNode("tail", InvokableLambda(func(ctx context.Context, text string) (string, error) {
		if mode == "dynamic" && !paused {
			paused = true
			return "", Interrupt(ctx, "pause")
		}
		if text == "" {
			text = ids[0] // synthetic input for the interrupted task
		}
		return text + "!", nil
	}), WithOutputKey("tail")))
	require.NoError(t, g.AddPassthroughNode("join"))
	from, slow := "tools", "slow"
	if mode != "direct" {
		require.NoError(t, g.AddPassthroughNode("relay"))
		require.NoError(t, g.AddEdge("tools", "relay"))
		from = "relay"
	}
	if mode == "relay" {
		// The relay has already forwarded batch two when one is canceled.
		for _, node := range []string{"delay", "delay2"} {
			require.NoError(t, g.AddPassthroughNode(node))
			require.NoError(t, g.AddEdge(slow, node))
			slow = node
		}
	}
	for _, edge := range [][2]string{{START, "source"}, {"source", "tools"}, {"source", "slow"}, {slow, "tail"}, {from, "join"}, {"tail", "join"}} {
		require.NoError(t, g.AddEdge(edge[0], edge[1]))
	}
	require.NoError(t, g.AddBranch("source", NewGraphMultiBranch(func(_ context.Context, m *schema.Message) (map[string]bool, error) {
		if m.Content == "three" {
			return nil, nil
		}
		return map[string]bool{"source": true}, nil
	}, map[string]bool{"source": true})))
	require.NoError(t, g.AddBranch("join", NewGraphMultiBranch(func(_ context.Context, m map[string]any) (map[string]bool, error) {
		got = append(got, m)
		if m["tail"] == "three!" {
			return map[string]bool{END: true}, nil
		}
		return nil, nil
	}, map[string]bool{END: true})))
	opts := []GraphCompileOption{WithAllPredecessorNodes("join"), WithCheckPointStore(newInMemoryStore())}
	if mode != "dynamic" {
		opts = append(opts, WithInterruptBeforeNodes([]string{"tail"}))
	}
	r, err := g.Compile(ctx, opts...)
	require.NoError(t, err)
	cp := WithCheckPointID("queued")
	for range ids {
		_, err = r.Stream(ctx, schema.AssistantMessage("start", nil), cp)
		info, ok := ExtractInterruptInfo(err)
		require.True(t, ok, "%v", err)
		if mode == "dynamic" {
			require.Equal(t, []string{"tail"}, info.RerunNodes)
			break
		}
		require.Equal(t, []string{"tail"}, info.BeforeNodes)
	}
	out, err := r.Stream(ctx, nil, cp)
	require.NoError(t, err)
	out.Close()
	one, two, three := `{"id":"one"}`, `{"id":"two"}`, `{"id":"three"}`
	want := map[string][]string{
		"direct":  {one, one, two, three},
		"relay":   {one, two, three, one},
		"dynamic": {one, two, one, three},
	}
	require.Equal(t, want[mode], calls)
	require.Len(t, got, len(ids))
	for i, id := range ids {
		require.Equal(t, id+"!", got[i]["tail"])
		results := got[i]["tools"].([]*schema.Message)
		require.Len(t, results, 1)
		require.Equal(t, id, results[0].ToolCallID)
	}
}

func testSelectiveJoinToolRetry(t *testing.T, mode string, interrupt GraphCompileOption) {
	t.Helper()
	ctx := context.Background()
	var calls []string
	g := NewGraph[*schema.Message, map[string]any]()
	require.NoError(t, g.AddToolsNode("tools", newSelectiveRetryTool(t, &calls), WithOutputKey("tools")))
	require.NoError(t, g.AddLambdaNode("slow", InvokableLambda(func(context.Context, *schema.Message) (string, error) { return "ready", nil })))
	require.NoError(t, g.AddLambdaNode("tail", concatLambda("!"), WithOutputKey("tail")))
	require.NoError(t, g.AddPassthroughNode("join"))
	for _, edge := range [][2]string{{START, "tools"}, {START, "slow"}, {"slow", "tail"}, {"tail", "join"}, {"join", END}} {
		require.NoError(t, g.AddEdge(edge[0], edge[1]))
	}
	nodes := []string{"join"}
	transforms := 0
	if mode == "direct" {
		require.NoError(t, g.AddEdge("tools", "join"))
	} else {
		if mode == "transform" {
			require.NoError(t, g.AddLambdaNode("relay", TransformableLambda(func(_ context.Context, in *schema.StreamReader[map[string]any]) (*schema.StreamReader[map[string]any], error) {
				transforms++
				return in, nil
			})))
		} else {
			require.NoError(t, g.AddPassthroughNode("relay"))
			if mode == "selected" {
				nodes = append(nodes, "relay")
			}
		}
		require.NoError(t, g.AddLambdaNode("unused", InvokableLambda(func(context.Context, *schema.Message) (string, error) { return "", nil }), WithOutputKey("unused")))
		require.NoError(t, g.AddBranch(START, NewGraphMultiBranch(func(context.Context, *schema.Message) (map[string]bool, error) {
			return nil, nil
		}, map[string]bool{"unused": true})))
		require.NoError(t, g.AddEdge("unused", "relay"))
		require.NoError(t, g.AddEdge("tools", "relay"))
		require.NoError(t, g.AddEdge("relay", "join"))
	}
	r, err := g.Compile(ctx, WithAllPredecessorNodes(nodes...), WithCheckPointStore(newInMemoryStore()), interrupt)
	require.NoError(t, err)
	cp := WithCheckPointID("tool")
	input := schema.AssistantMessage("", []schema.ToolCall{{ID: "call", Function: schema.FunctionCall{Name: "work", Arguments: "{}"}}})
	_, err = r.Stream(ctx, input, cp)
	if mode == "transform" {
		require.ErrorContains(t, err, `cannot restore canceled tool "tools" through node "relay"`)
		require.Equal(t, 1, transforms)
		require.Len(t, calls, 1)
		return
	}
	_, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "%v", err)
	out, err := r.Stream(ctx, nil, cp)
	require.NoError(t, err)
	value, err := concatStreamReader(out)
	require.NoError(t, err)
	require.Equal(t, "ready!", value["tail"])
	require.Contains(t, value, "tools")
	require.Len(t, calls, 2)
}

func TestSelectiveJoinUnscheduledStream(t *testing.T) {
	ctx := context.Background()
	for _, stop := range []bool{true, false} {
		g := NewGraph[string, map[string]any]()
		reader, writer := schema.Pipe[string](1)
		require.NoError(t, g.AddLambdaNode("fast", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) { return reader, nil }), WithOutputKey("fast")))
		require.NoError(t, g.AddLambdaNode("slow", concatLambda("2")))
		require.NoError(t, g.AddLambdaNode("tail", concatLambda("3"), WithOutputKey("tail")))
		require.NoError(t, g.AddPassthroughNode("join"))
		require.NoError(t, g.AddPassthroughNode("after"))
		for _, edge := range [][2]string{{START, "fast"}, {START, "slow"}, {"slow", "tail"}, {"fast", "join"}, {"tail", "join"}, {"join", "after"}, {"after", END}} {
			require.NoError(t, g.AddEdge(edge[0], edge[1]))
		}
		if stop {
			require.NoError(t, g.AddLambdaNode("stop", concatLambda("4"), WithOutputKey("stop")))
			require.NoError(t, g.AddEdge("slow", "stop"))
			require.NoError(t, g.AddEdge("stop", END))
		}
		opts := []GraphCompileOption{WithAllPredecessorNodes("join")}
		if !stop {
			opts = append(opts, WithMaxRunSteps(2), WithInterruptBeforeNodes([]string{"after"}), WithCheckPointStore(newInMemoryStore()))
		}
		r, err := g.Compile(ctx, opts...)
		require.NoError(t, err)
		out, err := r.Stream(ctx, "a")
		if stop {
			require.NoError(t, err)
			out.Close()
		} else {
			require.ErrorIs(t, err, ErrExceedMaxSteps)
		}
		closed := writer.Send("unused", nil)
		writer.Close()
		require.True(t, closed, "stream left open for an unscheduled join")
	}
}

func TestSelectiveJoinInterruptAtStepLimit(t *testing.T) {
	ctx := context.Background()
	r, err := newSelectiveJoinGraph(t).Compile(ctx, WithAllPredecessorNodes("join"), WithMaxRunSteps(2),
		WithInterruptBeforeNodes([]string{"join"}), WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)
	cp := WithCheckPointID("last-step")
	_, err = r.Stream(ctx, "a", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, []string{"join"}, info.BeforeNodes)
	out, err := r.Stream(ctx, "", cp)
	require.NoError(t, err)
	got, err := concatStreamReader(out)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"fast": "a1", "tail": "a23"}, got)
}

func TestSelectiveJoinStreamMergeError(t *testing.T) {
	// A ready sibling can be read either before or after the failing join.
	for i := 0; i < 32; i++ {
		testSelectiveJoinStreamMergeError(t, i%2 == 0, i%4 >= 2)
	}
}

func testSelectiveJoinStreamMergeError(t *testing.T, endReady, interrupt bool) {
	t.Helper()
	ctx := context.Background()
	g := NewGraph[string, string]()
	reader, writer := schema.Pipe[string](1)
	defer writer.Close()
	side, sideWriter := schema.Pipe[string](1)
	defer sideWriter.Close()
	keyed, keyedWriter := schema.Pipe[string](1)
	defer keyedWriter.Close()
	require.NoError(t, g.AddLambdaNode("fast", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) { return reader, nil })))
	require.NoError(t, g.AddLambdaNode("side", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) { return side, nil })))
	require.NoError(t, g.AddLambdaNode("keyed", StreamableLambda(func(context.Context, string) (*schema.StreamReader[string], error) { return keyed, nil }), WithOutputKey("keyed")))
	require.NoError(t, g.AddLambdaNode("extra", concatLambda("3"), WithOutputKey("extra")))
	require.NoError(t, g.AddLambdaNode("valid", InvokableLambda(func(context.Context, map[string]any) (string, error) { return "", nil })))
	require.NoError(t, g.AddPassthroughNode("after"))
	require.NoError(t, g.AddLambdaNode("slow", concatLambda("2")))
	require.NoError(t, g.AddPassthroughNode("join"))
	if endReady {
		require.NoError(t, g.AddLambdaNode("stop", concatLambda("end")))
		require.NoError(t, g.AddEdge(START, "stop"))
		require.NoError(t, g.AddEdge("stop", END))
	}
	for _, edge := range [][2]string{
		{START, "fast"}, {START, "slow"}, {"fast", "join"}, {"slow", "join"}, {"join", END},
		{START, "side"}, {"side", "after"}, {"after", END},
		{START, "keyed"}, {START, "extra"}, {"keyed", "valid"}, {"extra", "valid"}, {"valid", END},
	} {
		require.NoError(t, g.AddEdge(edge[0], edge[1]))
	}
	opts := []GraphCompileOption{WithAllPredecessorNodes("join", "valid")}
	if interrupt {
		opts = append(opts, WithInterruptBeforeNodes([]string{"join"}))
	}
	r, err := g.Compile(ctx, opts...)
	require.NoError(t, err)
	_, err = r.Stream(ctx, "a")
	require.ErrorContains(t, err, "unsupported chunk type")
	require.True(t, writer.Send("unused", nil), "failed merge kept reader open")
	require.True(t, sideWriter.Send("unused", nil), "unscheduled sibling kept reader open")
	require.True(t, keyedWriter.Send("unused", nil), "sibling merge started reading before validation")
}

func TestSelectiveJoinSingleRunFanIn(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[map[string]string, map[string]string]()
	for _, key := range []string{"a", "b", "fast", "slow", "x", "y"} {
		require.NoError(t, g.AddLambdaNode(key, mapLambda(key, key)))
	}
	require.NoError(t, g.AddPassthroughNode("source"))
	require.NoError(t, g.AddPassthroughNode("delay"))
	var got []map[string]string
	require.NoError(t, g.AddLambdaNode("ordinary", InvokableLambda(func(_ context.Context, in map[string]string) (map[string]string, error) {
		got = append(got, in)
		return in, nil
	})))
	for _, edge := range [][2]string{{START, "a"}, {"a", "source"}, {"b", "source"}, {"source", "fast"}, {"source", "slow"},
		{"fast", "ordinary"}, {"slow", "delay"}, {"delay", "ordinary"}, {"ordinary", "x"}, {"ordinary", "y"}, {"x", END}, {"y", END}} {
		require.NoError(t, g.AddEdge(edge[0], edge[1]))
	}
	require.NoError(t, g.AddBranch(START, NewGraphMultiBranch(func(_ context.Context, in map[string]string) (map[string]bool, error) {
		if in["both"] != "" {
			return map[string]bool{"b": true}, nil
		}
		return nil, nil
	}, map[string]bool{"b": true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes(END))
	require.NoError(t, err)
	// Whether b is skipped or arrives alongside a, source runs only once.
	for _, in := range []map[string]string{{}, {"both": "yes"}} {
		got = nil
		_, err = r.Invoke(ctx, in)
		require.NoError(t, err)
		require.Equal(t, []map[string]string{{"fast": "fast"}, {"slow": "slow"}}, got)
	}
}

func TestSelectiveJoinLimitsUpstreamRuns(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[map[string]string, map[string]string]()
	for _, name := range []string{"a", "b", "fixed", "fast", "slow", "x", "y"} {
		require.NoError(t, g.AddLambdaNode(name, mapLambda(name, name)))
	}
	for _, name := range []string{"multi", "join", "later", "delay"} {
		require.NoError(t, g.AddPassthroughNode(name))
	}
	var got []map[string]string
	require.NoError(t, g.AddLambdaNode("ordinary", InvokableLambda(func(_ context.Context, in map[string]string) (map[string]string, error) {
		got = append(got, in)
		return in, nil
	})))
	// Even though multi runs twice, fixed can supply only one input to
	// join. The two paths from join can therefore each fire only once.
	for _, edge := range [][2]string{
		{START, "a"}, {"a", "multi"}, {START, "b"}, {"b", "later"}, {"later", "multi"},
		{START, "fixed"}, {"fixed", "join"}, {"multi", "join"},
		{"join", "fast"}, {"fast", "ordinary"}, {"join", "slow"}, {"slow", "delay"}, {"delay", "ordinary"},
		{"ordinary", "x"}, {"ordinary", "y"}, {"x", END}, {"y", END},
	} {
		require.NoError(t, g.AddEdge(edge[0], edge[1]))
	}
	r, err := g.Compile(ctx, WithAllPredecessorNodes("join", END))
	require.NoError(t, err)
	result, err := r.Invoke(ctx, map[string]string{})
	require.NoError(t, err)
	require.Equal(t, []map[string]string{{"fast": "fast"}, {"slow": "slow"}}, got)
	require.Equal(t, map[string]string{"x": "x", "y": "y"}, result)
}

func TestSelectiveJoinSkippedInnerLoop(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[map[string]string, map[string]string]()
	require.NoError(t, g.AddLambdaNode("a", mapLambda("a", "a")))
	require.NoError(t, g.AddLambdaNode("b", mapLambda("b", "b")))
	for _, key := range []string{"source", "delay", "inner", "outer"} {
		require.NoError(t, g.AddPassthroughNode(key))
	}
	for _, edge := range [][2]string{{START, "source"}, {"source", "outer"}, {"a", "inner"}, {"b", "delay"}, {"delay", "inner"}, {"inner", "outer"}} {
		require.NoError(t, g.AddEdge(edge[0], edge[1]))
	}
	// Both entrances are bypassed on odd batches. The third skip can
	// reach the inner join while the second batch is still in flight.
	round := 0
	require.NoError(t, g.AddBranch("source", NewGraphMultiBranch(func(context.Context, map[string]string) (map[string]bool, error) {
		round++
		selected := make(map[string]bool)
		if round < 4 {
			selected["source"] = true
		}
		if round%2 == 0 {
			selected["a"], selected["b"] = true, true
		}
		return selected, nil
	}, map[string]bool{"source": true, "a": true, "b": true})))
	require.NoError(t, g.AddBranch("inner", NewGraphMultiBranch(func(context.Context, map[string]string) (map[string]bool, error) {
		return nil, nil
	}, map[string]bool{"a": true, "b": true})))
	var got []map[string]string
	require.NoError(t, g.AddBranch("outer", NewGraphMultiBranch(func(_ context.Context, in map[string]string) (map[string]bool, error) {
		got = append(got, in)
		if len(got) == 4 {
			return map[string]bool{END: true}, nil
		}
		return nil, nil
	}, map[string]bool{END: true})))
	r, err := g.Compile(ctx, WithAllPredecessorNodes("inner", "outer"))
	require.NoError(t, err)
	_, err = r.Invoke(ctx, map[string]string{"keep": "yes"})
	require.NoError(t, err)
	skipped := map[string]string{"keep": "yes"}
	entered := map[string]string{"a": "a", "b": "b", "keep": "yes"}
	require.Equal(t, []map[string]string{skipped, entered, skipped, entered}, got)
}
