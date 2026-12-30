/*
 * Copyright 2026 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     https://www.apache.org/licenses/LICENSE-2.0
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
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/schema"
)

func approval(name string) *Lambda {
	return InvokableLambda(func(ctx context.Context, input string) (string, error) {
		if _, ok, saved := GetInterruptState[string](ctx); ok {
			input = saved
		}
		if target, _, reply := GetResumeContext[string](ctx); target {
			return input + reply, nil
		}
		return "", StatefulInterrupt(ctx, name, input)
	})
}

func approvalIDs(t *testing.T, err error, names ...string) map[string]string {
	t.Helper()
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected interrupt, got %v", err)
	ids := make(map[string]string)
	for _, point := range info.InterruptContexts {
		require.NotEmpty(t, point.ID)
		name, isString := point.Info.(string)
		require.True(t, isString, "unexpected interrupt: %+v", point)
		ids[name] = point.ID
	}
	require.Len(t, info.InterruptContexts, len(names), "waiting approvals: %v", ids)
	for _, name := range names {
		require.Contains(t, ids, name)
	}
	return ids
}

func TestLocalInterruptApprovals(t *testing.T) {
	t.Run("eager", func(t *testing.T) { testLocalInterruptApprovals(t) })
	t.Run("non-eager", func(t *testing.T) { testLocalInterruptApprovals(t, WithEagerExecutionDisabled()) })
}

func testLocalInterruptApprovals(t *testing.T, opts ...GraphCompileOption) {
	t.Helper()
	ctx := context.Background()
	var prepared, joined int
	wf := NewWorkflow[string, map[string]any]()
	wf.AddLambdaNode("A", approval("A")).AddInput(START)
	wf.AddLambdaNode("Prepare", InvokableLambda(func(_ context.Context, input string) (string, error) {
		prepared++
		return input + " prepared", nil
	})).AddInput(START)
	wf.AddLambdaNode("B", approval("B")).AddInput("Prepare")
	wf.AddLambdaNode("C", approval("C")).AddInput("Prepare")
	wf.AddLambdaNode("Join", InvokableLambda(func(_ context.Context, input map[string]any) (map[string]any, error) {
		joined++
		return input, nil
	})).AddInput("A", ToField("A")).AddInput("B", ToField("B")).AddInput("C", ToField("C"))
	wf.End().AddInput("Join")

	store := &approvalStore{inMemoryStore: newInMemoryStore()}
	r, err := wf.Compile(ctx, append(opts, WithLocalInterrupts(), WithCheckPointStore(store))...)
	require.NoError(t, err)
	cp := WithCheckPointID("approvals")
	_, err = r.Invoke(ctx, "request", cp)
	ids := approvalIDs(t, err, "A", "B", "C")
	require.Zero(t, joined)
	require.Equal(t, 1, store.writes)

	_, err = r.Invoke(ResumeWithData(ctx, ids["A"], "-a"), "", cp)
	ids = approvalIDs(t, err, "B", "C")
	require.Zero(t, joined)
	require.Equal(t, 2, store.writes)

	out, err := r.Invoke(BatchResumeWithData(ctx, map[string]any{ids["B"]: "-b", ids["C"]: "-c"}), "", cp)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"A": "request-a", "B": "request prepared-b", "C": "request prepared-c"}, out)
	require.Equal(t, 1, prepared)
	require.Equal(t, 1, joined)
	require.Equal(t, 2, store.writes)
}

func TestLocalInterruptGraph(t *testing.T) {
	ctx := context.Background()
	store := newInMemoryStore()
	g := NewGraph[string, map[string]any]()
	require.NoError(t, g.AddLambdaNode("A", approval("A"), WithOutputKey("A")))
	require.NoError(t, g.AddPassthroughNode("P"))
	require.NoError(t, g.AddLambdaNode("B", approval("B"), WithOutputKey("B")))
	require.NoError(t, g.AddEdge(START, "A"))
	require.NoError(t, g.AddEdge(START, "P"))
	require.NoError(t, g.AddEdge("P", "B"))
	require.NoError(t, g.AddEdge("A", END))
	require.NoError(t, g.AddEdge("B", END))
	opts := []GraphCompileOption{WithNodeTriggerMode(AllPredecessor), WithEagerExecutionDisabled(), WithCheckPointStore(store)}
	global, err := g.Compile(ctx, opts...)
	require.NoError(t, err)
	cp := WithCheckPointID("legacy")
	_, err = global.Invoke(ctx, "request", cp)
	ids := approvalIDs(t, err, "A")

	r, err := g.Compile(ctx, append(opts, WithLocalInterrupts())...)
	require.NoError(t, err)
	_, err = r.Invoke(ctx, "request")
	approvalIDs(t, err, "A", "B")

	// A checkpoint written in default mode still holds P's result for B.
	_, err = r.Invoke(Resume(ctx, ids["A"]), "", cp)
	ids = approvalIDs(t, err, "B")
	out, err := r.Invoke(Resume(ctx, ids["B"]), "", cp)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"A": "request", "B": "request"}, out)
}

func TestLocalInterruptLegacyReadySibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ready := make(chan struct{})
	store := WithCheckPointStore(newInMemoryStore())
	wf := NewWorkflow[string, string]()
	wf.AddLambdaNode("A", InvokableLambda(func(ctx context.Context, input string) (string, error) {
		if target, _, _ := GetResumeContext[any](ctx); !target {
			return "", StatefulInterrupt(ctx, "A", input)
		}
		select {
		case <-ready:
			_, _, saved := GetInterruptState[string](ctx)
			return saved, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})).AddInput(START)
	wf.AddPassthroughNode("prepare").AddInput(START)
	wf.AddLambdaNode("B", InvokableLambda(func(_ context.Context, input string) (string, error) {
		close(ready)
		return input, nil
	})).AddInput("prepare")
	wf.End().AddInput("A").AddDependency("B")
	legacy, err := wf.Compile(ctx, WithEagerExecutionDisabled(), store)
	require.NoError(t, err)
	cp := WithCheckPointID("legacy-sibling")
	_, err = legacy.Invoke(ctx, "request", cp)
	id := approvalIDs(t, err, "A")["A"]

	// B is already ready in a channel. Its breakpoint must precede both tasks.
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithInterruptBeforeNodes([]string{"B"}), store)
	require.NoError(t, err)
	_, err = r.Invoke(Resume(ctx, id), "", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected breakpoint, got %v", err)
	require.Equal(t, []string{"B"}, info.BeforeNodes)
	out, err := r.Invoke(Resume(ctx, id), "", cp)
	require.NoError(t, err)
	require.Equal(t, "request", out)
}

func TestLocalInterruptDefersEnd(t *testing.T) {
	ctx := context.Background()
	g := NewGraph[any, string]()
	require.NoError(t, g.AddLambdaNode("review", InvokableLambda(func(ctx context.Context, _ any) (string, error) {
		if resumed, _, _ := GetInterruptState[any](ctx); resumed {
			return "", nil
		}
		return "", Interrupt(ctx, "review")
	})))
	require.NoError(t, g.AddEdge(START, "review"))
	require.NoError(t, g.AddEdge(START, END))
	r, err := g.Compile(ctx, WithNodeTriggerMode(AllPredecessor), WithLocalInterrupts(), WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)

	cp := WithCheckPointID("valid")
	_, err = r.Invoke(ctx, "original", cp)
	approvalIDs(t, err, "review")
	out, err := r.Invoke(ctx, "replacement", cp)
	require.NoError(t, err)
	require.Equal(t, "original", out)

	// Even a failing runtime conversion on START -> END must wait for review.
	cp = WithCheckPointID("invalid")
	_, err = r.Invoke(ctx, 42, cp)
	approvalIDs(t, err, "review")
	_, err = r.Invoke(ctx, "replacement", cp)
	require.ErrorContains(t, err, "string")
}

func TestLocalInterruptAfterFinalNode(t *testing.T) {
	ctx := context.Background()
	interruptible, stop := WithGraphInterrupt(ctx)
	var runs int
	wf := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 1 }))
	wf.AddLambdaNode("finish", InvokableLambda(func(_ context.Context, input string) (string, error) {
		runs++
		return input + "!", nil
	}), WithStatePostHandler(func(_ context.Context, input string, _ int) (string, error) {
		stop()
		return input, nil
	})).AddInput(START)
	wf.End().AddInput("finish")
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithCheckPointStore(newInMemoryStore()),
		WithInterruptAfterNodes([]string{"finish"}))
	require.NoError(t, err)

	cp := WithCheckPointID("after-final")
	_, err = r.Invoke(interruptible, "original", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected breakpoint, got %v", err)
	require.Equal(t, []string{"finish"}, info.AfterNodes)
	// The checkpoint contains a ready END and no tasks to submit.
	resuming, pause := WithGraphInterrupt(ctx)
	_, err = r.Invoke(resuming, "", cp, WithStateModifier(func(context.Context, NodePath, any) error {
		pause()
		return nil
	}))
	_, ok = ExtractInterruptInfo(err)
	require.True(t, ok, "expected a stop before END, got %v", err)
	out, err := r.Invoke(ctx, "replacement", cp)
	require.NoError(t, err)
	require.Equal(t, "original!", out)
	require.Equal(t, 1, runs)
}

func TestLocalInterruptRequiresDAG(t *testing.T) {
	ctx := context.Background()
	_, err := NewChain[string, string]().AppendPassthrough().Compile(ctx, WithLocalInterrupts())
	require.ErrorContains(t, err, "WithLocalInterrupts")

	for _, mode := range []NodeTriggerMode{"", AnyPredecessor, "unknown"} {
		g := NewGraph[string, string]()
		require.NoError(t, g.AddEdge(START, END))
		_, err = g.Compile(ctx, WithNodeTriggerMode(mode), WithLocalInterrupts())
		require.ErrorContains(t, err, "WithLocalInterrupts")
	}
}

func TestLocalInterruptRequiresInvoke(t *testing.T) {
	ctx := context.Background()
	var initialized, executed int
	wf := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int {
		initialized++
		return 0
	}))
	wf.AddLambdaNode("stream", StreamableLambda(func(_ context.Context, input string) (*schema.StreamReader[string], error) {
		executed++
		return schema.StreamReaderFromArray([]string{input, "!"}), nil
	})).AddInput(START)
	wf.End().AddInput("stream")
	store := &approvalStore{inMemoryStore: newInMemoryStore()}
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithCheckPointStore(store))
	require.NoError(t, err)
	cp := WithCheckPointID("unsupported")
	_, err = r.Stream(ctx, "input", cp)
	require.ErrorContains(t, err, "Invoke")
	input := schema.StreamReaderFromArray([]string{"untouched"})
	defer input.Close()
	_, err = r.Collect(ctx, input, cp)
	require.ErrorContains(t, err, "Invoke")
	_, err = r.Transform(ctx, input, cp)
	require.ErrorContains(t, err, "Invoke")
	value, err := input.Recv()
	require.NoError(t, err)
	require.Equal(t, "untouched", value)
	require.Zero(t, initialized)
	require.Zero(t, executed)
	require.Zero(t, store.writes)

	out, err := r.Invoke(ctx, "input")
	require.NoError(t, err)
	require.Equal(t, "input!", out)
	require.Equal(t, 1, initialized)
	require.Equal(t, 1, executed)
}

func TestLocalInterruptKeepsSchedulingEagerly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	wf := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	// The pre-handler interrupts synchronously, before the other tasks start.
	wf.AddLambdaNode("A", approval("unexpected"), WithStatePreHandler(func(ctx context.Context, _ string, _ int) (string, error) {
		return "", Interrupt(ctx, "A")
	})).AddInput(START)
	wf.AddLambdaNode("slow", InvokableLambda(func(ctx context.Context, _ string) (string, error) {
		select {
		case <-started:
			return "", Interrupt(ctx, "slow")
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})).AddInput(START)
	wf.AddPassthroughNode("fast").AddInput(START)
	wf.AddLambdaNode("downstream", InvokableLambda(func(ctx context.Context, input string) (string, error) {
		close(started)
		return input, nil
	})).AddInput("fast")
	wf.End().AddInput("downstream")
	r, err := wf.Compile(ctx, WithLocalInterrupts())
	require.NoError(t, err)
	_, err = r.Invoke(ctx, "request")
	approvalIDs(t, err, "A", "slow")
}

func TestLocalInterruptScope(t *testing.T) {
	for _, tc := range []struct {
		name          string
		parent, child bool
		waiting       []string
	}{
		{"parent only", true, false, []string{"A", "C"}},
		{"child only", false, true, []string{"A", "B"}},
		{"both", true, true, []string{"A", "B", "C"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := func(local bool) []GraphCompileOption {
				options := []GraphCompileOption{WithEagerExecutionDisabled()}
				if local {
					options = append(options, WithLocalInterrupts())
				}
				return options
			}
			ctx := context.Background()
			child := NewWorkflow[string, string]()
			child.AddLambdaNode("A", approval("A")).AddInput(START)
			child.AddPassthroughNode("prepare").AddInput(START)
			child.AddLambdaNode("B", approval("B")).AddInput("prepare")
			child.End().AddInput("A").AddDependency("B")

			parent := NewWorkflow[string, string]()
			parent.AddGraphNode("child", child, WithGraphCompileOptions(opts(tc.child)...)).AddInput(START)
			parent.AddPassthroughNode("prepare").AddInput(START)
			parent.AddLambdaNode("C", approval("C")).AddInput("prepare")
			parent.End().AddInput("child").AddDependency("C")
			r, err := parent.Compile(ctx, opts(tc.parent)...)
			require.NoError(t, err)
			_, err = r.Invoke(ctx, "request")
			approvalIDs(t, err, tc.waiting...)
		})
	}
}

func TestLocalInterruptDrainsAtBreakpoint(t *testing.T) {
	t.Run("late interrupt", func(t *testing.T) { testLocalInterruptDrain(t, nil) })
	t.Run("late error", func(t *testing.T) { testLocalInterruptDrain(t, errors.New("late failure")) })
}

func testLocalInterruptDrain(t *testing.T, lateErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	wf := NewWorkflow[string, map[string]any](WithGenLocalState(func(context.Context) int { return 0 }))
	wf.AddLambdaNode("first", InvokableLambda(func(_ context.Context, input string) (string, error) {
		return input + "-first", nil
	}), WithStatePostHandler(func(_ context.Context, input string, _ int) (string, error) {
		close(release)
		return input, nil
	})).AddInput(START)
	// Both siblings finish only after the first result has been collected.
	wf.AddLambdaNode("late", InvokableLambda(func(ctx context.Context, input string) (string, error) {
		select {
		case <-release:
			return input + "-late", lateErr
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})).AddInput(START)
	wf.AddLambdaNode("review", InvokableLambda(func(ctx context.Context, _ string) (string, error) {
		if target, _, _ := GetResumeContext[any](ctx); target {
			return "approved", nil
		}
		select {
		case <-release:
			return "", Interrupt(ctx, "review")
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})).AddInput(START)
	pending := func(_ context.Context, input string) (string, error) { return input, nil }
	wf.AddLambdaNode("earlyPending", InvokableLambda(pending)).AddInput("first")
	wf.AddLambdaNode("latePending", InvokableLambda(pending)).AddInput("late")
	wf.End().AddInput("earlyPending", ToField("early")).AddInput("latePending", ToField("late")).AddInput("review", ToField("review"))
	store := &approvalStore{inMemoryStore: newInMemoryStore()}
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithCheckPointStore(store),
		WithInterruptBeforeNodes([]string{"earlyPending", "latePending"}))
	require.NoError(t, err)
	cp := WithCheckPointID("drain")
	_, err = r.Invoke(ctx, "request", cp)
	if lateErr != nil {
		require.ErrorIs(t, err, lateErr)
		require.Zero(t, store.writes)
		return
	}
	ids := approvalIDs(t, err, "review")
	info, _ := ExtractInterruptInfo(err)
	require.ElementsMatch(t, []string{"earlyPending", "latePending"}, info.BeforeNodes)
	out, err := r.Invoke(Resume(ctx, ids["review"]), "", cp)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"early": "request-first", "late": "request-late", "review": "approved"}, out)
}

func TestLocalInterruptWithBreakpoints(t *testing.T) {
	ctx := context.Background()
	var setup, pre, sent int
	child := NewWorkflow[string, string]()
	child.AddLambdaNode("setup", InvokableLambda(func(_ context.Context, input string) (string, error) {
		setup++
		return input + "-setup", nil
	})).AddInput(START)
	child.AddLambdaNode("review", approval("review")).AddInput("setup")
	child.End().AddInput("review")

	wf := NewWorkflow[string, map[string]any](WithGenLocalState(func(context.Context) int { return 0 }))
	wf.AddGraphNode("child", child, WithStatePreHandler(func(_ context.Context, input string, _ int) (string, error) {
		pre++
		return input + "-pre", nil
	})).AddInput(START)
	wf.AddLambdaNode("other", approval("other")).AddInput(START)
	wf.AddPassthroughNode("prepare").AddInput(START)
	wf.AddLambdaNode("build", InvokableLambda(func(_ context.Context, input string) (string, error) {
		return input + "-built", nil
	})).AddInput("prepare")
	wf.AddLambdaNode("send", InvokableLambda(func(_ context.Context, input string) (string, error) {
		sent++
		return input, nil
	})).AddInput("build")
	wf.End().AddInput("child", ToField("child")).AddInput("other", ToField("other")).AddInput("send", ToField("send"))
	store := &approvalStore{inMemoryStore: newInMemoryStore()}
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithEagerExecutionDisabled(), WithCheckPointStore(store),
		WithInterruptAfterNodes([]string{"build"}), WithInterruptBeforeNodes([]string{"send"}))
	require.NoError(t, err)

	cp := WithCheckPointID("stopped")
	_, err = r.Invoke(ctx, "request", cp)
	ids := approvalIDs(t, err, "review", "other")
	info, _ := ExtractInterruptInfo(err)
	require.Contains(t, info.SubGraphs, "child")
	require.Equal(t, []string{"send"}, info.BeforeNodes)
	require.Equal(t, []string{"build"}, info.AfterNodes)
	require.Zero(t, sent)

	// Stopping during Get must copy the pending input, both wait IDs and the
	// nested checkpoint without running the child's pre-handler again.
	resuming, stop := WithGraphInterrupt(ctx)
	store.afterGet = func() { stop() }
	_, err = r.Invoke(resuming, "replacement", cp, WithWriteToCheckPointID("paused"))
	store.afterGet = nil
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected interrupt, got %v", err)
	require.Zero(t, sent)
	require.Contains(t, info.SubGraphs, "child")
	require.Contains(t, info.RerunNodes, "other")
	cp = WithCheckPointID("paused")

	_, err = r.Invoke(ResumeWithData(ctx, ids["other"], "-ok"), "", cp)
	ids = approvalIDs(t, err, "review")
	require.Equal(t, 1, sent)
	out, err := r.Invoke(ResumeWithData(ctx, ids["review"], "-ok"), "", cp)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"child": "request-pre-setup-ok", "other": "request-ok", "send": "request-built"}, out)
	require.Equal(t, 1, setup)
	require.Equal(t, 1, pre)
	require.Equal(t, 1, sent)
}

func TestLocalInterruptNestedBreakpoints(t *testing.T) {
	ctx := context.Background()
	leaf := NewWorkflow[string, string]()
	leaf.AddPassthroughNode("gate").AddInput(START)
	leaf.AddLambdaNode("review", approval("review")).AddInput(START)
	leaf.End().AddInput("gate").AddDependency("review")
	child := NewWorkflow[string, string]()
	child.AddGraphNode("leaf", leaf, WithGraphCompileOptions(WithLocalInterrupts(), WithEagerExecutionDisabled(),
		WithInterruptBeforeNodes([]string{"gate"}), WithInterruptAfterNodes([]string{"gate"}))).AddInput(START)
	child.End().AddInput("leaf")

	var sent, published int
	parent := NewWorkflow[string, string]()
	parent.AddGraphNode("child", child).AddInput(START)
	parent.AddPassthroughNode("prepare").AddInput(START)
	parent.AddLambdaNode("send", InvokableLambda(func(_ context.Context, input string) (string, error) {
		sent++
		return input + "-sent", nil
	})).AddInput("prepare")
	parent.AddLambdaNode("publish", InvokableLambda(func(_ context.Context, input string) (string, error) {
		published++
		return input + "-published", nil
	})).AddInput("send")
	parent.End().AddInput("publish").AddDependency("child")
	r, err := parent.Compile(ctx, WithLocalInterrupts(), WithEagerExecutionDisabled(), WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)

	cp := WithCheckPointID("nested-breakpoints")
	_, err = r.Invoke(ctx, "original", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected breakpoint, got %v", err)
	require.Empty(t, info.BeforeNodes)
	require.Equal(t, []string{"gate"}, info.SubGraphs["child"].SubGraphs["leaf"].BeforeNodes)
	require.Zero(t, sent)

	// The second breakpoint coincides with an approval in the same subgraph.
	_, err = r.Invoke(ctx, "", cp)
	ids := approvalIDs(t, err, "review")
	info, _ = ExtractInterruptInfo(err)
	require.Empty(t, info.AfterNodes)
	require.Equal(t, []string{"gate"}, info.SubGraphs["child"].SubGraphs["leaf"].AfterNodes)
	require.Equal(t, 1, sent)
	require.Zero(t, published)

	out, err := r.Invoke(Resume(ctx, ids["review"]), "", cp)
	require.NoError(t, err)
	require.Equal(t, "original-sent-published", out)
	require.Equal(t, 1, sent)
	require.Equal(t, 1, published)
}

func TestLocalInterruptAtStartBranch(t *testing.T) {
	ctx := context.Background()
	interruptible, stop := WithGraphInterrupt(ctx)
	var prepared, sent int
	g := NewGraph[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	require.NoError(t, g.AddLambdaNode("send", InvokableLambda(func(_ context.Context, input string) (string, error) {
		sent++
		return input + "-sent", nil
	}), WithStatePreHandler(func(_ context.Context, input string, _ int) (string, error) {
		prepared++
		return input + "-prepared", nil
	})))
	require.NoError(t, g.AddBranch(START, NewGraphBranch(func(context.Context, string) (string, error) {
		stop()
		return "send", nil
	}, map[string]bool{"send": true})))
	require.NoError(t, g.AddEdge("send", END))
	r, err := g.Compile(ctx, WithNodeTriggerMode(AllPredecessor), WithLocalInterrupts(), WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)

	cp := WithCheckPointID("start")
	_, err = r.Invoke(interruptible, "request", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected interrupt, got %v", err)
	require.Empty(t, info.AfterNodes)
	require.Zero(t, prepared)
	require.Zero(t, sent)
	out, err := r.Invoke(ctx, "replacement", cp)
	require.NoError(t, err)
	require.Equal(t, "request-prepared-sent", out)
	require.Equal(t, 1, prepared)
	require.Equal(t, 1, sent)
}

func TestLocalInterruptWithGraphInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []GraphInterruptOption
		runs int32
	}{
		{"graceful", nil, 1},
		{"within deadline", []GraphInterruptOption{WithGraphInterruptTimeout(time.Minute)}, 1},
		{"immediate", []GraphInterruptOption{WithGraphInterruptTimeout(0)}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			interruptible, stop := WithGraphInterrupt(ctx)
			var runs int32
			var sent int
			wf := NewWorkflow[string, string]()
			wf.AddLambdaNode("A", approval("A")).AddInput(START)
			wf.AddPassthroughNode("prepare").AddInput(START)
			wf.AddLambdaNode("build", InvokableLambda(func(_ context.Context, input string) (string, error) {
				if atomic.AddInt32(&runs, 1) == 1 {
					stop(tc.opts...)
				}
				return input + "-built", nil
			})).AddInput("prepare")
			wf.AddLambdaNode("send", InvokableLambda(func(_ context.Context, input string) (string, error) {
				sent++
				return input, nil
			})).AddInput("build")
			wf.End().AddInput("send")

			// The parent is already waiting for an independent approval when
			// the child stops. Even an immediate stop must retain both waits.
			parent := NewWorkflow[string, string]()
			parent.AddLambdaNode("outer", approval("outer")).AddInput(START)
			parent.AddPassthroughNode("startChild").AddInput(START)
			parent.AddGraphNode("child", wf, WithGraphCompileOptions(WithLocalInterrupts(), WithEagerExecutionDisabled())).AddInput("startChild")
			parent.End().AddInput("child").AddDependency("outer")
			r, err := parent.Compile(ctx, WithLocalInterrupts(), WithEagerExecutionDisabled(), WithCheckPointStore(newInMemoryStore()))
			require.NoError(t, err)
			cp := WithCheckPointID("external")
			_, err = r.Invoke(interruptible, "request", cp)
			ids := approvalIDs(t, err, "A", "outer")
			require.Zero(t, sent)
			out, err := r.Invoke(Resume(ctx, ids["A"], ids["outer"]), "", cp)
			require.NoError(t, err)
			require.Equal(t, "request-built", out)
			require.Equal(t, tc.runs, atomic.LoadInt32(&runs))
			require.Equal(t, 1, sent)
		})
	}
}

func TestLocalInterruptTimeoutDuringResume(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []GraphInterruptOption
		want string
	}{
		{"immediate", []GraphInterruptOption{WithGraphInterruptTimeout(0)}, "request-approved"},
		{"graceful", nil, "request-updated-approved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			resuming, stop := WithGraphInterrupt(ctx)
			wf := NewWorkflow[string, string]()
			wf.AddLambdaNode("review", InvokableLambda(func(ctx context.Context, input string) (string, error) {
				if _, ok, saved := GetInterruptState[*string](ctx); ok {
					if target, _, reply := GetResumeContext[string](ctx); target {
						return *saved + reply, nil
					}
					// Only a graceful stop waits for this updated state.
					*saved += "-updated"
					input = *saved
					stop(tc.opts...)
				}
				return "", StatefulInterrupt(ctx, "review", &input)
			})).AddInput(START)
			wf.End().AddInput("review")
			r, err := wf.Compile(ctx, WithLocalInterrupts(), WithCheckPointStore(newInMemoryStore()))
			require.NoError(t, err)
			cp := WithCheckPointID("timeout")
			_, err = r.Invoke(ctx, "request", cp)
			id := approvalIDs(t, err, "review")["review"]

			_, err = r.Invoke(resuming, "", cp)
			info, ok := ExtractInterruptInfo(err)
			require.True(t, ok, "expected global stop, got %v", err)
			require.Equal(t, []string{"review"}, info.RerunNodes)
			if tc.opts == nil {
				id = approvalIDs(t, err, "review")["review"]
			}
			out, err := r.Invoke(ResumeWithData(ctx, id, "-approved"), "", cp)
			require.NoError(t, err)
			require.Equal(t, tc.want, out)
		})
	}
}

func TestLocalInterruptNestedCheckpointSerializer(t *testing.T) {
	ctx := context.Background()
	resuming, stop := WithGraphInterrupt(ctx)
	leaf := NewWorkflow[string, string]()
	leaf.AddLambdaNode("review", InvokableLambda(func(ctx context.Context, _ string) (string, error) {
		// Gob can round-trip NaN, but the default JSON serializer cannot.
		if _, ok, saved := GetInterruptState[float64](ctx); ok && math.IsNaN(saved) {
			if target, _, reply := GetResumeContext[string](ctx); target {
				return reply, nil
			}
			stop(WithGraphInterruptTimeout(0))
		}
		return "", StatefulInterrupt(ctx, "review", math.NaN())
	})).AddInput(START)
	leaf.End().AddInput("review")

	middle := NewWorkflow[string, string]()
	middle.AddGraphNode("leaf", leaf, WithGraphCompileOptions(WithLocalInterrupts())).AddInput(START)
	middle.End().AddInput("leaf")
	root := NewWorkflow[string, string]()
	root.AddGraphNode("middle", middle).AddInput(START)
	root.End().AddInput("middle")
	r, err := root.Compile(ctx, WithCheckPointStore(newInMemoryStore()), WithSerializer(&checkpointGobSerializer{}))
	require.NoError(t, err)
	cp := WithCheckPointID("nested-gob")
	_, err = r.Invoke(ctx, "request", cp)
	id := approvalIDs(t, err, "review")["review"]

	_, err = r.Invoke(resuming, "", cp)
	info, ok := ExtractInterruptInfo(err)
	require.True(t, ok, "expected global stop, got %v", err)
	require.Contains(t, info.SubGraphs["middle"].SubGraphs["leaf"].RerunNodes, "review")
	out, err := r.Invoke(ResumeWithData(ctx, id, "approved"), "", cp)
	require.NoError(t, err)
	require.Equal(t, "approved", out)
}

// A serializer can reuse its output buffer between calls.
type scratchGobSerializer struct {
	checkpointGobSerializer
	scratch []byte
}

func (s *scratchGobSerializer) Marshal(v any) ([]byte, error) {
	data, err := s.checkpointGobSerializer.Marshal(v)
	if err != nil {
		return nil, err
	}
	s.scratch = append(s.scratch[:0], data...)
	return s.scratch, nil
}

func TestLocalInterruptPreservesSourceCheckpoint(t *testing.T) {
	ctx := context.Background()
	store := &approvalStore{inMemoryStore: newInMemoryStore()}
	wf := NewWorkflow[string, string]()
	wf.AddLambdaNode("review", approval("review")).AddInput(START)
	wf.End().AddInput("review")
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithCheckPointStore(store), WithSerializer(&scratchGobSerializer{}))
	require.NoError(t, err)
	cp := WithCheckPointID("source")
	_, err = r.Invoke(ctx, "request", cp)
	id := approvalIDs(t, err, "review")["review"]

	// Taking an in-memory snapshot on resume must not modify the saved checkpoint.
	resuming, _ := WithGraphInterrupt(ResumeWithData(ctx, id, "-one"))
	out, err := r.Invoke(resuming, "", cp)
	require.NoError(t, err)
	require.Equal(t, "request-one", out)
	require.Equal(t, 1, store.writes)
	out, err = r.Invoke(ResumeWithData(ctx, id, "-two"), "", cp)
	require.NoError(t, err)
	require.Equal(t, "request-two", out)
}

func TestLocalInterruptSiblingSnapshots(t *testing.T) {
	root := newCheckPointer(nil, nil, nil, &scratchGobSerializer{})
	ctx := setCheckPointToCtx(context.Background(), &checkpoint{}, root.serializer)
	child := newCheckPointer(nil, nil, nil, nil)
	type snapshot struct {
		node string
		data []byte
		err  error
	}
	saved := make(chan snapshot, 2)
	for _, node := range []string{"A", "B"} {
		go func(node string) {
			data, err := child.snapshotSerializer(ctx).Marshal(&checkpoint{RerunNodes: []string{node}})
			saved <- snapshot{node, data, err}
		}(node)
	}
	// Both snapshots must survive the last write to the shared buffer.
	first, second := <-saved, <-saved
	for _, s := range []snapshot{first, second} {
		require.NoError(t, s.err)
		var original checkpoint
		require.NoError(t, child.snapshotSerializer(ctx).Unmarshal(s.data, &original))
		require.Equal(t, []string{s.node}, original.RerunNodes)
	}
}

func TestLocalInterruptContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wf := NewWorkflow[string, string]()
	wf.AddLambdaNode("A", approval("A")).AddInput(START)
	wf.AddPassthroughNode("prepare").AddInput(START)
	wf.AddLambdaNode("stop", InvokableLambda(func(_ context.Context, input string) (string, error) {
		cancel()
		return input, nil
	})).AddInput("prepare")
	wf.End().AddInput("stop")
	store := &approvalStore{inMemoryStore: newInMemoryStore()}
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithEagerExecutionDisabled(), WithCheckPointStore(store),
		WithInterruptAfterNodes([]string{"stop"}))
	require.NoError(t, err)
	_, err = r.Invoke(ctx, "request", WithCheckPointID("canceled"))
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, store.writes)
}

func TestLocalInterruptDuringPostHandler(t *testing.T) {
	ctx := context.Background()
	interruptible, stop := WithGraphInterrupt(ctx)
	var sent int
	wf := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
	wf.AddLambdaNode("review", approval("review")).AddInput(START)
	wf.AddPassthroughNode("prepare").AddInput(START)
	wf.AddLambdaNode("build", InvokableLambda(func(_ context.Context, input string) (string, error) {
		return input + "-built", nil
	}), WithStatePostHandler(func(_ context.Context, input string, _ int) (string, error) {
		stop()
		return input + "-post", nil
	})).AddInput("prepare")
	wf.AddLambdaNode("send", InvokableLambda(func(_ context.Context, input string) (string, error) {
		sent++
		return input, nil
	})).AddInput("build")
	wf.End().AddInput("send")
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithEagerExecutionDisabled(), WithCheckPointStore(newInMemoryStore()))
	require.NoError(t, err)
	cp := WithCheckPointID("post")
	_, err = r.Invoke(interruptible, "request", cp)
	ids := approvalIDs(t, err, "review")
	require.Zero(t, sent)
	out, err := r.Invoke(Resume(ctx, ids["review"]), "", cp)
	require.NoError(t, err)
	require.Equal(t, "request-built-post", out)
	require.Equal(t, 1, sent)
}

type approvalStore struct {
	*inMemoryStore
	writes   int
	err      error
	afterGet func()
	afterSet func()
}

func (s *approvalStore) Get(ctx context.Context, id string) ([]byte, bool, error) {
	if s.afterGet != nil {
		defer s.afterGet()
	}
	return s.inMemoryStore.Get(ctx, id)
}

func (s *approvalStore) Set(ctx context.Context, id string, data []byte) error {
	s.writes++
	if s.err != nil {
		return s.err
	}
	if s.afterSet != nil {
		defer s.afterSet()
	}
	return s.inMemoryStore.Set(ctx, id, data)
}

func TestLocalInterruptCanceledDuringSave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &approvalStore{inMemoryStore: newInMemoryStore(), afterSet: cancel}
	wf := NewWorkflow[string, string]()
	wf.AddPassthroughNode("send").AddInput(START)
	wf.End().AddInput("send")
	r, err := wf.Compile(ctx, WithLocalInterrupts(), WithCheckPointStore(store), WithInterruptBeforeNodes([]string{"send"}))
	require.NoError(t, err)

	cp := WithCheckPointID("cancel-during-save")
	_, err = r.Invoke(ctx, "original", cp)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, store.writes)

	// Set succeeded before returning control. The saved input is still usable.
	out, err := r.Invoke(context.Background(), "replacement", cp)
	require.NoError(t, err)
	require.Equal(t, "original", out)
	require.Equal(t, 1, store.writes)
}

func TestLocalInterruptErrors(t *testing.T) {
	ctx := context.Background()
	failure := errors.New("independent failure")
	for _, tc := range []struct {
		name             string
		node, post, save error
	}{
		{"node", failure, nil, nil},
		{"post-handler", nil, failure, nil},
		{"checkpoint", nil, nil, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := NewWorkflow[string, string](WithGenLocalState(func(context.Context) int { return 0 }))
			wf.AddLambdaNode("A", approval("A")).AddInput(START)
			wf.AddPassthroughNode("prepare").AddInput(START)
			wf.AddLambdaNode("work", InvokableLambda(func(_ context.Context, input string) (string, error) {
				return input, tc.node
			}), WithStatePostHandler(func(_ context.Context, input string, _ int) (string, error) {
				return input, tc.post
			})).AddInput("prepare")
			wf.End().AddInput("work")
			store := &approvalStore{inMemoryStore: newInMemoryStore(), err: tc.save}
			r, err := wf.Compile(ctx, WithLocalInterrupts(), WithEagerExecutionDisabled(), WithCheckPointStore(store))
			require.NoError(t, err)
			_, err = r.Invoke(ctx, "request", WithCheckPointID("fail"))
			require.ErrorIs(t, err, failure)
			if tc.save == nil {
				require.Zero(t, store.writes)
			} else {
				require.Equal(t, 1, store.writes)
			}
		})
	}
}
