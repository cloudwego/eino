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
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

type seqChatModel struct {
	responses []*schema.Message
	callCount int32
}

func (m *seqChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	idx := atomic.AddInt32(&m.callCount, 1) - 1
	if int(idx) >= len(m.responses) {
		return nil, fmt.Errorf("seqChatModel: no more responses at call %d", idx)
	}
	return m.responses[idx], nil
}

func (m *seqChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

type failingStreamChatModel struct {
	streamErr error
}

func (m *failingStreamChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	return nil, m.streamErr
}

func (m *failingStreamChatModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](2)
	go func() {
		defer sw.Close()
		sw.Send(schema.AssistantMessage("partial", nil), nil)
		sw.Send(nil, m.streamErr)
	}()
	return sr, nil
}

type eventSenderAfterAgentCapture[M MessageType] struct {
	*TypedBaseChatModelAgentMiddleware[M]
	mu         sync.Mutex
	messages   []M
	callCount  int32
	emitCustom bool
}

func (h *eventSenderAfterAgentCapture[M]) AfterAgent(ctx context.Context, state *TypedChatModelAgentState[M]) (context.Context, error) {
	atomic.AddInt32(&h.callCount, 1)
	h.mu.Lock()
	h.messages = append([]M(nil), state.Messages...)
	h.mu.Unlock()
	if h.emitCustom {
		_ = TypedSendEvent(ctx, &TypedAgentEvent[M]{
			Output: &TypedAgentOutput[M]{
				CustomizedOutput: "manual-after-agent-event",
			},
		})
	}
	return ctx, nil
}

func (h *eventSenderAfterAgentCapture[M]) getMessages() []M {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]M(nil), h.messages...)
}

type eventSenderInvokableTool struct {
	name           string
	result         string
	action         *AgentAction
	returnDirectly bool
}

func (t *eventSenderInvokableTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: t.name, Desc: "invokable test tool"}, nil
}

func (t *eventSenderInvokableTool) InvokableRun(ctx context.Context, _ string, _ ...tool.Option) (string, error) {
	if t.action != nil {
		if err := SendToolGenAction(ctx, t.name, t.action); err != nil {
			return "", err
		}
	}
	if t.returnDirectly {
		if err := SetToolReturnDirectly(ctx); err != nil {
			return "", err
		}
	}
	return t.result, nil
}

type eventSenderStreamableTool struct {
	name   string
	chunks []string
	action *AgentAction
}

func (t *eventSenderStreamableTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: t.name, Desc: "streamable test tool"}, nil
}

func (t *eventSenderStreamableTool) StreamableRun(ctx context.Context, _ string, _ ...tool.Option) (*schema.StreamReader[string], error) {
	if t.action != nil {
		if err := SendToolGenAction(ctx, t.name, t.action); err != nil {
			return nil, err
		}
	}
	return schema.StreamReaderFromArray(t.chunks), nil
}

type eventSenderEnhancedInvokableTool struct {
	name   string
	text   string
	action *AgentAction
}

func (t *eventSenderEnhancedInvokableTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: t.name, Desc: "enhanced invokable test tool"}, nil
}

func (t *eventSenderEnhancedInvokableTool) InvokableRun(ctx context.Context, _ *schema.ToolArgument, _ ...tool.Option) (*schema.ToolResult, error) {
	if t.action != nil {
		if err := SendToolGenAction(ctx, t.name, t.action); err != nil {
			return nil, err
		}
	}
	return &schema.ToolResult{
		Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: t.text}},
	}, nil
}

type eventSenderEnhancedStreamableTool struct {
	name   string
	chunks []string
	action *AgentAction
}

func (t *eventSenderEnhancedStreamableTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: t.name, Desc: "enhanced streamable test tool"}, nil
}

func (t *eventSenderEnhancedStreamableTool) StreamableRun(ctx context.Context, _ *schema.ToolArgument, _ ...tool.Option) (*schema.StreamReader[*schema.ToolResult], error) {
	if t.action != nil {
		if err := SendToolGenAction(ctx, t.name, t.action); err != nil {
			return nil, err
		}
	}
	results := make([]*schema.ToolResult, 0, len(t.chunks))
	for _, chunk := range t.chunks {
		results = append(results, &schema.ToolResult{
			Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: chunk}},
		})
	}
	return schema.StreamReaderFromArray(results), nil
}

func agenticAssistantTextMsg(text string) *schema.AgenticMessage {
	return &schema.AgenticMessage{
		Role: schema.AgenticRoleTypeAssistant,
		ContentBlocks: []*schema.ContentBlock{
			schema.NewContentBlock(&schema.AssistantGenText{Text: text}),
		},
	}
}

func composeToolsConfig(tools ...tool.BaseTool) compose.ToolsNodeConfig {
	return compose.ToolsNodeConfig{Tools: tools}
}

func collectAllEvents[M MessageType](iter *AsyncIterator[*TypedAgentEvent[M]]) []*TypedAgentEvent[M] {
	var events []*TypedAgentEvent[M]
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		events = append(events, event)
	}
	return events
}

// TestEventSenderModelWrapper_ModifyAndFilter verifies event modification and nil-filtering for model Generate and Stream paths.
func TestEventSenderModelWrapper_ModifyAndFilter(t *testing.T) {
	t.Run("GenerateModifyAndFilterIntermediateToolCall", func(t *testing.T) {
		ctx := context.Background()
		mockModel := &seqChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("thinking", []schema.ToolCall{
					{ID: "call-1", Function: schema.FunctionCall{Name: "lookup", Arguments: `{}`}},
				}),
				schema.AssistantMessage("final answer", nil),
			},
		}
		capture := &eventSenderAfterAgentCapture[*schema.Message]{
			TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		}

		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "ModAgent",
			Description: "tests model event modification and filtering",
			Model:       mockModel,
			ToolsConfig: ToolsConfig{
				ToolsNodeConfig: composeToolsConfig(&eventSenderInvokableTool{name: "lookup", result: "tool-data"}),
			},
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderModelWrapper(WithEventModifier(func(_ context.Context, event *AgentEvent) *AgentEvent {
					if event.Output != nil && event.Output.MessageOutput != nil && event.Output.MessageOutput.Message != nil {
						if len(event.Output.MessageOutput.Message.ToolCalls) > 0 {
							return nil
						}
						event.Output.CustomizedOutput = "enriched-model"
					}
					return event
				})),
				capture,
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: false})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("hi")}))

		var modelEvents []*AgentEvent
		var toolEvents []*AgentEvent
		for _, e := range events {
			require.NoError(t, e.Err)
			if e.Output != nil && e.Output.MessageOutput != nil {
				switch e.Output.MessageOutput.Role {
				case schema.Assistant:
					modelEvents = append(modelEvents, e)
				case schema.Tool:
					toolEvents = append(toolEvents, e)
				}
			}
		}

		require.Len(t, modelEvents, 1, "intermediate tool-call assistant event should be filtered out")
		assert.Equal(t, "final answer", modelEvents[0].Output.MessageOutput.Message.Content)
		assert.Equal(t, "enriched-model", modelEvents[0].Output.CustomizedOutput)
		require.Len(t, toolEvents, 1)
		assert.Equal(t, int32(1), atomic.LoadInt32(&capture.callCount))
		assert.GreaterOrEqual(t, len(capture.getMessages()), 4, "state history should retain all messages even when an event is filtered")
	})

	t.Run("StreamTransformAndFilterClosesUnusedCopy", func(t *testing.T) {
		ctx := context.Background()
		mockModel := &mockStreamingModel{
			chunks: []*schema.Message{
				schema.AssistantMessage("hello ", nil),
				schema.AssistantMessage("world", nil),
			},
		}

		// Case 1: Wrap MessageStream via StreamReaderWithConvert.
		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "StreamModAgent",
			Description: "tests stream chunk modification",
			Model:       mockModel,
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderModelWrapper(WithEventModifier(func(_ context.Context, event *AgentEvent) *AgentEvent {
					orig := event.Output.MessageOutput.MessageStream
					event.Output.MessageOutput.MessageStream = schema.StreamReaderWithConvert(orig, func(msg *schema.Message) (*schema.Message, error) {
						cp := *msg
						cp.Content = "[" + cp.Content + "]"
						return &cp, nil
					})
					event.Output.CustomizedOutput = "stream-modified"
					return event
				})),
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: true})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("hi")}))
		require.Len(t, events, 1)
		require.NoError(t, events[0].Err)
		assert.Equal(t, "stream-modified", events[0].Output.CustomizedOutput)
		msg, err := events[0].Output.MessageOutput.GetMessage()
		require.NoError(t, err)
		assert.Equal(t, "[hello ][world]", msg.Content)

		// Case 2: Return nil for a streaming model event; dropped copy must be closed cleanly.
		capture := &eventSenderAfterAgentCapture[*schema.Message]{
			TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		}
		filterAgent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "StreamFilterAgent",
			Description: "tests stream nil filter",
			Model:       mockModel,
			OutputKey:   "final_stream_out",
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderModelWrapper(WithEventModifier(func(_ context.Context, _ *AgentEvent) *AgentEvent {
					return nil
				})),
				capture,
			},
		})
		require.NoError(t, err)

		r2 := NewRunner(ctx, RunnerConfig{Agent: filterAgent, EnableStreaming: true})
		events2 := collectAllEvents(r2.Run(ctx, []Message{schema.UserMessage("hi")}))
		assert.Empty(t, events2)
		assert.Equal(t, int32(1), atomic.LoadInt32(&capture.callCount))
		msgs := capture.getMessages()
		require.NotEmpty(t, msgs)
		assert.Equal(t, "hello world", msgs[len(msgs)-1].Content)
	})
}

// TestEventSenderModelWrapper_DisableSending verifies disabling default model events across no-tools and ReAct paths.
func TestEventSenderModelWrapper_DisableSending(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		modeName := "Generate"
		if streaming {
			modeName = "Stream"
		}

		t.Run("NoTools_"+modeName, func(t *testing.T) {
			ctx := context.Background()
			mockModel := &seqChatModel{
				responses: []*schema.Message{schema.AssistantMessage("silent answer", nil)},
			}
			capture := &eventSenderAfterAgentCapture[*schema.Message]{
				TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.Message]{},
				emitCustom:                        true,
			}

			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name:        "SilentNoTools",
				Description: "no-tools agent with disabled model event sending",
				Model:       mockModel,
				OutputKey:   "result_key",
				Handlers: []ChatModelAgentMiddleware{
					NewEventSenderModelWrapper(WithDisableEventSending()),
					capture,
				},
			})
			require.NoError(t, err)

			r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: streaming})
			events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("hello")}))

			require.Len(t, events, 1, "only manual SendEvent output should be emitted")
			require.NoError(t, events[0].Err)
			assert.Nil(t, events[0].Output.MessageOutput)
			assert.Equal(t, "manual-after-agent-event", events[0].Output.CustomizedOutput)
			assert.Equal(t, int32(1), atomic.LoadInt32(&capture.callCount))
			msgs := capture.getMessages()
			require.NotEmpty(t, msgs)
			assert.Equal(t, "silent answer", msgs[len(msgs)-1].Content)
		})

		t.Run("ReActWithTools_"+modeName, func(t *testing.T) {
			ctx := context.Background()
			mockModel := &seqChatModel{
				responses: []*schema.Message{
					schema.AssistantMessage("calling tool", []schema.ToolCall{
						{ID: "c1", Function: schema.FunctionCall{Name: "echo", Arguments: `{}`}},
					}),
					schema.AssistantMessage("done", nil),
				},
			}
			capture := &eventSenderAfterAgentCapture[*schema.Message]{
				TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.Message]{},
			}

			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name:        "SilentModelReAct",
				Description: "ReAct agent with disabled model events but default tool events",
				Model:       mockModel,
				ToolsConfig: ToolsConfig{
					ToolsNodeConfig: composeToolsConfig(&eventSenderInvokableTool{name: "echo", result: "echoed"}),
				},
				Handlers: []ChatModelAgentMiddleware{
					NewEventSenderModelWrapper(WithDisableEventSending()),
					capture,
				},
			})
			require.NoError(t, err)

			r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: streaming})
			events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("run")}))

			require.Len(t, events, 1, "only tool event should be emitted when model event sending is disabled")
			require.NoError(t, events[0].Err)
			require.NotNil(t, events[0].Output)
			require.NotNil(t, events[0].Output.MessageOutput)
			assert.Equal(t, schema.Tool, events[0].Output.MessageOutput.Role)
			assert.Equal(t, "echo", events[0].Output.MessageOutput.ToolName)
			assert.Equal(t, int32(1), atomic.LoadInt32(&capture.callCount))
		})
	}
}

// TestEventSenderModelWrapper_RetryAndFailover verifies event sender options interact cleanly with ShouldRetry and ModelFailoverConfig.
func TestEventSenderModelWrapper_RetryAndFailover(t *testing.T) {
	t.Run("GenerateShouldRetryWithDisableSending", func(t *testing.T) {
		ctx := context.Background()
		mockModel := &seqChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("bad output", nil),
				schema.AssistantMessage("good output", nil),
			},
		}

		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "RetrySilentAgent",
			Description: "tests ShouldRetry with disabled event sending",
			Model:       mockModel,
			ModelRetryConfig: &ModelRetryConfig{
				MaxRetries: 2,
				ShouldRetry: func(_ context.Context, rc *RetryContext) *RetryDecision {
					if rc.OutputMessage != nil && rc.OutputMessage.Content == "bad output" {
						return &RetryDecision{Retry: true}
					}
					return &RetryDecision{Retry: false}
				},
			},
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderModelWrapper(WithDisableEventSending()),
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: false})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("try")}))
		assert.Empty(t, events, "no model event should be emitted when disabled even with ShouldRetry")
		assert.Equal(t, int32(2), atomic.LoadInt32(&mockModel.callCount))
	})

	t.Run("GenerateShouldRetryWithModifierRunsOnlyOnAcceptedAttempt", func(t *testing.T) {
		ctx := context.Background()
		mockModel := &seqChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("bad output", nil),
				schema.AssistantMessage("good output", nil),
			},
		}
		var modCalls int32

		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "RetryModAgent",
			Description: "tests ShouldRetry with EventModifier",
			Model:       mockModel,
			ModelRetryConfig: &ModelRetryConfig{
				MaxRetries: 2,
				ShouldRetry: func(_ context.Context, rc *RetryContext) *RetryDecision {
					if rc.OutputMessage != nil && rc.OutputMessage.Content == "bad output" {
						return &RetryDecision{Retry: true}
					}
					return &RetryDecision{Retry: false}
				},
			},
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderModelWrapper(WithEventModifier(func(_ context.Context, event *AgentEvent) *AgentEvent {
					atomic.AddInt32(&modCalls, 1)
					event.Output.CustomizedOutput = "accepted-only"
					return event
				})),
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: false})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("try")}))
		require.Len(t, events, 1)
		require.NoError(t, events[0].Err)
		assert.Equal(t, int32(1), atomic.LoadInt32(&modCalls), "modifier must only run on accepted attempt")
		assert.Equal(t, "good output", events[0].Output.MessageOutput.Message.Content)
		assert.Equal(t, "accepted-only", events[0].Output.CustomizedOutput)
	})

	t.Run("StreamFailoverWithExplicitUserEventSender", func(t *testing.T) {
		ctx := context.Background()
		primary := &failingStreamChatModel{streamErr: errors.New("primary stream dropped")}
		backup := &mockStreamingModel{
			chunks: []*schema.Message{schema.AssistantMessage("backup-ok", nil)},
		}

		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "FailoverModAgent",
			Description: "tests explicit user EventSenderModelWrapper with ModelFailoverConfig",
			Model:       primary,
			ModelFailoverConfig: &ModelFailoverConfig[*schema.Message]{
				MaxRetries: 1,
				ShouldFailover: func(_ context.Context, _ *schema.Message, outputErr error) bool {
					return outputErr != nil
				},
				GetFailoverModel: func(_ context.Context, _ *FailoverContext[*schema.Message]) (model.BaseModel[*schema.Message], []*schema.Message, error) {
					return backup, nil, nil
				},
			},
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderModelWrapper(WithEventModifier(func(_ context.Context, event *AgentEvent) *AgentEvent {
					event.Output.CustomizedOutput = "failover-customized"
					return event
				})),
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: true})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("go")}))
		require.NotEmpty(t, events)

		var sawWillRetry bool
		var sawBackup bool
		for _, e := range events {
			require.NoError(t, e.Err)
			require.NotNil(t, e.Output)
			require.NotNil(t, e.Output.MessageOutput)
			assert.Equal(t, "failover-customized", e.Output.CustomizedOutput)
			if e.Output.MessageOutput.IsStreaming {
				var content string
				for {
					chunk, recvErr := e.Output.MessageOutput.MessageStream.Recv()
					if recvErr != nil {
						if errors.Is(recvErr, io.EOF) {
							break
						}
						var willRetry *WillRetryError
						if errors.As(recvErr, &willRetry) {
							sawWillRetry = true
						} else {
							t.Fatalf("unexpected non-WillRetryError from failed primary stream: %v", recvErr)
						}
						break
					}
					content += chunk.Content
				}
				if content == "backup-ok" {
					sawBackup = true
				}
			}
		}
		assert.True(t, sawWillRetry, "primary stream error should be wrapped as WillRetryError even with user EventSenderModelWrapper")
		assert.True(t, sawBackup, "backup stream output should be delivered")
	})
}

// TestEventSenderToolWrapper_AllToolKinds_ModifyFilterDisable verifies tool event modification, filtering, and disabling across all four tool interfaces and ReturnDirectly.
func TestEventSenderToolWrapper_AllToolKinds_ModifyFilterDisable(t *testing.T) {
	t.Run("ModifyFilterAndSyncMessageIDAcrossToolKinds", func(t *testing.T) {
		ctx := context.Background()
		mockModel := &seqChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("", []schema.ToolCall{
					{ID: "call-inv", Function: schema.FunctionCall{Name: "inv_tool", Arguments: `{}`}},
					{ID: "call-noisy", Function: schema.FunctionCall{Name: "noisy_tool", Arguments: `{}`}},
					{ID: "call-act", Function: schema.FunctionCall{Name: "action_tool", Arguments: `{}`}},
					{ID: "call-str", Function: schema.FunctionCall{Name: "str_tool", Arguments: `{}`}},
					{ID: "call-enh-inv", Function: schema.FunctionCall{Name: "enh_inv_tool", Arguments: `{}`}},
					{ID: "call-enh-str", Function: schema.FunctionCall{Name: "enh_str_tool", Arguments: `{}`}},
				}),
				schema.AssistantMessage("all tools done", nil),
			},
		}
		capture := &eventSenderAfterAgentCapture[*schema.Message]{
			TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		}

		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "ToolModAgent",
			Description: "tests tool event modifier across all 4 tool kinds",
			Model:       mockModel,
			ToolsConfig: ToolsConfig{
				ToolsNodeConfig: composeToolsConfig(
					&eventSenderInvokableTool{name: "inv_tool", result: "inv-res"},
					&eventSenderInvokableTool{name: "noisy_tool", result: "drop-me"},
					&eventSenderInvokableTool{name: "action_tool", result: "act-res", action: &AgentAction{CustomizedAction: "keep-me"}},
					&eventSenderStreamableTool{name: "str_tool", chunks: []string{"s1-", "s2"}, action: &AgentAction{CustomizedAction: "str-act"}},
					&eventSenderEnhancedInvokableTool{name: "enh_inv_tool", text: "enh-inv", action: &AgentAction{CustomizedAction: "enh-inv-act"}},
					&eventSenderEnhancedStreamableTool{name: "enh_str_tool", chunks: []string{"e1-", "e2"}, action: &AgentAction{CustomizedAction: "enh-str-act"}},
				),
			},
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderToolWrapper(WithEventModifier(func(_ context.Context, event *AgentEvent) *AgentEvent {
					if event.Output == nil || event.Output.MessageOutput == nil {
						return event
					}
					toolName := event.Output.MessageOutput.ToolName
					// Drop noisy_tool unless it carries an AgentAction.
					if toolName == "noisy_tool" && event.Action == nil {
						return nil
					}
					if toolName == "inv_tool" && event.Output.MessageOutput.Message != nil {
						typedSetMessageID(event.Output.MessageOutput.Message, "custom-inv-msg-id")
					}
					if toolName == "str_tool" && event.Output.MessageOutput.IsStreaming {
						orig := event.Output.MessageOutput.MessageStream
						event.Output.MessageOutput.MessageStream = schema.StreamReaderWithConvert(orig, func(msg *schema.Message) (*schema.Message, error) {
							cp := *msg
							cp.Content = "(" + cp.Content + ")"
							return &cp, nil
						})
					}
					event.Output.CustomizedOutput = "tool-mod:" + toolName
					return event
				})),
				capture,
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: false})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("call all")}))

		toolEventsByName := make(map[string]*AgentEvent)
		for _, e := range events {
			require.NoError(t, e.Err)
			if e.Output != nil && e.Output.MessageOutput != nil && e.Output.MessageOutput.Role == schema.Tool {
				toolEventsByName[e.Output.MessageOutput.ToolName] = e
			}
		}

		assert.NotContains(t, toolEventsByName, "noisy_tool", "filtered tool event must not be emitted")
		require.Contains(t, toolEventsByName, "inv_tool")
		require.Contains(t, toolEventsByName, "action_tool")
		require.Contains(t, toolEventsByName, "str_tool")
		require.Contains(t, toolEventsByName, "enh_inv_tool")
		require.Contains(t, toolEventsByName, "enh_str_tool")

		assert.Equal(t, "tool-mod:inv_tool", toolEventsByName["inv_tool"].Output.CustomizedOutput)
		assert.Equal(t, "custom-inv-msg-id", GetMessageID(toolEventsByName["inv_tool"].Output.MessageOutput.Message))
		require.NotNil(t, toolEventsByName["action_tool"].Action)
		assert.Equal(t, "keep-me", toolEventsByName["action_tool"].Action.CustomizedAction)
		require.NotNil(t, toolEventsByName["str_tool"].Action)
		assert.Equal(t, "str-act", toolEventsByName["str_tool"].Action.CustomizedAction)
		require.NotNil(t, toolEventsByName["enh_inv_tool"].Action)
		assert.Equal(t, "enh-inv-act", toolEventsByName["enh_inv_tool"].Action.CustomizedAction)
		require.NotNil(t, toolEventsByName["enh_str_tool"].Action)
		assert.Equal(t, "enh-str-act", toolEventsByName["enh_str_tool"].Action.CustomizedAction)

		strMsg, err := toolEventsByName["str_tool"].Output.MessageOutput.GetMessage()
		require.NoError(t, err)
		assert.Equal(t, "(s1-)(s2)", strMsg.Content)

		enhStrMsg, err := toolEventsByName["enh_str_tool"].Output.MessageOutput.GetMessage()
		require.NoError(t, err)
		require.NotEmpty(t, enhStrMsg.UserInputMultiContent)

		// Verify custom message ID was propagated into state.Messages.
		var foundSyncedID bool
		for _, m := range capture.getMessages() {
			if m.Role == schema.Tool && m.ToolName == "inv_tool" && GetMessageID(m) == "custom-inv-msg-id" {
				foundSyncedID = true
			}
		}
		assert.True(t, foundSyncedID, "custom tool message ID should sync to state.Messages")
	})

	t.Run("DisableSendingAcrossAllToolKindsAndReturnDirectly", func(t *testing.T) {
		ctx := context.Background()
		mockModel := &seqChatModel{
			responses: []*schema.Message{
				schema.AssistantMessage("", []schema.ToolCall{
					{ID: "c-inv", Function: schema.FunctionCall{Name: "inv_tool", Arguments: `{}`}},
					{ID: "c-str", Function: schema.FunctionCall{Name: "str_tool", Arguments: `{}`}},
					{ID: "c-einv", Function: schema.FunctionCall{Name: "enh_inv_tool", Arguments: `{}`}},
					{ID: "c-estr", Function: schema.FunctionCall{Name: "enh_str_tool", Arguments: `{}`}},
				}),
				schema.AssistantMessage("", []schema.ToolCall{
					{ID: "c-rd", Function: schema.FunctionCall{Name: "dynamic_rd", Arguments: `{}`}},
				}),
			},
		}
		capture := &eventSenderAfterAgentCapture[*schema.Message]{
			TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		}

		agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
			Name:        "ToolSilentAgent",
			Description: "tests disabling tool event sending with all tool kinds and ReturnDirectly",
			Model:       mockModel,
			OutputKey:   "rd_output",
			ToolsConfig: ToolsConfig{
				ToolsNodeConfig: composeToolsConfig(
					&eventSenderInvokableTool{name: "inv_tool", result: "inv-ok"},
					&eventSenderStreamableTool{name: "str_tool", chunks: []string{"a", "b"}},
					&eventSenderEnhancedInvokableTool{name: "enh_inv_tool", text: "einv-ok"},
					&eventSenderEnhancedStreamableTool{name: "enh_str_tool", chunks: []string{"x", "y"}},
					&eventSenderInvokableTool{name: "dynamic_rd", result: "direct-final", returnDirectly: true},
				),
			},
			Handlers: []ChatModelAgentMiddleware{
				NewEventSenderToolWrapper(WithDisableEventSending()),
				capture,
			},
		})
		require.NoError(t, err)

		r := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: false})
		events := collectAllEvents(r.Run(ctx, []Message{schema.UserMessage("go")}))

		var modelCount, toolCount int
		for _, e := range events {
			require.NoError(t, e.Err)
			if e.Output != nil && e.Output.MessageOutput != nil {
				switch e.Output.MessageOutput.Role {
				case schema.Assistant:
					modelCount++
				case schema.Tool:
					toolCount++
				}
			}
		}
		assert.Equal(t, 2, modelCount, "default model events should still be emitted")
		assert.Equal(t, 0, toolCount, "all tool events including ReturnDirectly must be suppressed")
		assert.Equal(t, int32(1), atomic.LoadInt32(&capture.callCount), "AfterAgent should still run after ReturnDirectly")
		msgs := capture.getMessages()
		require.NotEmpty(t, msgs)
		assert.Equal(t, "direct-final", msgs[len(msgs)-1].Content)
	})
}

// TestTypedEventSenderWrappers_AgenticMessage verifies NewTypedEventSenderModelWrapper and NewTypedEventSenderToolWrapper for *schema.AgenticMessage agents.
func TestTypedEventSenderWrappers_AgenticMessage(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		modeName := "Generate"
		if streaming {
			modeName = "Stream"
		}

		t.Run("ModifyAgenticModelAndToolEvents_"+modeName, func(t *testing.T) {
			ctx := context.Background()
			mockModel := &sequentialAgenticModel{
				responses: []*schema.AgenticMessage{
					agenticToolCallMsg("echo", "call-a1", `{"q":"hi"}`),
					agenticAssistantTextMsg("agentic-final"),
				},
			}

			agent, err := NewTypedChatModelAgent[*schema.AgenticMessage](ctx, &TypedChatModelAgentConfig[*schema.AgenticMessage]{
				Name:        "AgenticModAgent",
				Description: "tests generic event sender modifiers for AgenticMessage",
				Model:       mockModel,
				ToolsConfig: ToolsConfig{
					ToolsNodeConfig: composeToolsConfig(&agenticEchoTool{name: "echo"}),
				},
				Handlers: []TypedChatModelAgentMiddleware[*schema.AgenticMessage]{
					NewTypedEventSenderModelWrapper[*schema.AgenticMessage](
						WithTypedEventModifier[*schema.AgenticMessage](func(_ context.Context, event *TypedAgentEvent[*schema.AgenticMessage]) *TypedAgentEvent[*schema.AgenticMessage] {
							event.Output.CustomizedOutput = "agentic-model-mod"
							return event
						}),
					),
					NewTypedEventSenderToolWrapper[*schema.AgenticMessage](
						WithTypedEventModifier[*schema.AgenticMessage](func(_ context.Context, event *TypedAgentEvent[*schema.AgenticMessage]) *TypedAgentEvent[*schema.AgenticMessage] {
							event.Output.CustomizedOutput = "agentic-tool-mod"
							return event
						}),
					),
				},
			})
			require.NoError(t, err)

			r := NewTypedRunner[*schema.AgenticMessage](TypedRunnerConfig[*schema.AgenticMessage]{
				Agent:           agent,
				EnableStreaming: streaming,
			})
			events := collectAllEvents(r.Run(ctx, []*schema.AgenticMessage{schema.UserAgenticMessage("start")}))

			var modelModCount, toolModCount int
			for _, e := range events {
				require.NoError(t, e.Err)
				require.NotNil(t, e.Output)
				switch e.Output.CustomizedOutput {
				case "agentic-model-mod":
					modelModCount++
				case "agentic-tool-mod":
					toolModCount++
				}
			}
			assert.Equal(t, 2, modelModCount)
			assert.Equal(t, 1, toolModCount)
		})

		t.Run("DisableAgenticModelAndToolEvents_"+modeName, func(t *testing.T) {
			ctx := context.Background()
			mockModel := &sequentialAgenticModel{
				responses: []*schema.AgenticMessage{
					agenticToolCallMsg("echo", "call-a2", `{"q":"hi"}`),
					agenticAssistantTextMsg("agentic-silent-final"),
				},
			}
			capture := &eventSenderAfterAgentCapture[*schema.AgenticMessage]{
				TypedBaseChatModelAgentMiddleware: &TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]{},
				emitCustom:                        true,
			}

			agent, err := NewTypedChatModelAgent[*schema.AgenticMessage](ctx, &TypedChatModelAgentConfig[*schema.AgenticMessage]{
				Name:        "AgenticSilentAgent",
				Description: "tests disabling both model and tool events for AgenticMessage",
				Model:       mockModel,
				ToolsConfig: ToolsConfig{
					ToolsNodeConfig: composeToolsConfig(&agenticEchoTool{name: "echo"}),
				},
				Handlers: []TypedChatModelAgentMiddleware[*schema.AgenticMessage]{
					NewTypedEventSenderModelWrapper[*schema.AgenticMessage](WithTypedDisableEventSending[*schema.AgenticMessage]()),
					NewTypedEventSenderToolWrapper[*schema.AgenticMessage](WithTypedDisableEventSending[*schema.AgenticMessage]()),
					capture,
				},
			})
			require.NoError(t, err)

			r := NewTypedRunner[*schema.AgenticMessage](TypedRunnerConfig[*schema.AgenticMessage]{
				Agent:           agent,
				EnableStreaming: streaming,
			})
			events := collectAllEvents(r.Run(ctx, []*schema.AgenticMessage{schema.UserAgenticMessage("start")}))

			require.Len(t, events, 1, "only manual TypedSendEvent should be emitted")
			require.NoError(t, events[0].Err)
			assert.Equal(t, "manual-after-agent-event", events[0].Output.CustomizedOutput)
			assert.Equal(t, int32(1), atomic.LoadInt32(&capture.callCount))
		})
	}
}

type wrapErrorToolHandler struct {
	*BaseChatModelAgentMiddleware
	wrapErr error
}

func (h *wrapErrorToolHandler) WrapInvokableToolCall(_ context.Context, _ InvokableToolCallEndpoint, _ *ToolContext) (InvokableToolCallEndpoint, error) {
	return nil, h.wrapErr
}

func (h *wrapErrorToolHandler) WrapStreamableToolCall(_ context.Context, _ StreamableToolCallEndpoint, _ *ToolContext) (StreamableToolCallEndpoint, error) {
	return nil, h.wrapErr
}

func (h *wrapErrorToolHandler) WrapEnhancedInvokableToolCall(_ context.Context, _ EnhancedInvokableToolCallEndpoint, _ *ToolContext) (EnhancedInvokableToolCallEndpoint, error) {
	return nil, h.wrapErr
}

func (h *wrapErrorToolHandler) WrapEnhancedStreamableToolCall(_ context.Context, _ EnhancedStreamableToolCallEndpoint, _ *ToolContext) (EnhancedStreamableToolCallEndpoint, error) {
	return nil, h.wrapErr
}

// TestEventSender_EdgeCasesAndErrorBranches verifies defensive guards, error propagation, and fallback paths in event sender and retry wrappers.
func TestEventSender_EdgeCasesAndErrorBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("OptionAndHelperGuards", func(t *testing.T) {
		_ = NewEventSenderModelWrapper(nil)
		assert.Nil(t, eventMessageStream[*schema.Message](nil))
		assert.Nil(t, eventMessageStream(EventFromMessage(schema.AssistantMessage("plain", nil), nil, schema.Assistant, "")))
		assert.Nil(t, applyTypedEventModifier[*schema.Message](ctx, func(_ context.Context, e *AgentEvent) *AgentEvent { return e }, nil, nil))
		(&typedEventSenderModelWrapper[*schema.Message]{}).isEventSenderModelWrapper()
		(&typedEventSenderToolWrapper[*schema.Message]{}).isEventSenderToolWrapper()
		assert.False(t, hasUserEventSenderModelWrapper([]ChatModelAgentMiddleware{&BaseChatModelAgentMiddleware{}}))
		assert.Nil(t, textToFunctionToolResultBlocks(""))

		markAgenticMessageStreamingMeta(nil, 0)
		am := &schema.AgenticMessage{
			Role: schema.AgenticRoleTypeAssistant,
			ContentBlocks: []*schema.ContentBlock{
				nil,
				schema.NewContentBlock(&schema.AssistantGenText{Text: "ok"}),
			},
		}
		markAgenticMessageStreamingMeta(am, 2)
		require.NotNil(t, am.ContentBlocks[1].StreamingMeta)
		assert.Equal(t, 2, am.ContentBlocks[1].StreamingMeta.Index)
	})

	t.Run("DirectEventSenderModelErrorAndGuardBranches", func(t *testing.T) {
		okModel := &seqChatModel{responses: []*schema.Message{
			schema.AssistantMessage("m1", nil),
			schema.AssistantMessage("m2", nil),
			schema.AssistantMessage("m3", nil),
			schema.AssistantMessage("m4", nil),
			schema.AssistantMessage("m5", nil),
		}}
		w := NewEventSenderModelWrapper().(*typedEventSenderModelWrapper[*schema.Message])
		wrappedNilMC, err := w.WrapModel(ctx, okModel, nil)
		require.NoError(t, err)

		// Generate with retry slot but no execCtx: slot.emit must be a safe no-op.
		slot := &retryGenerateEventSlot{}
		msg, err := wrappedNilMC.Generate(withRetryGenerateEventSlot(ctx, slot), nil)
		require.NoError(t, err)
		assert.Equal(t, "m1", msg.Content)
		assert.True(t, slot.handled)
		require.NotNil(t, slot.emit)
		slot.emit()

		// Generate with retry slot and modifier returning nil.
		iterNilMod, genNilMod := NewAsyncIteratorPair[*AgentEvent]()
		wNilMod := NewEventSenderModelWrapper(WithEventModifier(func(_ context.Context, _ *AgentEvent) *AgentEvent { return nil })).(*typedEventSenderModelWrapper[*schema.Message])
		wrappedNilMod, err := wNilMod.WrapModel(ctx, okModel, nil)
		require.NoError(t, err)
		slotNilMod := &retryGenerateEventSlot{}
		ctxWithGen := withTypedChatModelAgentExecCtx(ctx, &chatModelAgentExecCtx{generator: genNilMod})
		_, err = wrappedNilMod.Generate(withRetryGenerateEventSlot(ctxWithGen, slotNilMod), nil)
		require.NoError(t, err)
		require.NotNil(t, slotNilMod.emit)
		slotNilMod.emit()
		genNilMod.Close()
		assert.Empty(t, collectAllEvents(iterNilMod))

		// Generate with suppressEventSend and no retry slot.
		suppressedCtx := withTypedChatModelAgentExecCtx(ctx, &chatModelAgentExecCtx{suppressEventSend: true})
		msg, err = wrappedNilMC.Generate(suppressedCtx, nil)
		require.NoError(t, err)
		assert.Equal(t, "m3", msg.Content)

		// Generate and Stream without execCtx/generator return descriptive errors.
		_, err = wrappedNilMC.Generate(ctx, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "generator is nil when sending event in Generate")

		_, err = wrappedNilMC.Stream(ctx, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "generator is nil when sending event in Stream")

		// Underlying model errors propagate in Generate and Stream.
		errModel := &failingStreamChatModel{streamErr: errors.New("boom")}
		wrappedErr, err := w.WrapModel(ctx, errModel, nil)
		require.NoError(t, err)
		_, err = wrappedErr.Generate(ctx, nil)
		require.ErrorContains(t, err, "boom")

		emptySeq := &seqChatModel{}
		wrappedStreamErr, err := w.WrapModel(ctx, emptySeq, nil)
		require.NoError(t, err)
		_, err = wrappedStreamErr.Stream(ctx, nil)
		require.Error(t, err)
	})

	t.Run("HandlersToToolMiddlewaresWrapErrors", func(t *testing.T) {
		wrapErr := errors.New("wrap failed")
		mws := handlersToToolMiddlewares([]ChatModelAgentMiddleware{
			&wrapErrorToolHandler{
				BaseChatModelAgentMiddleware: &BaseChatModelAgentMiddleware{},
				wrapErr:                      wrapErr,
			},
		})
		require.Len(t, mws, 1)
		in := &compose.ToolInput{Name: "t", CallID: "c", Arguments: "{}"}

		_, err := mws[0].Invokable(func(context.Context, *compose.ToolInput) (*compose.ToolOutput, error) {
			return &compose.ToolOutput{Result: "ok"}, nil
		})(ctx, in)
		assert.ErrorIs(t, err, wrapErr)

		_, err = mws[0].Streamable(func(context.Context, *compose.ToolInput) (*compose.StreamToolOutput, error) {
			return &compose.StreamToolOutput{Result: schema.StreamReaderFromArray([]string{"ok"})}, nil
		})(ctx, in)
		assert.ErrorIs(t, err, wrapErr)

		_, err = mws[0].EnhancedInvokable(func(context.Context, *compose.ToolInput) (*compose.EnhancedInvokableToolOutput, error) {
			return &compose.EnhancedInvokableToolOutput{Result: &schema.ToolResult{}}, nil
		})(ctx, in)
		assert.ErrorIs(t, err, wrapErr)

		_, err = mws[0].EnhancedStreamable(func(context.Context, *compose.ToolInput) (*compose.EnhancedStreamableToolOutput, error) {
			return &compose.EnhancedStreamableToolOutput{Result: schema.StreamReaderFromArray([]*schema.ToolResult{})}, nil
		})(ctx, in)
		assert.ErrorIs(t, err, wrapErr)
	})

	t.Run("ToolWrapperEndpointAndConversionErrors", func(t *testing.T) {
		w := NewEventSenderToolWrapper().(*typedEventSenderToolWrapper[*schema.Message])
		tCtx := &ToolContext{Name: "t", CallID: "c1"}
		endErr := errors.New("endpoint failed")

		invEp, err := w.WrapInvokableToolCall(ctx, func(context.Context, string, ...tool.Option) (string, error) {
			return "", endErr
		}, tCtx)
		require.NoError(t, err)
		_, err = invEp(ctx, "{}")
		assert.ErrorIs(t, err, endErr)

		strEp, err := w.WrapStreamableToolCall(ctx, func(context.Context, string, ...tool.Option) (*schema.StreamReader[string], error) {
			return nil, endErr
		}, tCtx)
		require.NoError(t, err)
		_, err = strEp(ctx, "{}")
		assert.ErrorIs(t, err, endErr)

		enhInvEp, err := w.WrapEnhancedInvokableToolCall(ctx, func(context.Context, *schema.ToolArgument, ...tool.Option) (*schema.ToolResult, error) {
			return nil, endErr
		}, tCtx)
		require.NoError(t, err)
		_, err = enhInvEp(ctx, &schema.ToolArgument{Text: "{}"})
		assert.ErrorIs(t, err, endErr)

		enhInvConvertErrEp, err := w.WrapEnhancedInvokableToolCall(ctx, func(context.Context, *schema.ToolArgument, ...tool.Option) (*schema.ToolResult, error) {
			return &schema.ToolResult{
				Parts: []schema.ToolOutputPart{{Type: schema.ToolPartType("invalid_part_type")}},
			}, nil
		}, tCtx)
		require.NoError(t, err)
		_, err = enhInvConvertErrEp(ctx, &schema.ToolArgument{Text: "{}"})
		require.Error(t, err)

		enhStrEp, err := w.WrapEnhancedStreamableToolCall(ctx, func(context.Context, *schema.ToolArgument, ...tool.Option) (*schema.StreamReader[*schema.ToolResult], error) {
			return nil, endErr
		}, tCtx)
		require.NoError(t, err)
		_, err = enhStrEp(ctx, &schema.ToolArgument{Text: "{}"})
		assert.ErrorIs(t, err, endErr)
	})

	t.Run("StandaloneRetryWrapperShouldRetryFallbackEmit", func(t *testing.T) {
		iter, gen := NewAsyncIteratorPair[*AgentEvent]()
		execCtx := withTypedChatModelAgentExecCtx(ctx, &chatModelAgentExecCtx{generator: gen})
		mockModel := &seqChatModel{responses: []*schema.Message{schema.AssistantMessage("standalone-ok", nil)}}
		rw := newTypedRetryModelWrapper[*schema.Message](mockModel, &ModelRetryConfig{
			MaxRetries: 1,
			ShouldRetry: func(_ context.Context, _ *RetryContext) *RetryDecision {
				return &RetryDecision{Retry: false}
			},
		})
		out, err := rw.Generate(execCtx, []Message{schema.UserMessage("hi")})
		gen.Close()
		require.NoError(t, err)
		assert.Equal(t, "standalone-ok", out.Content)

		events := collectAllEvents(iter)
		require.Len(t, events, 1)
		assert.Equal(t, "standalone-ok", events[0].Output.MessageOutput.Message.Content)
	})
}
