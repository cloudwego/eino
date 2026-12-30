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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

func TestSendEventExitBeforeAgent(t *testing.T) {
	ctx := context.Background()
	mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("next run", nil)}}
	after := 0
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "test", Model: mdl, OutputKey: "answer",
		Handlers: []ChatModelAgentMiddleware{
			&testBeforeAgentHandler{fn: func(ctx context.Context, run *ChatModelAgentContext) (context.Context, *ChatModelAgentContext, error) {
				if after == 0 {
					return ctx, run, SendEvent(ctx, &AgentEvent{Action: NewExitAction()})
				}
				return ctx, run, SendEvent(ctx, &AgentEvent{Output: &AgentOutput{CustomizedOutput: "progress"}})
			}},
			&testAfterAgentHandler{fn: func(ctx context.Context, state *ChatModelAgentState) (context.Context, error) {
				after++
				return ctx, nil
			}},
		},
	})
	require.NoError(t, err)
	runner := NewRunner(ctx, RunnerConfig{Agent: agent})
	requireExitLast(t, runner.Query(ctx, "hello"))
	require.Zero(t, mdl.calls)
	require.Equal(t, 1, after)

	iter := runner.Query(ctx, "again")
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		require.NoError(t, event.Err)
		require.Nil(t, event.Action)
	}
	require.Equal(t, 1, mdl.calls)
	require.Equal(t, 2, after)
}

func requireExitLast[M MessageType](t *testing.T, iter *AsyncIterator[*TypedAgentEvent[M]]) {
	t.Helper()
	exited := false
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		require.NoError(t, event.Err)
		require.False(t, exited, "another event followed Exit")
		if event.Output != nil && event.Output.MessageOutput != nil {
			_, err := event.Output.MessageOutput.GetMessage()
			require.NoError(t, err)
		}
		if event.Action != nil {
			require.True(t, event.Action.Exit)
			require.Nil(t, event.Action.Interrupted)
			exited = true
		}
	}
	require.True(t, exited)
}

func TestTypedSendEventExit(t *testing.T) {
	t.Run("message", func(t *testing.T) {
		testSendExit(t, schema.AssistantMessage("", []schema.ToolCall{{
			ID: "call", Function: schema.FunctionCall{Name: "dynamic", Arguments: "{}"},
		}}))
	})
	t.Run("agentic", func(t *testing.T) {
		testSendExit(t, agenticToolCallMsg("dynamic", "call", "{}"))
	})
}

type exitMiddleware[M MessageType] struct {
	*TypedBaseChatModelAgentMiddleware[M]
	when     string
	before   int
	wraps    int
	after    int
	messages []M
	wrapErr  error
	state    *typedState[M]
}

func (m *exitMiddleware[M]) send(ctx context.Context, when string) error {
	if m.when != when {
		return nil
	}
	return TypedSendEvent(ctx, &TypedAgentEvent[M]{Action: NewExitAction()})
}

func (m *exitMiddleware[M]) BeforeModelRewriteState(ctx context.Context, state *TypedChatModelAgentState[M], _ *TypedModelContext[M]) (context.Context, *TypedChatModelAgentState[M], error) {
	m.before++
	return ctx, state, m.send(ctx, "before")
}

func (m *exitMiddleware[M]) WrapModel(ctx context.Context, inner model.BaseModel[M], _ *TypedModelContext[M]) (model.BaseModel[M], error) {
	m.wraps++
	if m.wraps == 2 && (m.when == "retryWrap" || m.when == "retryWrapError") {
		if err := compose.ProcessState(ctx, func(_ context.Context, st *typedState[M]) error {
			m.state = st
			return nil
		}); err != nil {
			return nil, err
		}
		if m.wrapErr != nil {
			// A nested model call is not the parent's retry.
			child, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "child", Model: &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("helper", nil)}},
			})
			if err != nil {
				return nil, err
			}
			iter := child.Run(ctx, &AgentInput{Messages: []Message{schema.UserMessage("summarize")}})
			for event, ok := iter.Next(); ok; event, ok = iter.Next() {
				if event.Err != nil {
					return nil, event.Err
				}
			}
		}
		if err := m.send(ctx, m.when); err != nil {
			return nil, err
		}
		return inner, m.wrapErr
	}
	return inner, m.send(ctx, "wrap")
}

func (m *exitMiddleware[M]) AfterModelRewriteState(ctx context.Context, state *TypedChatModelAgentState[M], _ *TypedModelContext[M]) (context.Context, *TypedChatModelAgentState[M], error) {
	return ctx, state, m.send(ctx, "after")
}

func (m *exitMiddleware[M]) AfterAgent(ctx context.Context, state *TypedChatModelAgentState[M]) (context.Context, error) {
	m.after++
	m.messages = state.Messages
	return ctx, nil
}

func (m *exitMiddleware[M]) callbacks(t *testing.T) callbacks.Handler {
	check := func(ctx context.Context, info *callbacks.RunInfo) context.Context {
		if info.Name == "CancelCheck" {
			if err := m.send(ctx, "dispatch"); err != nil {
				t.Error(err)
			}
		}
		return ctx
	}
	return callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
		if info.Component == ComponentOfAgent || info.Component == ComponentOfAgenticAgent {
			if err := m.send(ctx, "agent"); err != nil {
				t.Error(err)
			}
		}
		return ctx
	}).OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackOutput) context.Context {
		return check(ctx, info)
	}).OnEndWithStreamOutputFn(func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
		defer output.Close()
		return check(ctx, info)
	}).Build()
}

func testSendExit[M MessageType](t *testing.T, call M) {
	ctx := context.Background()
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			when                  string
			modelCalls, toolCalls int
		}{
			{"agent", 0, 0},
			{"before", 0, 0},
			{"wrap", 0, 0},
			{"after", 1, 0},
			{"dispatch", 1, 0},
			{"tool", 1, 1},
			{"hook", 1, 1},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.when, stream), func(t *testing.T) {
				handler := &exitMiddleware[M]{when: tc.when}
				next := &exitMiddleware[M]{}
				mdl := &dynamicDirectModel[M]{responses: []M{call}}
				calls := 0
				tl := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
					calls++
					return "done", handler.send(ctx, "tool")
				}}
				agent, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[M]{
					Name: "test", Model: mdl, OutputKey: "answer",
					ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{tl}}},
					Handlers:    []TypedChatModelAgentMiddleware[M]{handler, next},
				})
				require.NoError(t, err)
				runner := NewTypedRunner(TypedRunnerConfig[M]{Agent: agent, EnableStreaming: stream})
				hooks := 0
				hook := WithAfterToolCallsHook(func(ctx context.Context) error {
					hooks++
					return handler.send(ctx, "hook")
				})
				requireExitLast(t, runner.Query(ctx, "hello", hook, WithCallbacks(handler.callbacks(t))))
				require.Equal(t, tc.toolCalls, hooks)
				if tc.when == "agent" || tc.when == "before" {
					require.Zero(t, next.before)
				} else {
					require.Equal(t, 1, next.before)
				}
				require.Equal(t, tc.modelCalls, mdl.calls)
				require.Equal(t, tc.toolCalls, calls)
				require.Equal(t, 1, handler.after)
			})
		}
	}
}

func TestSendEventExitCallback(t *testing.T) {
	t.Run("callback context", func(t *testing.T) { testExitCallback(t, false) })
	t.Run("context captured in BeforeAgent", func(t *testing.T) { testExitCallback(t, true) })
}

func testExitCallback(t *testing.T, capture bool) {
	ctx := context.Background()
	mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("", []schema.ToolCall{{
		ID: "call", Function: schema.FunctionCall{Name: "dynamic", Arguments: "{}"},
	}})}}
	var runCtx context.Context
	calls := 0
	tl := &dynamicDirectTool{run: func(context.Context, string) (string, error) {
		calls++
		return "unexpected", nil
	}}
	config := &ChatModelAgentConfig{
		Name: "test", Model: mdl, OutputKey: "answer",
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{tl}}},
	}
	if capture {
		config.Handlers = []ChatModelAgentMiddleware{
			&testBeforeAgentHandler{fn: func(ctx context.Context, run *ChatModelAgentContext) (context.Context, *ChatModelAgentContext, error) {
				runCtx = ctx
				return ctx, run, nil
			}},
		}
	}
	agent, err := NewChatModelAgent(ctx, config)
	require.NoError(t, err)
	handler := callbacks.NewHandlerBuilder().OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackOutput) context.Context {
		if info.Component == components.ComponentOfChatModel {
			if !capture {
				runCtx = ctx
			}
			final := EventFromMessage(nil, schema.StreamReaderFromArray([]Message{schema.AssistantMessage("stopped", nil)}), schema.Assistant, "")
			final.Action = NewExitAction()
			if sendErr := SendEvent(runCtx, final); sendErr != nil {
				t.Error(sendErr)
			}
		}
		return ctx
	}).Build()
	runner := NewRunner(ctx, RunnerConfig{Agent: agent})
	iter := runner.Query(ctx, "hello", WithCallbacks(handler), WithSessionValues(map[string]any{"answer": "previous"}))
	event, ok := iter.Next()
	require.True(t, ok)
	require.NoError(t, event.Err)
	require.Equal(t, NewExitAction(), event.Action)
	require.NotNil(t, event.Output)
	require.NotNil(t, event.Output.MessageOutput)
	msg, err := event.Output.MessageOutput.GetMessage()
	require.NoError(t, err)
	require.Equal(t, "stopped", msg.Content)
	_, ok = iter.Next()
	require.False(t, ok)
	require.Equal(t, "previous", GetSessionValues(runCtx)["answer"])
	require.Equal(t, 1, mdl.calls)
	require.Zero(t, calls)
}

func TestSendEventExitDuringOutput(t *testing.T) {
	ctx := ctxWithNewTypedRunCtx(context.Background(), &AgentInput{}, false)
	iter, gen := NewAsyncIteratorPair[*AgentEvent]()
	ctx = withTypedChatModelAgentExecCtx(ctx, &chatModelAgentExecCtx{generator: gen})
	AddSessionValue(ctx, "answer", "previous")
	in := schema.StreamReaderFromArray([]Message{schema.AssistantMessage("candidate", nil)})
	stream := schema.StreamReaderWithConvert(in, func(msg Message) (Message, error) {
		return msg, SendEvent(ctx, &AgentEvent{Action: NewExitAction()})
	})
	require.NoError(t, setOutputToSession[Message](ctx, nil, stream, "answer"))
	gen.Close()
	requireExitLast(t, iter)
	require.Equal(t, "previous", GetSessionValues(ctx)["answer"])
}

func TestSendEventExitRetryDecision(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, when := range []string{"decision", "backoff", "retryWrap", "retryWrapError", "complete"} {
			t.Run(fmt.Sprintf("%s/stream=%t", when, stream), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				verdictRead := make(chan struct{})
				handler := &exitMiddleware[Message]{when: when}
				if when == "retryWrapError" {
					handler.wrapErr = errors.New("wrapper failed")
				}
				mdl := &dynamicDirectModel[Message]{responses: []Message{
					schema.AssistantMessage("candidate", nil), schema.AssistantMessage("accepted", nil),
				}}
				agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
					Name: "test", Model: mdl, Handlers: []ChatModelAgentMiddleware{handler},
					ModelRetryConfig: &ModelRetryConfig{
						MaxRetries: 1,
						BackoffFunc: func(ctx context.Context, _ int) time.Duration {
							if stream && when == "backoff" {
								// Backoff may rely on the consumer seeing the rejection.
								select {
								case <-verdictRead:
								case <-ctx.Done():
									t.Error("stream verdict blocked on backoff")
								}
							}
							if err := handler.send(ctx, "backoff"); err != nil {
								t.Error(err)
							}
							return 0
						},
						ShouldRetry: func(ctx context.Context, attempt *RetryContext) *RetryDecision {
							if attempt.RetryAttempt > 1 {
								return nil
							}
							if err := handler.send(ctx, "decision"); err != nil {
								t.Error(err)
							}
							return &RetryDecision{
								Retry:                        true,
								RejectReason:                 "invalid reply",
								RewriteError:                 errors.New("ignored when retrying"),
								ModifiedInputMessages:        []Message{schema.UserMessage("retry")},
								PersistModifiedInputMessages: true,
							}
						},
					},
				})
				require.NoError(t, err)
				iter := agent.Run(ctx, &AgentInput{
					Messages: []Message{schema.UserMessage("hello")}, EnableStreaming: stream,
				})
				if stream {
					require.Equal(t, "invalid reply", requireRetryVerdict(t, iter).RejectReason())
					close(verdictRead)
				}
				if handler.wrapErr != nil {
					requireExitThenError(t, iter, handler.wrapErr)
					require.Equal(t, 1, mdl.calls)
					require.NotNil(t, handler.state)
					require.Len(t, handler.state.Messages, 1)
					require.Equal(t, "hello", handler.state.Messages[0].Content)
					return
				}
				if when == "complete" {
					event, ok := iter.Next()
					require.True(t, ok)
					require.NoError(t, event.Err)
					require.Nil(t, event.Action)
					msg, err := event.Output.MessageOutput.GetMessage()
					require.NoError(t, err)
					require.Equal(t, "accepted", msg.Content)
					_, ok = iter.Next()
					require.False(t, ok)
					require.Equal(t, 2, mdl.calls)
					require.Equal(t, 1, handler.after)
					require.Len(t, handler.messages, 2)
					require.Equal(t, "retry", handler.messages[0].Content)
					require.Equal(t, "accepted", handler.messages[1].Content)
					return
				}
				requireExitLast(t, iter)
				require.Equal(t, 1, mdl.calls)
				require.Equal(t, 1, handler.after)
				require.Len(t, handler.messages, 2)
				require.Equal(t, "hello", handler.messages[0].Content)
				require.Equal(t, "candidate", handler.messages[1].Content)
			})
		}
	}
}

func TestSendEventExitDuringRetryWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler := &exitMiddleware[Message]{when: "waiting"}
	mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("candidate", nil)}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "test", Model: mdl, Handlers: []ChatModelAgentMiddleware{handler},
		ModelRetryConfig: &ModelRetryConfig{
			MaxRetries: 1,
			ShouldRetry: func(context.Context, *RetryContext) *RetryDecision {
				return &RetryDecision{
					Retry:                        true,
					Backoff:                      time.Minute,
					ModifiedInputMessages:        []Message{schema.UserMessage("retry")},
					PersistModifiedInputMessages: true,
				}
			},
		},
	})
	require.NoError(t, err)

	// The retry verdict is visible to stream consumers before the next
	// attempt starts. An exit now must wake the wait without a model error.
	var agentCtx context.Context
	cb := callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
		if info.Component == ComponentOfAgent {
			agentCtx = ctx
		}
		return ctx
	}).Build()
	runner := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: true})
	iter := runner.Query(ctx, "hello", WithCallbacks(cb))
	requireRetryVerdict(t, iter)
	require.NoError(t, handler.send(agentCtx, "waiting"))
	requireExitLast(t, iter)
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, mdl.calls)
	require.Equal(t, 1, handler.after)
	require.Len(t, handler.messages, 2)
	require.Equal(t, "hello", handler.messages[0].Content)
	require.Equal(t, "candidate", handler.messages[1].Content)
}

func requireRetryVerdict(t *testing.T, iter *AsyncIterator[*AgentEvent]) *WillRetryError {
	t.Helper()
	event, ok := iter.Next()
	require.True(t, ok)
	require.NoError(t, event.Err)
	_, err := event.Output.MessageOutput.GetMessage()
	var verdict *WillRetryError
	require.ErrorAs(t, err, &verdict)
	return verdict
}

func TestSendEventExitWithInterruptedTool(t *testing.T) {
	for _, when := range []string{"tool", "ToolNode", "ReAct", "cancel"} {
		t.Run(when, func(t *testing.T) { testExitWithInterruptedTool(t, when) })
	}
}

func testExitWithInterruptedTool(t *testing.T, when string) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("", []schema.ToolCall{
				{ID: "one", Function: schema.FunctionCall{Name: "dynamic", Arguments: "1"}},
				{ID: "two", Function: schema.FunctionCall{Name: "dynamic", Arguments: "2"}},
			})}}
			exited := make(chan struct{})
			handler := &exitMiddleware[Message]{when: when}
			opt, stop := WithCancel()
			var handle *CancelHandle
			var approved bool
			if when == "cancel" {
				handler.when = "tool"
				mdl.responses = append(mdl.responses, schema.AssistantMessage("resumed", nil))
			}
			callback := callbacks.NewHandlerBuilder().OnErrorFn(func(ctx context.Context, info *callbacks.RunInfo, _ error) context.Context {
				if err := handler.send(ctx, info.Name); err != nil {
					t.Error(err)
				}
				return ctx
			}).Build()
			tl := &dynamicDirectTool{run: func(ctx context.Context, arg string) (string, error) {
				if arg == "1" {
					defer close(exited)
					if when == "cancel" {
						handle, _ = stop(WithAgentCancelMode(CancelAfterToolCalls))
					}
					return "done", handler.send(ctx, "tool")
				}
				if resumed, _, _ := tool.GetInterruptState[string](ctx); resumed {
					approved = true
					return "approved", nil
				}
				select {
				case <-exited:
					return "", tool.StatefulInterrupt(ctx, "pause", "state")
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}}
			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "test", Model: mdl, Handlers: []ChatModelAgentMiddleware{handler},
				ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{tl}}},
			})
			require.NoError(t, err)
			runner := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: stream, CheckPointStore: newMyStore()})
			if when == "cancel" {
				iter := runner.Query(ctx, "hello", WithCheckPointID("cp"), opt)
				require.NotNil(t, exitCancelResult(t, iter))
				require.NotNil(t, handle)
				require.NoError(t, handle.Wait())
				require.Zero(t, handler.after)
				iter, err = runner.Resume(ctx, "cp")
				require.NoError(t, err)
				require.Nil(t, exitCancelResult(t, iter))
				require.True(t, approved)
				require.Equal(t, 2, mdl.calls)
			} else {
				requireExitLast(t, runner.Query(ctx, "hello", WithCheckPointID("cp"), WithCallbacks(callback)))
				require.Equal(t, 1, mdl.calls)
			}
			require.Equal(t, 1, handler.after)
		})
	}
}

func TestSendEventExitParallelTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("", []schema.ToolCall{
		{ID: "one", Function: schema.FunctionCall{Name: "dynamic", Arguments: "{}"}},
		{ID: "two", Function: schema.FunctionCall{Name: "dynamic", Arguments: "{}"}},
		{ID: "three", Function: schema.FunctionCall{Name: "child", Arguments: `{"request":"hello"}`}},
	})}}
	var calls int32
	exited := make(chan struct{})
	tl := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
		err := SendEvent(ctx, &AgentEvent{Action: NewExitAction()})
		if atomic.AddInt32(&calls, 1) == 2 {
			close(exited)
		}
		return "done", err
	}}
	// A sibling can finish after both Exit events. Its internal events must
	// not replace the parent's final action.
	child, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "child", Description: "finishes last",
		Model: &mockChatModelForAttack{generateFn: func(ctx context.Context, _ []Message, _ ...model.Option) (Message, error) {
			select {
			case <-exited:
				return schema.AssistantMessage("late", nil), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
	})
	require.NoError(t, err)
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "test", Model: mdl,
		ToolsConfig: ToolsConfig{EmitInternalEvents: true, ToolsNodeConfig: compose.ToolsNodeConfig{
			Tools: []tool.BaseTool{tl, NewAgentTool(ctx, child)},
		}},
	})
	require.NoError(t, err)
	requireExitLast(t, agent.Run(ctx, &AgentInput{EnableStreaming: true}))
	require.Equal(t, int32(2), atomic.LoadInt32(&calls))
	require.Equal(t, 1, mdl.calls)
}

func retryExitCall[R any](call func(context.Context, []Message, ...model.Option) (R, error)) func(context.Context, []Message, ...model.Option) (R, error) {
	return func(ctx context.Context, input []Message, opts ...model.Option) (R, error) {
		out, err := call(ctx, input, opts...)
		if err != nil {
			out, err = call(ctx, input, opts...)
			if err != nil {
				return out, fmt.Errorf("retry: %w", err)
			}
		}
		return out, err
	}
}

func TestSendEventExitWithCustomRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, when := range []string{"wrap", "model"} {
			t.Run(fmt.Sprintf("%s/stream=%t", when, stream), func(t *testing.T) {
				ctx := context.Background()
				handler := &exitMiddleware[Message]{when: when}
				retry := &testModelWrapperHandler{fn: func(_ context.Context, inner model.BaseChatModel, _ *ModelContext) model.BaseChatModel {
					return &fakeChatModel{generate: retryExitCall(inner.Generate), stream: retryExitCall(inner.Stream)}
				}}
				calls := 0
				modelErr := errors.New("model failed")
				mdl := &mockChatModelForAttack{generateFn: func(ctx context.Context, _ []Message, _ ...model.Option) (Message, error) {
					calls++
					if err := handler.send(ctx, "model"); err != nil {
						return nil, err
					}
					return nil, modelErr
				}}
				agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
					Name: "test", Model: mdl, Handlers: []ChatModelAgentMiddleware{retry, handler},
				})
				require.NoError(t, err)
				iter := agent.Run(ctx, &AgentInput{EnableStreaming: stream})
				if when == "wrap" {
					requireExitLast(t, iter)
					require.Zero(t, calls)
					require.Equal(t, 1, handler.after)
				} else {
					requireExitThenError(t, iter, modelErr)
					require.Equal(t, 1, calls)
					require.Zero(t, handler.after)
				}
			})
		}
	}
}

func TestSendEventExitPreservesModelError(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, hook := range []string{"legacyBackoff", "backoff", "retryWrap", "retryRewrite", "isRetryAble", "shouldFailover", "getFailoverModel"} {
			t.Run(fmt.Sprintf("%s/stream=%t", hook, stream), func(t *testing.T) {
				testExitOnFailure(t, stream, hook, false)
			})
		}
	}
	for _, hook := range []string{"decision", "legacyBackoff", "backoff", "retryWrap", "retryRewrite", "isRetryAble", "shouldFailover", "getFailoverModel"} {
		t.Run("read/"+hook, func(t *testing.T) { testExitOnFailure(t, true, hook, true) })
	}
}

func testExitOnFailure(t *testing.T, stream bool, hook string, readError bool) {
	ctx := context.Background()
	modelErr := errors.New("model failed")
	calls := 0
	mdl := &mockChatModelForAttack{generateFn: func(ctx context.Context, _ []Message, _ ...model.Option) (Message, error) {
		calls++
		return nil, modelErr
	}}
	exit := func(ctx context.Context, name string) {
		if hook == name {
			if err := SendEvent(ctx, &AgentEvent{Action: NewExitAction()}); err != nil {
				t.Error(err)
			}
		}
	}
	cfg := &ChatModelAgentConfig{Name: "test", Model: mdl}
	if readError {
		cfg.Model = &fakeChatModel{stream: func(context.Context, []Message, ...model.Option) (MessageStream, error) {
			calls++
			return streamWithMidError([]Message{schema.AssistantMessage("partial", nil)}, modelErr), nil
		}}
	}
	var retryState *typedState[Message]
	switch hook {
	case "isRetryAble":
		cfg.ModelRetryConfig = &ModelRetryConfig{
			MaxRetries: 1,
			IsRetryAble: func(ctx context.Context, err error) bool {
				exit(ctx, hook)
				return true
			},
			BackoffFunc: func(context.Context, int) time.Duration {
				t.Error("started backoff after exit")
				return 0
			},
		}
	case "retryWrap", "retryRewrite":
		cfg.ModelRetryConfig = &ModelRetryConfig{MaxRetries: 1, BackoffFunc: func(context.Context, int) time.Duration { return 0 }}
		if hook == "retryRewrite" {
			cfg.ModelRetryConfig.ShouldRetry = func(context.Context, *RetryContext) *RetryDecision {
				return &RetryDecision{
					Retry:                        true,
					ModifiedInputMessages:        []Message{schema.UserMessage("retry")},
					PersistModifiedInputMessages: true,
				}
			}
		}
		cfg.Handlers = []ChatModelAgentMiddleware{&testModelWrapperHandler{fn: func(ctx context.Context, inner model.BaseChatModel, _ *ModelContext) model.BaseChatModel {
			if calls == 1 {
				if hook == "retryRewrite" {
					_ = compose.ProcessState(ctx, func(_ context.Context, st *typedState[Message]) error {
						retryState = st
						return nil
					})
				}
				exit(ctx, hook)
			}
			return inner
		}}}
	case "legacyBackoff", "backoff", "decision":
		cfg.ModelRetryConfig = &ModelRetryConfig{
			MaxRetries: 1,
			BackoffFunc: func(ctx context.Context, _ int) time.Duration {
				if hook == "decision" {
					t.Error("started backoff after exit")
				}
				exit(ctx, hook)
				return 0
			},
		}
		if hook != "legacyBackoff" {
			cfg.ModelRetryConfig.ShouldRetry = func(ctx context.Context, _ *RetryContext) *RetryDecision {
				exit(ctx, "decision")
				return &RetryDecision{Retry: true, RejectReason: "bad stream"}
			}
		}
	default:
		cfg.ModelFailoverConfig = &ModelFailoverConfig[Message]{
			MaxRetries: 1,
			ShouldFailover: func(ctx context.Context, _ Message, _ error) bool {
				exit(ctx, "shouldFailover")
				return true
			},
			GetFailoverModel: func(ctx context.Context, _ *FailoverContext[Message]) (model.BaseChatModel, []Message, error) {
				exit(ctx, "getFailoverModel")
				return mdl, nil, nil
			},
		}
	}
	agent, err := NewChatModelAgent(ctx, cfg)
	require.NoError(t, err)
	iter := agent.Run(ctx, &AgentInput{Messages: []Message{schema.UserMessage("original")}, EnableStreaming: stream})
	if readError {
		partial, ok := iter.Next()
		require.True(t, ok)
		require.NoError(t, partial.Err)
		_, err := partial.Output.MessageOutput.GetMessage()
		require.ErrorIs(t, err, modelErr)
		switch hook {
		case "decision", "backoff":
			var rejected *WillRetryError
			require.ErrorAs(t, err, &rejected)
			require.Equal(t, "bad stream", rejected.RejectReason())
		case "retryWrap", "retryRewrite", "legacyBackoff", "getFailoverModel":
			require.ErrorAs(t, err, new(*WillRetryError))
		default:
			require.False(t, errors.As(err, new(*WillRetryError)))
		}
	}
	requireExitThenError(t, iter, modelErr)
	require.Equal(t, 1, calls)
	if hook == "retryRewrite" {
		require.NotNil(t, retryState)
		require.Len(t, retryState.Messages, 1)
		require.Equal(t, "original", retryState.Messages[0].Content)
	}
}

func requireExitThenError(t *testing.T, iter *AsyncIterator[*AgentEvent], modelErr error) {
	t.Helper()
	event, ok := iter.Next()
	require.True(t, ok)
	require.Equal(t, NewExitAction(), event.Action)
	event, ok = iter.Next()
	require.True(t, ok)
	require.ErrorIs(t, event.Err, modelErr)
	_, ok = iter.Next()
	require.False(t, ok)
}

func TestSendEventExitOnResume(t *testing.T) {
	for _, when := range []string{"BeforeAgent", "ReAct"} {
		t.Run(when, func(t *testing.T) {
			ctx := context.Background()
			mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("", []schema.ToolCall{{
				ID: "call", Function: schema.FunctionCall{Name: "dynamic", Arguments: "{}"},
			}})}}
			calls := 0
			tl := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
				calls++
				return "", tool.StatefulInterrupt(ctx, "approval", "waiting")
			}}
			var history []Message
			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "test", Model: mdl,
				ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{tl}}},
				Handlers: []ChatModelAgentMiddleware{
					&testBeforeAgentHandler{fn: func(ctx context.Context, run *ChatModelAgentContext) (context.Context, *ChatModelAgentContext, error) {
						if calls > 0 && when == "BeforeAgent" {
							return ctx, run, SendEvent(ctx, &AgentEvent{Action: NewExitAction()})
						}
						return ctx, run, nil
					}},
					&testAfterAgentHandler{fn: func(ctx context.Context, state *ChatModelAgentState) (context.Context, error) {
						history = state.Messages
						return ctx, nil
					}},
				},
			})
			require.NoError(t, err)
			runner := NewRunner(ctx, RunnerConfig{Agent: agent, CheckPointStore: newMyStore()})
			iter := runner.Query(ctx, "hello", WithCheckPointID("cp"))
			var interrupted bool
			for event, ok := iter.Next(); ok; event, ok = iter.Next() {
				require.NoError(t, event.Err)
				interrupted = event.Action != nil && event.Action.Interrupted != nil
			}
			require.True(t, interrupted)
			cb := callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
				if info.Name == when {
					if sendErr := SendEvent(ctx, &AgentEvent{Action: NewExitAction()}); sendErr != nil {
						t.Error(sendErr)
					}
				}
				return ctx
			}).Build()
			iter, err = runner.Resume(ctx, "cp", WithCallbacks(cb))
			require.NoError(t, err)
			requireExitLast(t, iter)
			require.Equal(t, 1, calls)
			require.Equal(t, 1, mdl.calls)
			require.Len(t, history, 2)
			require.Equal(t, "hello", history[0].Content)
			require.Equal(t, "call", history[1].ToolCalls[0].ID)
		})
	}
}

func TestSendEventExitAgentTool(t *testing.T) {
	t.Run("message", func(t *testing.T) { testExitAgentTool[Message](t) })
	t.Run("agentic", func(t *testing.T) { testExitAgentTool[*schema.AgenticMessage](t) })
}

func testExitAgentTool[M MessageType](t *testing.T) {
	ctx := context.Background()
	childModel := &dynamicDirectModel[M]{}
	child, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[M]{Name: "child", Description: "child", Model: childModel})
	require.NoError(t, err)
	mdl := &dynamicDirectModel[Message]{responses: []Message{
		schema.AssistantMessage("", []schema.ToolCall{{
			ID: "call", Function: schema.FunctionCall{Name: "child", Arguments: `{"request":"hi"}`},
		}}),
		schema.AssistantMessage("done", nil),
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "parent", Model: mdl,
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{NewTypedAgentTool[M](ctx, child)}}},
	})
	require.NoError(t, err)
	cb := callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
		if info.Component == ComponentOfAgenticAgent {
			// A mismatched sender must not fall through to the parent.
			if err := SendEvent(ctx, &AgentEvent{Action: NewExitAction()}); err == nil {
				t.Error("child can send an exit to its parent")
			}
		}
		if info.Name == "child" && (info.Component == ComponentOfAgent || info.Component == ComponentOfAgenticAgent) {
			if err := TypedSendEvent(ctx, &TypedAgentEvent[M]{Action: NewExitAction()}); err != nil {
				t.Error(err)
			}
		}
		return ctx
	}).Build()
	runner := NewRunner(ctx, RunnerConfig{Agent: agent})
	iter := runner.Query(ctx, "hello", WithAgentToolRunOptions(map[string][]AgentRunOption{
		"child": {WithCallbacks(cb)},
	}))
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		require.NoError(t, event.Err)
		require.Nil(t, event.Action)
	}
	require.Zero(t, childModel.calls)
	require.Equal(t, 2, mdl.calls)
}

func TestSendEventExitTransferredResume(t *testing.T) {
	t.Run("exit", func(t *testing.T) { testTransferredResume(t, true, false) })
	t.Run("progress", func(t *testing.T) { testTransferredResume(t, false, false) })
	t.Run("transfer back", func(t *testing.T) { testTransferredResume(t, true, true) })
}

func testTransferredResume(t *testing.T, exit, transferBack bool) {
	ctx := context.Background()
	mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("", []schema.ToolCall{{
		ID: "transfer", Function: schema.FunctionCall{Name: TransferToAgentToolName, Arguments: `{"agent_name":"child"}`},
	}})}}
	sender, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{Name: "sender", Model: mdl})
	require.NoError(t, err)
	var resumed bool
	transferFirst := transferBack
	child := &myAgent{
		name: "child",
		runFn: func(ctx context.Context, _ *AgentInput, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
			iter, out := NewAsyncIteratorPair[*AgentEvent]()
			if transferFirst {
				transferFirst = false
				out.Send(&AgentEvent{Action: NewTransferToAgentAction("sender")})
			} else {
				out.Send(StatefulInterrupt(ctx, "pause", "state"))
			}
			out.Close()
			return iter
		},
		resumeFn: func(context.Context, *ResumeInfo, ...AgentRunOption) *AsyncIterator[*AgentEvent] {
			resumed = true
			iter, out := NewAsyncIteratorPair[*AgentEvent]()
			out.Send(EventFromMessage(schema.AssistantMessage("answer", nil), nil, schema.Assistant, ""))
			out.Close()
			return iter
		},
	}
	var root, leaf Agent = sender, child
	if transferBack {
		root, leaf = leaf, root
	}
	agent, err := SetSubAgents(ctx, root, []Agent{leaf})
	require.NoError(t, err)
	runner := NewRunner(ctx, RunnerConfig{Agent: agent, CheckPointStore: newMyStore()})
	iter := runner.Query(ctx, "hello", WithCheckPointID("cp"))
	for ev, ok := iter.Next(); ok; ev, ok = iter.Next() {
		require.NoError(t, ev.Err)
	}
	cb := callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
		if info.Component == ComponentOfAgent && info.Name == "sender" {
			ev := &AgentEvent{Output: &AgentOutput{CustomizedOutput: "progress"}}
			if exit {
				ev.Action = NewExitAction()
			}
			if sendErr := SendEvent(ctx, ev); sendErr != nil {
				t.Error(sendErr)
			}
		}
		return ctx
	}).Build()
	iter, err = runner.Resume(ctx, "cp", WithCallbacks(cb).DesignateAgent("sender"))
	require.NoError(t, err)
	ev, ok := iter.Next()
	require.True(t, ok)
	require.NoError(t, ev.Err)
	require.Equal(t, "sender", ev.AgentName)
	require.Equal(t, "progress", ev.Output.CustomizedOutput)
	if exit {
		require.Equal(t, NewExitAction(), ev.Action)
	} else {
		ev, ok = iter.Next()
		require.True(t, ok)
		require.NoError(t, ev.Err)
		require.Equal(t, "child", ev.AgentName)
	}
	_, ok = iter.Next()
	require.False(t, ok)
	require.Equal(t, !exit, resumed)
}

func TestSendEventExitFailedResume(t *testing.T) {
	ctx := context.Background()
	store := newMyStore()
	old := &myAgent{name: "old", runFn: func(ctx context.Context, _ *AgentInput, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
		iter, out := NewAsyncIteratorPair[*AgentEvent]()
		out.Send(StatefulInterrupt(ctx, "pause", "state"))
		out.Close()
		return iter
	}}
	iter := NewRunner(ctx, RunnerConfig{Agent: old, CheckPointStore: store}).Query(ctx, "hello", WithCheckPointID("cp"))
	for ev, ok := iter.Next(); ok; ev, ok = iter.Next() {
		require.NoError(t, ev.Err)
	}

	// The renamed agent has no route to the interrupted node. Its OnStart
	// stream must still be closed and the routing error must reach the user.
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{Name: "new", Model: &dynamicDirectModel[Message]{}})
	require.NoError(t, err)
	reader, writer := schema.Pipe[Message](0)
	defer writer.Close()
	cb := callbacks.NewHandlerBuilder().OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
		if info.Component == ComponentOfAgent {
			ev := EventFromMessage(nil, reader, schema.Assistant, "")
			ev.Action = NewExitAction()
			if sendErr := SendEvent(ctx, ev); sendErr != nil {
				t.Error(sendErr)
			}
		}
		return ctx
	}).Build()
	runner := NewRunner(ctx, RunnerConfig{Agent: agent, CheckPointStore: store})
	iter, err = runner.Resume(ctx, "cp", WithCallbacks(cb))
	require.NoError(t, err)
	ev, ok := iter.Next()
	require.True(t, ok)
	require.Error(t, ev.Err)
	_, ok = iter.Next()
	require.False(t, ok)
	closed := make(chan bool, 1)
	go func() { closed <- writer.Send(schema.AssistantMessage("done", nil), nil) }()
	select {
	case done := <-closed:
		require.True(t, done)
	case <-time.After(time.Second):
		reader.Close()
		<-closed
		t.Fatal("stream writer blocked after failed resume")
	}
}

func exitCancelResult(t *testing.T, iter *AsyncIterator[*AgentEvent]) *CancelError {
	t.Helper()
	var cancelled *CancelError
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		if event.Output != nil && event.Output.MessageOutput != nil {
			_, err := event.Output.MessageOutput.GetMessage()
			require.NoError(t, err)
		}
		if event.Err != nil {
			require.ErrorAs(t, event.Err, &cancelled)
		}
	}
	return cancelled
}

func TestSendEventExitWithExplicitCancel(t *testing.T) {
	for _, mode := range []CancelMode{CancelAfterChatModel, CancelAfterToolCalls} {
		t.Run(fmt.Sprintf("mode=%d", mode), func(t *testing.T) { testExitWithCancel(t, mode) })
	}
}

func testExitWithCancel(t *testing.T, mode CancelMode) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx := context.Background()
			opt, cancel := WithCancel()
			var handle *CancelHandle
			handler := &exitMiddleware[Message]{when: "after"}
			mdl := &mockChatModelForAttack{generateFn: func(ctx context.Context, _ []Message, _ ...model.Option) (Message, error) {
				handle, _ = cancel(WithAgentCancelMode(mode))
				return schema.AssistantMessage("", []schema.ToolCall{{
					ID: "call", Function: schema.FunctionCall{Name: "dynamic", Arguments: "{}"},
				}}), nil
			}}
			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "test", Model: mdl, Handlers: []ChatModelAgentMiddleware{handler},
				ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{&dynamicDirectTool{}}}},
			})
			require.NoError(t, err)
			runner := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: stream, CheckPointStore: newMyStore()})
			iter := runner.Query(ctx, "hello", WithCheckPointID("cp"), opt)
			cancelled := exitCancelResult(t, iter)
			require.NotNil(t, handle)
			if mode == CancelAfterToolCalls {
				// Exit skipped the tools, so there is no completed batch to resume from.
				require.Nil(t, cancelled)
				require.ErrorIs(t, handle.Wait(), ErrExecutionEnded)
				require.Equal(t, 1, handler.after)
				return
			}
			require.NotNil(t, cancelled)
			require.NoError(t, handle.Wait())
			require.Zero(t, handler.after)
		})
	}
}

func TestSendEventExitCancelScope(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("nested=%t/wrapped=%t", nested, wrapped), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				parent := newCancelContext()
				defer parent.markDone()
				inherited := parent.deriveCheckpointAwareCancelContext(ctx)
				defer inherited.markDone()
				ctx = withCancelContext(ctx, inherited)
				if nested {
					ctx = withTypedChatModelAgentExecCtx(ctx, &chatModelAgentExecCtx{cancelCtx: inherited})
				}
				mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("done", nil)}}
				handler := &testBeforeAgentHandler{fn: func(ctx context.Context, run *ChatModelAgentContext) (context.Context, *ChatModelAgentContext, error) {
					scope := getCancelContext(ctx)
					if scope != getTypedChatModelAgentExecCtx[Message](ctx).cancelCtx || (scope != inherited) != nested {
						return ctx, run, errors.New("callback and model must share the resolved cancel scope")
					}
					if nested {
						inherited.setRecursive(true)
						inherited.triggerImmediateCancel()
						<-ctx.Done()
						return ctx, run, SendEvent(ctx, &AgentEvent{Action: NewExitAction()})
					}
					return ctx, run, nil
				}}
				agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
					Name: "test", Model: mdl, Handlers: []ChatModelAgentMiddleware{handler},
				})
				require.NoError(t, err)
				var root Agent = agent
				if wrapped {
					root = struct{ Agent }{agent}
				}
				iter := NewRunner(ctx, RunnerConfig{Agent: root}).Query(ctx, "hello")
				for event, ok := iter.Next(); ok; event, ok = iter.Next() {
					require.NoError(t, event.Err)
					require.Nil(t, event.Action)
				}
				require.NoError(t, ctx.Err())
			})
		}
	}
}
