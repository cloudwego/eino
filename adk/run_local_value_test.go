/*
 * Copyright 2025 CloudWeGo Authors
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

package adk

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

type unregisteredUpdateValue struct {
	Data string
}

type runLocalBarrier struct {
	mu      sync.Mutex
	arrived int
	total   int
	release chan struct{}
}

func newRunLocalBarrier(total int) *runLocalBarrier {
	return &runLocalBarrier{
		total:   total,
		release: make(chan struct{}),
	}
}

func (b *runLocalBarrier) Wait() {
	b.mu.Lock()
	b.arrived++
	if b.arrived == b.total {
		close(b.release)
	}
	b.mu.Unlock()
	<-b.release
}

type runLocalTestModel[M MessageType] struct {
	callCount int32
	generate  func(call int32) (M, error)
}

func (m *runLocalTestModel[M]) Generate(_ context.Context, _ []M, _ ...model.Option) (M, error) {
	return m.generate(atomic.AddInt32(&m.callCount, 1))
}

func (m *runLocalTestModel[M]) Stream(ctx context.Context, in []M, opts ...model.Option) (*schema.StreamReader[M], error) {
	msg, err := m.Generate(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]M{msg}), nil
}

func newRunLocalFinalModel[M MessageType]() *runLocalTestModel[M] {
	return &runLocalTestModel[M]{
		generate: func(_ int32) (M, error) {
			return newRunLocalFinalMessage[M](), nil
		},
	}
}

func newRunLocalFinalMessage[M MessageType]() M {
	var zero M
	if _, ok := any(zero).(*schema.Message); ok {
		return any(schema.AssistantMessage("done", nil)).(M)
	}
	return any(&schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.AssistantGenText{Text: "done"}),
		},
	}).(M)
}

func newRunLocalAgentInput[M MessageType](content string) *TypedAgentInput[M] {
	var zero M
	var msg M
	if _, ok := any(zero).(*schema.Message); ok {
		msg = any(schema.UserMessage(content)).(M)
	} else {
		msg = any(schema.UserAgenticMessage(content)).(M)
	}
	return &TypedAgentInput[M]{Messages: []M{msg}}
}

func runTypedAgent[M MessageType](t *testing.T, agent *TypedChatModelAgent[M], ctx context.Context, input *TypedAgentInput[M]) {
	t.Helper()
	iter := agent.Run(ctx, input)
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		require.NoError(t, ev.Err)
	}
}

type runLocalBeforeModelHook[M MessageType] struct {
	*TypedBaseChatModelAgentMiddleware[M]
	fn func(context.Context) error
}

func (h *runLocalBeforeModelHook[M]) BeforeModelRewriteState(ctx context.Context, state *TypedChatModelAgentState[M], _ *TypedModelContext[M]) (context.Context, *TypedChatModelAgentState[M], error) {
	if err := h.fn(ctx); err != nil {
		return ctx, state, err
	}
	return ctx, state, nil
}

func runInLocalValueState[M MessageType](t *testing.T, fn func(context.Context) error) {
	t.Helper()
	agent, err := NewTypedChatModelAgent(context.Background(), &TypedChatModelAgentConfig[M]{
		Name:        "run-local-test",
		Description: "run-local-test",
		Model:       newRunLocalFinalModel[M](),
		Handlers: []TypedChatModelAgentMiddleware[M]{
			&runLocalBeforeModelHook[M]{
				TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[M]{},
				fn:                                fn,
			},
		},
	})
	require.NoError(t, err)
	runTypedAgent(t, agent, context.Background(), newRunLocalAgentInput[M]("test"))
}

func checkRunLocalValue(ctx context.Context, key string, want any, wantFound bool) error {
	got, found, err := GetRunLocalValue(ctx, key)
	if err != nil {
		return fmt.Errorf("get %q: %w", key, err)
	}
	if found != wantFound {
		return fmt.Errorf("get %q: found = %v, want %v", key, found, wantFound)
	}
	if got != want {
		return fmt.Errorf("get %q: value = %#v, want %#v", key, got, want)
	}
	return nil
}

func TestUpdateRunLocalValue(t *testing.T) {
	t.Run("Message", func(t *testing.T) {
		testUpdateRunLocalValueSemantics[*schema.Message](t)
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		testUpdateRunLocalValueSemantics[*schema.AgenticMessage](t)
	})
	t.Run("OutsideAgentContext", func(t *testing.T) {
		called := false
		err := UpdateRunLocalValue(context.Background(), "key", func(_ any, _ bool) (any, error) {
			called = true
			return "value", nil
		})
		require.Error(t, err)
		require.False(t, called)
		require.Contains(t, err.Error(), "UpdateRunLocalValue failed")
		require.Contains(t, err.Error(), "ChatModelAgent Run() or Resume()")
	})
}

func testUpdateRunLocalValueSemantics[M MessageType](t *testing.T) {
	t.Helper()
	runInLocalValueState[M](t, func(ctx context.Context) error {
		const key = "counter"

		if err := checkRunLocalValue(ctx, key, nil, false); err != nil {
			return err
		}

		var oldValue any
		var oldFound bool
		err := UpdateRunLocalValue(ctx, key, func(old any, found bool) (any, error) {
			oldValue, oldFound = old, found
			return 10, nil
		})
		if err != nil {
			return fmt.Errorf("update missing key: %w", err)
		}
		if oldFound || oldValue != nil {
			return fmt.Errorf("update missing key: callback got (%#v, %v), want (nil, false)", oldValue, oldFound)
		}
		if err := checkRunLocalValue(ctx, key, 10, true); err != nil {
			return err
		}

		err = UpdateRunLocalValue(ctx, key, func(old any, found bool) (any, error) {
			if !found || old != 10 {
				return nil, fmt.Errorf("callback got (%#v, %v), want (10, true)", old, found)
			}
			return old.(int) + 5, nil
		})
		if err != nil {
			return fmt.Errorf("update existing key: %w", err)
		}
		if err := checkRunLocalValue(ctx, key, 15, true); err != nil {
			return err
		}

		sentinel := errors.New("callback failed")
		err = UpdateRunLocalValue(ctx, key, func(old any, found bool) (any, error) {
			if !found || old != 15 {
				return nil, fmt.Errorf("callback got (%#v, %v), want (15, true)", old, found)
			}
			return 99, sentinel
		})
		if !errors.Is(err, sentinel) {
			return fmt.Errorf("callback error = %v, want errors.Is(_, sentinel)", err)
		}
		if err := checkRunLocalValue(ctx, key, 15, true); err != nil {
			return fmt.Errorf("value changed after callback error: %w", err)
		}

		err = UpdateRunLocalValue(ctx, key, func(any, bool) (any, error) {
			return unregisteredUpdateValue{Data: "x"}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "not gob-serializable") {
			return fmt.Errorf("unregistered type error = %v, want gob-encodability error", err)
		}
		if err := checkRunLocalValue(ctx, key, 15, true); err != nil {
			return fmt.Errorf("value changed after gob error: %w", err)
		}

		if err := DeleteRunLocalValue(ctx, key); err != nil {
			return fmt.Errorf("delete key: %w", err)
		}
		if err := checkRunLocalValue(ctx, key, nil, false); err != nil {
			return err
		}

		err = UpdateRunLocalValue(ctx, key, func(old any, found bool) (any, error) {
			if found || old != nil {
				return nil, fmt.Errorf("callback got (%#v, %v), want (nil, false)", old, found)
			}
			return "fresh", nil
		})
		if err != nil {
			return fmt.Errorf("update after delete: %w", err)
		}
		if err := checkRunLocalValue(ctx, key, "fresh", true); err != nil {
			return err
		}

		if err := DeleteRunLocalValue(ctx, key); err != nil {
			return fmt.Errorf("delete key: %w", err)
		}
		err = UpdateRunLocalValue(ctx, key, func(any, bool) (any, error) {
			return nil, sentinel
		})
		if !errors.Is(err, sentinel) {
			return fmt.Errorf("callback error on missing key = %v, want errors.Is(_, sentinel)", err)
		}
		if err := checkRunLocalValue(ctx, key, nil, false); err != nil {
			return fmt.Errorf("missing key created after callback error: %w", err)
		}

		return nil
	})
}

func TestUpdateRunLocalValue_ConcurrentReadModifyWrite(t *testing.T) {
	t.Run("Message", func(t *testing.T) {
		testUpdateRunLocalValueConcurrentReadModifyWrite[*schema.Message](t)
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		testUpdateRunLocalValueConcurrentReadModifyWrite[*schema.AgenticMessage](t)
	})
}

func testUpdateRunLocalValueConcurrentReadModifyWrite[M MessageType](t *testing.T) {
	t.Helper()
	runInLocalValueState[M](t, func(ctx context.Context) error {
		const key = "counter"
		const workers = 8

		if err := SetRunLocalValue(ctx, key, 0); err != nil {
			return fmt.Errorf("set initial value: %w", err)
		}

		barrier := newRunLocalBarrier(workers)
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		var oldSum atomic.Int64

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				barrier.Wait()
				err := UpdateRunLocalValue(ctx, key, func(old any, found bool) (any, error) {
					// Widen the window between reading and writing so a non-atomic
					// read-modify-write loses updates deterministically.
					time.Sleep(2 * time.Millisecond)
					if !found {
						return nil, errors.New("unexpected missing value")
					}
					n, ok := old.(int)
					if !ok {
						return nil, fmt.Errorf("unexpected value type %T", old)
					}
					oldSum.Add(int64(n))
					return n + 1, nil
				})
				if err != nil {
					errCh <- err
				}
			}()
		}

		wg.Wait()
		close(errCh)
		for err := range errCh {
			return err
		}

		if err := checkRunLocalValue(ctx, key, workers, true); err != nil {
			return err
		}
		wantSum := int64(workers * (workers - 1) / 2)
		if got := oldSum.Load(); got != wantSum {
			return fmt.Errorf("sum of observed old values = %d, want %d", got, wantSum)
		}
		return nil
	})
}

type runLocalParallelToolHandler[M MessageType] struct {
	*TypedBaseChatModelAgentMiddleware[M]
	key        string
	barrier    *runLocalBarrier
	modelCalls int
	seen       int
	seenFound  bool
}

func (h *runLocalParallelToolHandler[M]) WrapInvokableToolCall(_ context.Context, endpoint InvokableToolCallEndpoint, _ *ToolContext) (InvokableToolCallEndpoint, error) {
	return func(ctx context.Context, args string, opts ...tool.Option) (string, error) {
		out, err := endpoint(ctx, args, opts...)
		if err != nil {
			return out, err
		}
		h.barrier.Wait()
		err = UpdateRunLocalValue(ctx, h.key, func(old any, found bool) (any, error) {
			n := 0
			if found {
				v, ok := old.(int)
				if !ok {
					return nil, fmt.Errorf("run-local value %q has type %T, want int", h.key, old)
				}
				n = v
			}
			return n + 1, nil
		})
		if err != nil {
			return "", err
		}
		return out, nil
	}, nil
}

func (h *runLocalParallelToolHandler[M]) BeforeModelRewriteState(ctx context.Context, state *TypedChatModelAgentState[M], _ *TypedModelContext[M]) (context.Context, *TypedChatModelAgentState[M], error) {
	h.modelCalls++
	if h.modelCalls == 2 {
		v, found, err := GetRunLocalValue(ctx, h.key)
		if err != nil {
			return ctx, state, err
		}
		h.seenFound = found
		if found {
			n, ok := v.(int)
			if !ok {
				return ctx, state, fmt.Errorf("run-local value %q has type %T, want int", h.key, v)
			}
			h.seen = n
		}
	}
	return ctx, state, nil
}

func newRunLocalToolCallMessages[M MessageType](count int) (first, final M) {
	var zero M
	if _, ok := any(zero).(*schema.Message); ok {
		calls := make([]schema.ToolCall, count)
		for i := range calls {
			calls[i] = schema.ToolCall{
				ID:       fmt.Sprintf("call-%d", i),
				Function: schema.FunctionCall{Name: "noop", Arguments: "{}"},
			}
		}
		return any(schema.AssistantMessage("", calls)).(M), any(schema.AssistantMessage("done", nil)).(M)
	}

	blocks := make([]*schema.ContentBlock, count)
	for i := range blocks {
		blocks[i] = &schema.ContentBlock{
			Type: schema.ContentBlockTypeFunctionToolCall,
			FunctionToolCall: &schema.FunctionToolCall{
				CallID:    fmt.Sprintf("call-%d", i),
				Name:      "noop",
				Arguments: "{}",
			},
		}
	}
	return any(&schema.AgenticMessage{
			Role:          schema.AgenticRoleTypeAssistant,
			ContentBlocks: blocks,
		}).(M),
		any(&schema.AgenticMessage{
			Role: schema.AgenticRoleTypeAssistant,
			ContentBlocks: []*schema.ContentBlock{
				schema.NewContentBlock(&schema.AssistantGenText{Text: "done"}),
			},
		}).(M)
}

func TestUpdateRunLocalValue_ParallelToolCalls(t *testing.T) {
	t.Run("Message", func(t *testing.T) {
		testUpdateRunLocalValueParallelToolCalls[*schema.Message](t)
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		testUpdateRunLocalValueParallelToolCalls[*schema.AgenticMessage](t)
	})
}

func testUpdateRunLocalValueParallelToolCalls[M MessageType](t *testing.T) {
	t.Helper()
	const rounds = 20
	const parallelCalls = 8

	for round := 0; round < rounds; round++ {
		handler := &runLocalParallelToolHandler[M]{
			TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[M]{},
			key:                               "calls",
			barrier:                           newRunLocalBarrier(parallelCalls),
		}
		first, final := newRunLocalToolCallMessages[M](parallelCalls)
		mdl := &runLocalTestModel[M]{
			generate: func(call int32) (M, error) {
				if call == 1 {
					return first, nil
				}
				return final, nil
			},
		}
		agent, err := NewTypedChatModelAgent(context.Background(), &TypedChatModelAgentConfig[M]{
			Name:        fmt.Sprintf("parallel-tool-agent-%d", round),
			Description: "parallel tool calls test",
			Model:       mdl,
			ToolsConfig: ToolsConfig{
				ToolsNodeConfig: compose.ToolsNodeConfig{
					Tools: []tool.BaseTool{&namedTool{name: "noop"}},
				},
			},
			Handlers: []TypedChatModelAgentMiddleware[M]{handler},
		})
		require.NoError(t, err)

		runTypedAgent(t, agent, context.Background(), newRunLocalAgentInput[M]("go"))
		require.True(t, handler.seenFound, "round %d: counter not found", round)
		require.Equal(t, parallelCalls, handler.seen, "round %d: lost updates", round)
	}
}

func TestUpdateRunLocalValue_ConcurrentReadsAndWrites(t *testing.T) {
	t.Run("Message", func(t *testing.T) {
		testUpdateRunLocalValueConcurrentReadsAndWrites[*schema.Message](t)
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		testUpdateRunLocalValueConcurrentReadsAndWrites[*schema.AgenticMessage](t)
	})
}

func testUpdateRunLocalValueConcurrentReadsAndWrites[M MessageType](t *testing.T) {
	t.Helper()
	runInLocalValueState[M](t, func(ctx context.Context) error {
		const key = "counter"
		const writers = 32
		const updatesPerWriter = 100
		const readers = 4
		const wantFinal = writers * updatesPerWriter

		if err := SetRunLocalValue(ctx, key, 0); err != nil {
			return fmt.Errorf("set initial value: %w", err)
		}

		errCh := make(chan error, writers+readers)
		recordErr := func(err error) {
			select {
			case errCh <- err:
			default:
			}
		}

		stopReaders := make(chan struct{})
		var readerWG sync.WaitGroup
		for i := 0; i < readers; i++ {
			readerWG.Add(1)
			go func() {
				defer readerWG.Done()
				for {
					select {
					case <-stopReaders:
						return
					default:
					}
					v, found, err := GetRunLocalValue(ctx, key)
					if err != nil {
						recordErr(fmt.Errorf("concurrent get: %w", err))
						return
					}
					if found {
						if _, ok := v.(int); !ok {
							recordErr(fmt.Errorf("concurrent get returned %T, want int", v))
							return
						}
					}
					runtime.Gosched()
				}
			}()
		}

		start := make(chan struct{})
		var writerWG sync.WaitGroup
		for i := 0; i < writers; i++ {
			writerWG.Add(1)
			go func() {
				defer writerWG.Done()
				<-start
				for j := 0; j < updatesPerWriter; j++ {
					err := UpdateRunLocalValue(ctx, key, func(old any, found bool) (any, error) {
						if !found {
							return nil, errors.New("unexpected missing value")
						}
						n, ok := old.(int)
						if !ok {
							return nil, fmt.Errorf("unexpected value type %T", old)
						}
						return n + 1, nil
					})
					if err != nil {
						recordErr(err)
						return
					}
				}
			}()
		}

		close(start)
		writerWG.Wait()
		close(stopReaders)
		readerWG.Wait()

		select {
		case err := <-errCh:
			return err
		default:
		}

		return checkRunLocalValue(ctx, key, wantFinal, true)
	})
}
