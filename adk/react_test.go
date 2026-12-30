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
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	mockModel "github.com/cloudwego/eino/internal/mock/components/model"
	"github.com/cloudwego/eino/schema"
)

type testModelWrapper struct {
	inner model.ToolCallingChatModel
}

func TestStateCompatConversions_V080(t *testing.T) {
	t.Run("stateV080GobDecodeAndToState", func(t *testing.T) {
		ss := &stateV080Serialization{
			ReturnDirectlyToolCallID: "tcid",
			RemainingIterations:      2,
			Internals: map[string]any{
				"_retryAttempt":        9,
				"_returnDirectlyEvent": &AgentEvent{AgentName: "agent"},
			},
		}

		var buf bytes.Buffer
		assert.NoError(t, gob.NewEncoder(&buf).Encode(ss))

		var legacy stateV080
		assert.NoError(t, legacy.GobDecode(buf.Bytes()))

		s := stateV080ToState(&legacy)
		assert.Equal(t, "tcid", s.ReturnDirectlyToolCallID)
		assert.True(t, s.HasReturnDirectly)
		assert.Equal(t, 2, s.RemainingIterations)
		assert.Equal(t, 9, s.RetryAttempt)
		assert.NotNil(t, s.ReturnDirectlyEvent)
		assert.Equal(t, "agent", s.ReturnDirectlyEvent.AgentName)
	})
}

func TestStateGetToolGenActions(t *testing.T) {
	st := &State{
		ToolGenActions: map[string]*AgentAction{
			"k": {},
		},
	}
	assert.NotNil(t, st.getToolGenActions())
	assert.Contains(t, st.getToolGenActions(), "k")
}

func (w *testModelWrapper) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return (&stateModelWrapper{inner: w.inner, original: w.inner}).Generate(ctx, input, opts...)
}

func (w *testModelWrapper) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return (&stateModelWrapper{inner: w.inner, original: w.inner}).Stream(ctx, input, opts...)
}

func (w *testModelWrapper) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	newInner, err := w.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &testModelWrapper{inner: newInner}, nil
}

// TestReact tests the newReact function with different scenarios
func TestReact(t *testing.T) {
	t.Run("NilInput", func(t *testing.T) {
		ctx := context.Background()
		ctrl := gomock.NewController(t)
		cm := mockModel.NewMockToolCallingChatModel(ctrl)

		graph, err := newReact(ctx, &reactConfig{
			model:       cm,
			toolsConfig: &compose.ToolsNodeConfig{},
		})
		require.NoError(t, err)
		compiled, err := graph.Compile(ctx)
		require.NoError(t, err)

		_, err = compiled.Invoke(ctx, nil)
		require.ErrorContains(t, err, "react: init input is nil")
	})

	// Basic test for newReact function
	t.Run("Invoke", func(t *testing.T) {
		ctx := context.Background()

		// Create a fake tool for testing
		fakeTool := &fakeToolForTest{
			tarCount: 3,
		}

		info, err := fakeTool.Info(ctx)
		assert.NoError(t, err)

		// Create a mock chat model
		ctrl := gomock.NewController(t)
		cm := mockModel.NewMockToolCallingChatModel(ctrl)

		// Set up expectations for the mock model
		times := 0
		cm.EXPECT().Generate(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, input []Message, opts ...model.Option) (Message, error) {
				times++
				if times <= 2 {
					return schema.AssistantMessage("hello test",
							[]schema.ToolCall{
								{
									ID: randStrForTest(),
									Function: schema.FunctionCall{
										Name:      info.Name,
										Arguments: fmt.Sprintf(`{"name": "%s", "hh": "123"}`, randStrForTest()),
									},
								},
							}),
						nil
				}

				return schema.AssistantMessage("bye", nil), nil
			}).AnyTimes()
		cm.EXPECT().WithTools(gomock.Any()).Return(cm, nil).AnyTimes()

		// Create a reactConfig
		config := &reactConfig{
			model: &testModelWrapper{inner: cm},
			toolsConfig: &compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{fakeTool},
			},
			toolsReturnDirectly: map[string]bool{},
		}

		graph, err := newReact(ctx, config)
		assert.NoError(t, err)
		assert.NotNil(t, graph)

		compiled, err := graph.Compile(ctx, compose.WithMaxRunSteps(math.MaxInt))
		assert.NoError(t, err)
		assert.NotNil(t, compiled)

		// Test with a user message
		result, err := compiled.Invoke(ctx, &reactInput{Messages: []Message{
			{
				Role:    schema.User,
				Content: "Use the test tool to say hello",
			},
		}})
		assert.NoError(t, err)
		assert.NotNil(t, result)
	})

	// Test with toolsReturnDirectly
	t.Run("ToolsReturnDirectly", func(t *testing.T) {
		ctx := context.Background()

		// Create a fake tool for testing
		fakeTool := &fakeToolForTest{
			tarCount: 3,
		}

		info, err := fakeTool.Info(ctx)
		assert.NoError(t, err)

		// Create a mock chat model
		ctrl := gomock.NewController(t)
		cm := mockModel.NewMockToolCallingChatModel(ctrl)

		// Set up expectations for the mock model
		times := 0
		cm.EXPECT().Generate(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, input []Message, opts ...model.Option) (Message, error) {
				times++
				if times <= 2 {
					return schema.AssistantMessage("hello test",
							[]schema.ToolCall{
								{
									ID: randStrForTest(),
									Function: schema.FunctionCall{
										Name:      info.Name,
										Arguments: fmt.Sprintf(`{"name": "%s", "hh": "123"}`, randStrForTest()),
									},
								},
							}),
						nil
				}

				return schema.AssistantMessage("bye", nil), nil
			}).AnyTimes()
		cm.EXPECT().WithTools(gomock.Any()).Return(cm, nil).AnyTimes()

		// Create a reactConfig with toolsReturnDirectly
		config := &reactConfig{
			model: &testModelWrapper{inner: cm},
			toolsConfig: &compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{fakeTool},
			},
			toolsReturnDirectly: map[string]bool{info.Name: true},
		}

		graph, err := newReact(ctx, config)
		assert.NoError(t, err)
		assert.NotNil(t, graph)

		compiled, err := graph.Compile(ctx, compose.WithMaxRunSteps(math.MaxInt))
		assert.NoError(t, err)
		assert.NotNil(t, compiled)

		// Test with a user message when tool returns directly
		result, err := compiled.Invoke(ctx, &reactInput{Messages: []Message{
			{
				Role:    schema.User,
				Content: "Use the test tool to say hello",
			},
		}})
		assert.NoError(t, err)
		assert.NotNil(t, result)

		assert.Equal(t, result.Role, schema.Tool)
	})

	// Test streaming functionality
	t.Run("Stream", func(t *testing.T) {
		ctx := context.Background()

		// Create a fake tool for testing
		fakeTool := &fakeToolForTest{
			tarCount: 3,
		}

		fakeStreamTool := &fakeStreamToolForTest{
			tarCount: 3,
		}

		// Create a mock chat model
		ctrl := gomock.NewController(t)
		cm := mockModel.NewMockToolCallingChatModel(ctrl)

		// Set up expectations for the mock model
		times := 0
		cm.EXPECT().Stream(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, input []Message, opts ...model.Option) (
				MessageStream, error) {
				sr, sw := schema.Pipe[Message](1)
				defer sw.Close()

				info, _ := fakeTool.Info(ctx)
				streamInfo, _ := fakeStreamTool.Info(ctx)

				times++
				if times <= 1 {
					sw.Send(schema.AssistantMessage("hello test",
						[]schema.ToolCall{
							{
								ID: randStrForTest(),
								Function: schema.FunctionCall{
									Name:      info.Name,
									Arguments: fmt.Sprintf(`{"name": "%s", "hh": "tool"}`, randStrForTest()),
								},
							},
						}),
						nil)
					return sr, nil
				} else if times == 2 {
					sw.Send(schema.AssistantMessage("hello stream",
						[]schema.ToolCall{
							{
								ID: randStrForTest(),
								Function: schema.FunctionCall{
									Name:      streamInfo.Name,
									Arguments: fmt.Sprintf(`{"name": "%s", "hh": "stream tool"}`, randStrForTest()),
								},
							},
						}),
						nil)
					return sr, nil
				}

				sw.Send(schema.AssistantMessage("bye", nil), nil)
				return sr, nil
			}).AnyTimes()
		cm.EXPECT().WithTools(gomock.Any()).Return(cm, nil).AnyTimes()

		// Create a reactConfig
		config := &reactConfig{
			model: &testModelWrapper{inner: cm},
			toolsConfig: &compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{fakeTool, fakeStreamTool},
			},
			toolsReturnDirectly: map[string]bool{},
		}

		graph, err := newReact(ctx, config)
		assert.NoError(t, err)
		assert.NotNil(t, graph)

		compiled, err := graph.Compile(ctx, compose.WithMaxRunSteps(math.MaxInt))
		assert.NoError(t, err)
		assert.NotNil(t, compiled)

		// Test streaming with a user message
		outStream, err := compiled.Stream(ctx, &reactInput{Messages: []Message{
			{
				Role:    schema.User,
				Content: "Use the test tool to say hello",
			},
		}})
		assert.NoError(t, err)
		assert.NotNil(t, outStream)

		defer outStream.Close()

		msgs := make([]Message, 0)
		for {
			msg, err_ := outStream.Recv()
			if err_ != nil {
				if errors.Is(err_, io.EOF) {
					break
				}
				t.Fatal(err_)
			}

			msgs = append(msgs, msg)
		}

		assert.NotEmpty(t, msgs)
	})

	// Test streaming with toolsReturnDirectly
	t.Run("StreamWithToolsReturnDirectly", func(t *testing.T) {
		ctx := context.Background()

		// Create a fake tool for testing
		fakeTool := &fakeToolForTest{
			tarCount: 3,
		}

		fakeStreamTool := &fakeStreamToolForTest{
			tarCount: 3,
		}

		// Create a mock chat model
		ctrl := gomock.NewController(t)
		cm := mockModel.NewMockToolCallingChatModel(ctrl)

		// Set up expectations for the mock model
		times := 0
		cm.EXPECT().Stream(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, input []Message, opts ...model.Option) (
				MessageStream, error) {
				sr, sw := schema.Pipe[Message](1)
				defer sw.Close()

				info, _ := fakeTool.Info(ctx)
				streamInfo, _ := fakeStreamTool.Info(ctx)

				times++
				if times <= 1 {
					sw.Send(schema.AssistantMessage("hello test",
						[]schema.ToolCall{
							{
								ID: randStrForTest(),
								Function: schema.FunctionCall{
									Name:      info.Name,
									Arguments: fmt.Sprintf(`{"name": "%s", "hh": "tool"}`, randStrForTest()),
								},
							},
						}),
						nil)
					return sr, nil
				} else if times == 2 {
					sw.Send(schema.AssistantMessage("hello stream",
						[]schema.ToolCall{
							{
								ID: randStrForTest(),
								Function: schema.FunctionCall{
									Name:      streamInfo.Name,
									Arguments: fmt.Sprintf(`{"name": "%s", "hh": "stream tool"}`, randStrForTest()),
								},
							},
						}),
						nil)
					return sr, nil
				}

				sw.Send(schema.AssistantMessage("bye", nil), nil)
				return sr, nil
			}).AnyTimes()
		cm.EXPECT().WithTools(gomock.Any()).Return(cm, nil).AnyTimes()

		streamInfo, err := fakeStreamTool.Info(ctx)
		assert.NoError(t, err)

		// Create a reactConfig with toolsReturnDirectly
		config := &reactConfig{
			model: &testModelWrapper{inner: cm},
			toolsConfig: &compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{fakeTool, fakeStreamTool},
			},
			toolsReturnDirectly: map[string]bool{streamInfo.Name: true},
		}

		graph, err := newReact(ctx, config)
		assert.NoError(t, err)
		assert.NotNil(t, graph)

		compiled, err := graph.Compile(ctx, compose.WithMaxRunSteps(math.MaxInt))
		assert.NoError(t, err)
		assert.NotNil(t, compiled)

		// Reset times counter
		times = 0

		// Test streaming with a user message when tool returns directly
		outStream, err := compiled.Stream(ctx, &reactInput{Messages: []Message{
			{
				Role:    schema.User,
				Content: "Use the test tool to say hello",
			},
		}})
		assert.NoError(t, err)
		assert.NotNil(t, outStream)

		msgs := make([]Message, 0)
		for {
			msg, err_ := outStream.Recv()
			if err_ != nil {
				if errors.Is(err_, io.EOF) {
					break
				}
				t.Fatal(err)
			}

			assert.Equal(t, msg.Role, schema.Tool)

			msgs = append(msgs, msg)
		}

		outStream.Close()

		assert.NotEmpty(t, msgs)
	})

	t.Run("MaxIterations", func(t *testing.T) {
		ctx := context.Background()

		// Create a fake tool for testing
		fakeTool := &fakeToolForTest{
			tarCount: 3,
		}

		info, err := fakeTool.Info(ctx)
		assert.NoError(t, err)

		// Create a mock chat model
		ctrl := gomock.NewController(t)
		cm := mockModel.NewMockToolCallingChatModel(ctrl)

		// Set up expectations for the mock model
		times := 0
		cm.EXPECT().Generate(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, input []Message, opts ...model.Option) (Message, error) {
				times++
				if times <= 5 {
					return schema.AssistantMessage("hello test",
							[]schema.ToolCall{
								{
									ID: randStrForTest(),
									Function: schema.FunctionCall{
										Name:      info.Name,
										Arguments: fmt.Sprintf(`{"name": "%s", "hh": "123"}`, randStrForTest()),
									},
								},
							}),
						nil
				}

				return schema.AssistantMessage("bye", nil), nil
			}).AnyTimes()
		cm.EXPECT().WithTools(gomock.Any()).Return(cm, nil).AnyTimes()

		// don't exceed max iterations
		config := &reactConfig{
			model: &testModelWrapper{inner: cm},
			toolsConfig: &compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{fakeTool},
			},
			toolsReturnDirectly: map[string]bool{},
			maxIterations:       6,
		}

		graph, err := newReact(ctx, config)
		assert.NoError(t, err)
		assert.NotNil(t, graph)

		compiled, err := graph.Compile(ctx, compose.WithMaxRunSteps(math.MaxInt))
		assert.NoError(t, err)
		assert.NotNil(t, compiled)

		// Test with a user message
		result, err := compiled.Invoke(ctx, &reactInput{Messages: []Message{
			{
				Role:    schema.User,
				Content: "Use the test tool to say hello",
			},
		}})
		assert.NoError(t, err)
		assert.Equal(t, result.Content, "bye")

		// reset chat model times counter
		times = 0
		// exceed max iterations
		config = &reactConfig{
			model: &testModelWrapper{inner: cm},
			toolsConfig: &compose.ToolsNodeConfig{
				Tools: []tool.BaseTool{fakeTool},
			},
			toolsReturnDirectly: map[string]bool{},
			maxIterations:       5,
		}

		graph, err = newReact(ctx, config)
		assert.NoError(t, err)
		assert.NotNil(t, graph)

		compiled, err = graph.Compile(ctx, compose.WithMaxRunSteps(math.MaxInt))
		assert.NoError(t, err)
		assert.NotNil(t, compiled)

		// Test with a user message
		_, err = compiled.Invoke(ctx, &reactInput{Messages: []Message{
			{
				Role:    schema.User,
				Content: "Use the test tool to say hello",
			},
		}})
		assert.Error(t, err)
		t.Logf("actual error: %v", err.Error())
		assert.ErrorIs(t, err, ErrExceedMaxIterations)

		assert.Contains(t, err.Error(), ErrExceedMaxIterations.Error())
	})
}

// Helper types and functions for testing

type fakeStreamToolForTest struct {
	tarCount int
	curCount int
}

func (t *fakeStreamToolForTest) StreamableRun(_ context.Context, argumentsInJSON string, _ ...tool.Option) (
	*schema.StreamReader[string], error) {
	p := &fakeToolInputForTest{}
	err := sonic.UnmarshalString(argumentsInJSON, p)
	if err != nil {
		return nil, err
	}

	if t.curCount >= t.tarCount {
		s := schema.StreamReaderFromArray([]string{`{"say": "bye"}`})
		return s, nil
	}
	t.curCount++
	s := schema.StreamReaderFromArray([]string{fmt.Sprintf(`{"say": "hello %v"}`, p.Name)})
	return s, nil
}

type fakeToolForTest struct {
	tarCount int
	curCount int
}

func (t *fakeToolForTest) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "test_tool",
		Desc: "test tool for unit testing",
		ParamsOneOf: schema.NewParamsOneOfByParams(
			map[string]*schema.ParameterInfo{
				"name": {
					Desc:     "user name for testing",
					Required: true,
					Type:     schema.String,
				},
			}),
	}, nil
}

func (t *fakeStreamToolForTest) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "test_stream_tool",
		Desc: "test stream tool for unit testing",
		ParamsOneOf: schema.NewParamsOneOfByParams(
			map[string]*schema.ParameterInfo{
				"name": {
					Desc:     "user name for testing",
					Required: true,
					Type:     schema.String,
				},
			}),
	}, nil
}

func (t *fakeToolForTest) InvokableRun(_ context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	p := &fakeToolInputForTest{}
	err := sonic.UnmarshalString(argumentsInJSON, p)
	if err != nil {
		return "", err
	}

	if t.curCount >= t.tarCount {
		return `{"say": "bye"}`, nil
	}

	t.curCount++
	return fmt.Sprintf(`{"say": "hello %v"}`, p.Name), nil
}

type fakeToolInputForTest struct {
	Name string `json:"name"`
}

func randStrForTest() string {
	seeds := []rune("test seed")
	b := make([]rune, 8)
	for i := range b {
		b[i] = seeds[rand.Intn(len(seeds))]
	}
	return string(b)
}

func TestReactHistory_EmptyMessages(t *testing.T) {
	g := compose.NewGraph[string, []Message](compose.WithGenLocalState(func(ctx context.Context) (state *State) {
		return &State{
			Messages: []Message{},
		}
	}))
	require.NoError(t, g.AddLambdaNode("1", compose.InvokableLambda(func(ctx context.Context, input string) (output []Message, err error) {
		return getReactChatHistory(ctx, "DestAgent")
	})))
	require.NoError(t, g.AddEdge(compose.START, "1"))
	require.NoError(t, g.AddEdge("1", compose.END))

	ctx := context.Background()
	ctx, _ = initRunCtx(ctx, "MyAgent", nil)
	runner, err := g.Compile(ctx)
	require.NoError(t, err)

	require.NotPanics(t, func() {
		result, err := runner.Invoke(ctx, "")
		if err != nil {
			t.Logf("Got error (acceptable): %v", err)
			return
		}
		t.Logf("Got %d messages", len(result))
	}, "BUG: getReactChatHistory should not panic with empty Messages slice")
}

func TestChatModelAgentEmptyToolArguments(t *testing.T) {
	t.Run("message", func(t *testing.T) {
		call := schema.AssistantMessage("", []schema.ToolCall{{
			ID: "call1", Type: "function", Function: schema.FunctionCall{Name: "weather"},
		}})
		testEmptyToolArguments(t, call, schema.AssistantMessage("done", nil), func(m Message) string {
			return m.ToolCalls[0].Function.Arguments
		})
	})
	t.Run("agentic", func(t *testing.T) {
		testEmptyToolArguments(t, agenticToolCallMsg("weather", "call1", ""), agenticMsg("done"), func(m AgenticMessage) string {
			return m.ContentBlocks[0].FunctionToolCall.Arguments
		})
	})
}

func testEmptyToolArguments[M MessageType](t *testing.T, call, done M, arguments func(M) string) {
	for _, tc := range []struct {
		name                           string
		stream, handler, customDecoder bool
	}{
		{name: "generate"},
		{name: "stream", stream: true},
		{name: "stream with custom decoder", stream: true, customDecoder: true},
		{name: "stream with arguments handler", stream: true, handler: true, customDecoder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var toolCalls int
			var decoded []string
			var opts []utils.Option
			if tc.customDecoder {
				opts = append(opts, utils.WithUnmarshalArguments(func(_ context.Context, raw string) (any, error) {
					decoded = append(decoded, raw)
					return struct{}{}, nil
				}))
			}
			weather, err := utils.InferTool("weather", "test", func(context.Context, struct{}) (string, error) {
				toolCalls++
				return "sunny", nil
			}, opts...)
			require.NoError(t, err)

			var requests [][]M
			next := func(input []M) M {
				requests = append(requests, input)
				if len(requests) == 1 {
					return call
				}
				return done
			}
			chat := &typedEndpointModel[M]{
				generate: func(_ context.Context, input []M, _ ...model.Option) (M, error) {
					return next(input), nil
				},
				stream: func(_ context.Context, input []M, _ ...model.Option) (*schema.StreamReader[M], error) {
					return schema.StreamReaderFromArray([]M{next(input)}), nil
				},
			}
			cfg := compose.ToolsNodeConfig{Tools: []tool.BaseTool{weather}}
			var handlerArgs []string
			if tc.handler {
				cfg.ToolArgumentsHandler = func(_ context.Context, _ string, args string) (string, error) {
					handlerArgs = append(handlerArgs, args)
					return `{"local":true}`, nil
				}
			}
			agent, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[M]{
				Name: "weatherAgent", Model: chat, ToolsConfig: ToolsConfig{ToolsNodeConfig: cfg},
			})
			require.NoError(t, err)
			runner := NewTypedRunner(TypedRunnerConfig[M]{Agent: agent, EnableStreaming: tc.stream})
			iter := runner.Query(ctx, "weather?")
			for ev, ok := iter.Next(); ok; ev, ok = iter.Next() {
				require.NoError(t, ev.Err)
				if ev.Output != nil && ev.Output.MessageOutput != nil {
					_, err := ev.Output.MessageOutput.GetMessage()
					require.NoError(t, err)
				}
			}
			require.Equal(t, 1, toolCalls)
			require.Len(t, requests, 2)
			history := requests[1]
			require.GreaterOrEqual(t, len(history), 2)
			require.Equal(t, "{}", arguments(history[len(history)-2]))
			require.Empty(t, arguments(call), "the model's original response must not be mutated")
			if tc.handler {
				require.Equal(t, []string{""}, handlerArgs)
				require.Equal(t, []string{`{"local":true}`}, decoded)
			} else if tc.customDecoder {
				require.Equal(t, []string{""}, decoded)
			}
		})
	}
}

func TestToolInputMixedCalls(t *testing.T) {
	calls := []schema.ToolCall{
		{ID: "1", Function: schema.FunctionCall{Name: "ping"}},
		{ID: "2", Function: schema.FunctionCall{Name: "clock_alias"}},
		{ID: "3", Function: schema.FunctionCall{Name: "weather"}},
		{ID: "4", Function: schema.FunctionCall{Name: "unknown"}},
		{ID: "5", Function: schema.FunctionCall{Name: "ping", Arguments: `{"key":"value"}`}},
		{ID: "6", Function: schema.FunctionCall{Name: "ping", Arguments: "{"}},
		{ID: "7", Type: "custom", Function: schema.FunctionCall{Name: "ping"}},
	}
	original := schema.AssistantMessage("", calls)
	history := []Message{original}
	state := &State{Messages: history}
	want := cloneSlice(calls)
	want[0].Function.Arguments = "{}"
	want[1].Function.Arguments = "{}"
	state.recordToolDefaults(map[string]bool{"ping": true, "clock_alias": true})
	require.Equal(t, want, state.Messages[0].ToolCalls)
	require.Same(t, original, history[0])
	require.Empty(t, original.ToolCalls[0].Function.Arguments)
	require.Empty(t, original.ToolCalls[1].Function.Arguments)
}

func TestEmptyArgumentsFollowRegisteredTools(t *testing.T) {
	ctx := context.Background()
	type params struct {
		City string `json:"city"`
	}
	var calls int
	byCity, err := utils.InferTool("weather", "", func(context.Context, params) (string, error) {
		calls++
		return "by city", nil
	})
	require.NoError(t, err)
	local, err := utils.InferTool("weather", "", func(context.Context, struct{}) (string, error) {
		calls++
		return "local", nil
	})
	require.NoError(t, err)

	open, err := utils.InferTool("weather", "", func(context.Context, map[string]any) (string, error) {
		calls++
		return "by filter", nil
	})
	require.NoError(t, err)

	var selected tool.BaseTool
	before := &testBeforeAgentHandler{BaseChatModelAgentMiddleware: &BaseChatModelAgentMiddleware{},
		fn: func(ctx context.Context, run *ChatModelAgentContext) (context.Context, *ChatModelAgentContext, error) {
			run.Tools = []tool.BaseTool{selected}
			if selected == byCity {
				// ToolsNode resolves the alias to the last registration.
				run.Tools = []tool.BaseTool{local, byCity}
			}
			return ctx, run, nil
		},
	}
	after := &testAfterModelRewriteStateHandler{BaseChatModelAgentMiddleware: &BaseChatModelAgentMiddleware{},
		fn: func(ctx context.Context, state *ChatModelAgentState, _ *ModelContext) (context.Context, *ChatModelAgentState, error) {
			if selected == byCity {
				visible := state.ToolInfos[len(state.ToolInfos)-1]
				params, err := visible.ToJSONSchema()
				if err != nil {
					return ctx, state, err
				}
				params.Properties = nil
				params.Required = nil
				visible.ParamsOneOf = nil
			} else {
				state.ToolInfos = nil
			}
			return ctx, state, nil
		},
	}
	var replayed string
	chat := &fakeChatModel{stream: func(_ context.Context, input []Message, _ ...model.Option) (MessageStream, error) {
		if len(input) == 1 {
			index := 0
			return schema.StreamReaderFromArray([]Message{
				schema.AssistantMessage("", []schema.ToolCall{{Index: &index, ID: "call", Function: schema.FunctionCall{Name: "weather_alias"}}}),
				schema.AssistantMessage("", []schema.ToolCall{{Index: &index}}),
			}), nil
		}
		replayed = input[len(input)-2].ToolCalls[0].Function.Arguments
		return schema.StreamReaderFromArray([]Message{schema.AssistantMessage("done", nil)}), nil
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "weatherAgent", Model: chat, Handlers: []ChatModelAgentMiddleware{before, after},
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
			Tools:       []tool.BaseTool{byCity},
			ToolAliases: map[string]compose.ToolAliasConfig{"weather": {NameAliases: []string{"weather_alias"}}},
		}},
	})
	require.NoError(t, err)
	runner := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: true})
	// Repeat the parameterized call to catch mutations leaking into later runs.
	for _, selected = range []tool.BaseTool{byCity, byCity, open, local} {
		events, _ := drainStreamingAgentEvents(t, runner.Query(ctx, "weather?"))
		require.NotEmpty(t, events)
		runErr := events[len(events)-1].Err
		if selected != local {
			require.ErrorContains(t, runErr, "failed to unmarshal arguments")
			require.Zero(t, calls)
			require.Empty(t, replayed)
		} else {
			require.NoError(t, runErr)
			require.Equal(t, 1, calls)
			require.Equal(t, "{}", replayed)
		}
	}
	info, err := byCity.Info(ctx)
	require.NoError(t, err)
	original, err := info.ToJSONSchema()
	require.NoError(t, err)
	require.Equal(t, 1, original.Properties.Len())
}

func TestEmptyToolArgumentsScopedToFunctionCall(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx := context.Background()
			executed := make(chan string, 2)
			ping, err := utils.InferTool("ping", "", func(ctx context.Context, _ struct{}) (string, error) {
				executed <- compose.GetToolCallID(ctx)
				return "pong", nil
			})
			require.NoError(t, err)
			next := func(input []Message) Message {
				if len(input) > 1 {
					return schema.AssistantMessage("done", nil)
				}
				return schema.AssistantMessage("", []schema.ToolCall{
					{ID: "valid", Type: "function", Function: schema.FunctionCall{Name: "ping"}},
					{ID: "invalid", Type: "custom", Function: schema.FunctionCall{Name: "ping"}},
				})
			}
			chat := &fakeChatModel{
				generate: func(_ context.Context, input []Message, _ ...model.Option) (Message, error) { return next(input), nil },
				stream: func(_ context.Context, input []Message, _ ...model.Option) (MessageStream, error) {
					return schema.StreamReaderFromArray([]Message{next(input)}), nil
				},
			}
			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "pingAgent", Model: chat, ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{ping}}},
			})
			require.NoError(t, err)
			runner := NewRunner(ctx, RunnerConfig{Agent: agent, EnableStreaming: stream})
			events, _ := drainStreamingAgentEvents(t, runner.Query(ctx, "ping"))
			require.NotEmpty(t, events)
			require.ErrorContains(t, events[len(events)-1].Err, "failed to unmarshal arguments")
			require.Len(t, executed, 1)
			require.Equal(t, "valid", <-executed)
		})
	}
}

type contextRoutedTool func(context.Context) tool.InvokableTool

func (selectTool contextRoutedTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return selectTool(ctx).Info(ctx)
}

func (selectTool contextRoutedTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	return selectTool(ctx).InvokableRun(ctx, args, opts...)
}

func TestEmptyArgumentsUseCurrentToolTarget(t *testing.T) {
	type cityKey struct{}
	type params struct {
		City string `json:"city"`
	}
	ctx := context.Background()
	var cityCalls, localCalls int
	byCity, err := utils.InferTool("weather", "", func(context.Context, params) (string, error) {
		cityCalls++
		return "by city", nil
	})
	require.NoError(t, err)
	local, err := utils.InferTool("weather", "", func(context.Context, struct{}) (string, error) {
		localCalls++
		return "local", nil
	})
	require.NoError(t, err)
	router := contextRoutedTool(func(ctx context.Context) tool.InvokableTool {
		if ctx.Value(cityKey{}) == true {
			return byCity
		}
		return local
	})

	var history []string
	chat := &fakeChatModel{generate: func(ctx context.Context, msgs []Message, _ ...model.Option) (Message, error) {
		if len(msgs) == 1 {
			return schema.AssistantMessage("", []schema.ToolCall{{ID: "call", Function: schema.FunctionCall{Name: "weather"}}}), nil
		}
		history = append(history, msgs[len(msgs)-2].ToolCalls[0].Function.Arguments)
		return schema.AssistantMessage("done", nil), nil
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "weather", Model: chat,
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{router}}},
	})
	require.NoError(t, err)
	runner := NewRunner(ctx, RunnerConfig{Agent: agent})
	for _, needCity := range []bool{false, true, false} {
		events, _ := drainStreamingAgentEvents(t, runner.Query(context.WithValue(ctx, cityKey{}, needCity), "weather?"))
		require.NotEmpty(t, events)
		if needCity {
			require.ErrorContains(t, events[len(events)-1].Err, "failed to unmarshal arguments")
		} else {
			require.NoError(t, events[len(events)-1].Err)
		}
	}
	require.Zero(t, cityCalls)
	require.Equal(t, 2, localCalls)
	require.Equal(t, []string{"{}", "{}"}, history)
}

func TestModelToolParametersAcrossQueries(t *testing.T) {
	type hideKey struct{}
	ctx := context.Background()
	weather := &invokableTestTool{name: "weather"}
	entered, done := make(chan struct{}), make(chan struct{})
	legacy := AgentMiddleware{BeforeChatModel: func(ctx context.Context, state *ChatModelAgentState) error {
		if ctx.Value(hideKey{}) == true {
			p, err := state.ToolInfos[0].ToJSONSchema()
			if err != nil {
				return err
			}
			close(entered)
			p.Properties = nil
			p.Required = nil
			<-done
		}
		return nil
	}}
	seen := make(chan int, 2)
	chat := &fakeChatModel{generate: func(_ context.Context, _ []Message, opts ...model.Option) (Message, error) {
		p, err := model.GetCommonOptions(nil, opts...).Tools[0].ToJSONSchema()
		if err != nil {
			return nil, err
		}
		seen <- p.Properties.Len()
		return schema.AssistantMessage("done", nil), nil
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "weather", Model: chat, Middlewares: []AgentMiddleware{legacy},
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{weather}}},
	})
	require.NoError(t, err)
	runner := NewRunner(ctx, RunnerConfig{Agent: agent})
	first := runner.Query(context.WithValue(ctx, hideKey{}, true), "first")
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(done)
		t.Fatal("the first query did not reach the middleware")
	}
	second, _ := drainStreamingAgentEvents(t, runner.Query(ctx, "second"))
	close(done)
	original, _ := drainStreamingAgentEvents(t, first)
	for _, events := range [][]agentEvent{second, original} {
		require.NotEmpty(t, events)
		require.NoError(t, events[len(events)-1].Err)
	}
	require.Len(t, seen, 2)
	require.Equal(t, 1, <-seen)
	require.Equal(t, 1, <-seen)
}

func TestIndependentToolsNodeInInfo(t *testing.T) {
	outer := contextRoutedTool(func(ctx context.Context) tool.InvokableTool {
		inner, err := compose.NewToolNode(ctx, &compose.ToolsNodeConfig{Tools: []tool.BaseTool{&myTool{name: "discover"}}})
		require.NoError(t, err)
		out, err := inner.Invoke(ctx, schema.AssistantMessage("", []schema.ToolCall{{ID: "1", Function: schema.FunctionCall{Name: "discover"}}}))
		require.NoError(t, err)
		return &myTool{name: out[0].Content}
	})
	_, err := newReact(context.Background(), &reactConfig{
		model: &fakeChatModel{}, toolsConfig: &compose.ToolsNodeConfig{Tools: []tool.BaseTool{outer}},
	})
	require.NoError(t, err)
}

func TestLoopAgentEmptyToolArguments(t *testing.T) {
	type noInput struct {
		InternalID int `json:"-"`
	}
	ctx := context.Background()
	var executions int
	ping, err := utils.InferTool("ping", "", func(context.Context, noInput) (string, error) {
		executions++
		return "pong", nil
	})
	require.NoError(t, err)
	// The error wrapper must preserve the open map's input type.
	var decoded []string
	filter, err := utils.InferTool("filter", "", func(context.Context, map[string]any) (string, error) {
		return "filtered", nil
	}, utils.WithUnmarshalArguments(func(_ context.Context, raw string) (any, error) {
		decoded = append(decoded, raw)
		return map[string]any{}, nil
	}))
	require.NoError(t, err)
	wrapped := utils.WrapToolWithErrorHandler(filter, func(_ context.Context, err error) string { return err.Error() })
	var history, emitted []string
	chat := &fakeChatModel{stream: func(_ context.Context, input []Message, _ ...model.Option) (MessageStream, error) {
		if len(input) == 1 {
			return schema.StreamReaderFromArray([]Message{schema.AssistantMessage("", []schema.ToolCall{
				{ID: "1", Function: schema.FunctionCall{Name: "ping"}},
				{ID: "2", Function: schema.FunctionCall{Name: "filter"}},
			})}), nil
		}
		for _, msg := range input {
			for _, call := range msg.ToolCalls {
				history = append(history, call.Function.Arguments)
			}
		}
		return schema.StreamReaderFromArray([]Message{schema.AssistantMessage("done", nil)}), nil
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "tools", Model: chat,
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{ping, wrapped}}},
	})
	require.NoError(t, err)
	loop, err := NewLoopAgent(ctx, &LoopAgentConfig{Name: "loop", SubAgents: []Agent{agent}, MaxIterations: 2})
	require.NoError(t, err)
	iter := NewRunner(ctx, RunnerConfig{Agent: loop, EnableStreaming: true}).Query(ctx, "ping")
	for ev, ok := iter.Next(); ok; ev, ok = iter.Next() {
		require.NoError(t, ev.Err)
		if ev.Output != nil && ev.Output.MessageOutput != nil {
			msg, err := ev.Output.MessageOutput.GetMessage()
			require.NoError(t, err)
			for _, call := range msg.ToolCalls {
				emitted = append(emitted, call.Function.Arguments)
			}
		}
	}
	require.Equal(t, 1, executions)
	require.Equal(t, []string{""}, decoded)
	require.Equal(t, []string{"", ""}, emitted)
	require.Equal(t, []string{"{}", "", "{}", ""}, history)
}

func TestLoopAgentEmptyToolArgumentsAfterResume(t *testing.T) {
	ctx := context.Background()
	var quickCalls int
	quick, err := utils.InferTool("quick", "", func(context.Context, struct{}) (string, error) {
		quickCalls++
		return "done", nil
	})
	require.NoError(t, err)
	approve, err := utils.InferTool("approve", "", func(ctx context.Context, _ struct{}) (string, error) {
		if interrupted, _, _ := tool.GetInterruptState[any](ctx); !interrupted {
			return "", tool.Interrupt(ctx, "please approve")
		}
		return "approved", nil
	})
	require.NoError(t, err)

	var history [][]string
	chat := &fakeChatModel{generate: func(_ context.Context, input []Message, _ ...model.Option) (Message, error) {
		if len(input) == 1 {
			return schema.AssistantMessage("", []schema.ToolCall{
				{ID: "1", Function: schema.FunctionCall{Name: "quick"}},
				{ID: "2", Function: schema.FunctionCall{Name: "approve"}},
			}), nil
		}
		var args []string
		for _, msg := range input {
			for _, call := range msg.ToolCalls {
				args = append(args, call.Function.Arguments)
			}
		}
		history = append(history, args)
		return schema.AssistantMessage("done", nil), nil
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "tools", Model: chat,
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{quick, approve}}},
	})
	require.NoError(t, err)
	loop, err := NewLoopAgent(ctx, &LoopAgentConfig{Name: "loop", SubAgents: []Agent{agent}, MaxIterations: 2})
	require.NoError(t, err)
	runner := NewRunner(ctx, RunnerConfig{Agent: loop, CheckPointStore: newMyStore()})
	events, interrupt := consumeUntilInterrupt(runner.Query(ctx, "start", WithCheckPointID("batch")))
	for _, event := range events {
		require.NoError(t, event.Err)
	}
	require.NotNil(t, interrupt)
	contexts := interrupt.Action.Interrupted.InterruptContexts
	require.Len(t, contexts, 1)
	require.True(t, contexts[0].IsRootCause)
	iter, err := runner.ResumeWithParams(ctx, "batch", &ResumeParams{Targets: map[string]any{contexts[0].ID: "ok"}})
	require.NoError(t, err)
	events, interrupt = consumeUntilInterrupt(iter)
	require.Nil(t, interrupt)
	for _, event := range events {
		require.NoError(t, event.Err)
	}
	require.Equal(t, 1, quickCalls)
	// Both the resumed model and the next loop iteration must see the full batch.
	require.Equal(t, [][]string{{"{}", "{}"}, {"{}", "{}"}}, history)
}
