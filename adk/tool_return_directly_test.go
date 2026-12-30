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
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
)

type dynamicDirectTool struct {
	run func(context.Context, string) (string, error)
}

func (*dynamicDirectTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "dynamic", Desc: "optionally return directly"}, nil
}
func (d *dynamicDirectTool) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	if d.run != nil {
		return d.run(ctx, args)
	}
	if args == `"direct"` {
		if err := SetToolReturnDirectly(ctx); err != nil {
			return "", err
		}
	}
	return "result:" + args, nil
}
func (d *dynamicDirectTool) StreamableRun(ctx context.Context, args string, opts ...tool.Option) (*schema.StreamReader[string], error) {
	result, err := d.InvokableRun(ctx, args, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]string{result}), nil
}

type dynamicDirectModel[M MessageType] struct {
	responses []M
	calls     int
}

func (m *dynamicDirectModel[M]) Generate(context.Context, []M, ...model.Option) (M, error) {
	m.calls++
	if m.calls > len(m.responses) {
		var zero M
		return zero, fmt.Errorf("unexpected model call")
	}
	return m.responses[m.calls-1], nil
}
func (m *dynamicDirectModel[M]) Stream(ctx context.Context, in []M, opts ...model.Option) (*schema.StreamReader[M], error) {
	msg, err := m.Generate(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]M{msg}), nil
}
func TestSetToolReturnDirectly(t *testing.T) {
	require.Error(t, SetToolReturnDirectly(context.Background()))
	t.Run("Message", func(t *testing.T) {
		testDynamicDirect(t, func(args string) *schema.Message {
			return schema.AssistantMessage("", []schema.ToolCall{{ID: "dynamic-call", Function: schema.FunctionCall{Name: "dynamic", Arguments: args}}})
		}, schema.AssistantMessage("continued", nil), func(m *schema.Message) string { return m.ToolCallID })
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		testDynamicDirect(t, func(args string) *schema.AgenticMessage { return agenticToolCallMsg("dynamic", "dynamic-call", args) }, &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}, func(m *schema.AgenticMessage) string { _, id := extractToolIdentifiers(m); return id })
	})
}
func testDynamicDirect[M MessageType](t *testing.T, call func(string) M, final M, callID func(M) string) {
	for _, stream := range []bool{false, true} {
		for _, direct := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%v/direct=%v", stream, direct), func(t *testing.T) {
				args := `"continue"`
				if direct {
					args = `"direct"`
				}
				mdl := &dynamicDirectModel[M]{responses: []M{call(args), final}}
				agent, err := NewTypedChatModelAgent(context.Background(), &TypedChatModelAgentConfig[M]{Name: "test", Description: "test", Model: mdl, ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{&dynamicDirectTool{}}}}})
				require.NoError(t, err)
				// Reuse the agent to check that the request is scoped to a run.
				for i := 0; i < 2; i++ {
					mdl.calls = 0
					// The second run must continue even after a direct first run.
					if i == 1 {
						mdl.responses[0] = call(`"continue"`)
					}
					iter := agent.Run(context.Background(), &TypedAgentInput[M]{EnableStreaming: stream})
					var last M
					toolEvents := 0
					for {
						event, ok := iter.Next()
						if !ok {
							break
						}
						require.NoError(t, event.Err)
						if event.Output == nil || event.Output.MessageOutput == nil {
							continue
						}
						out := event.Output.MessageOutput
						if out.IsStreaming {
							for {
								chunk, err := out.MessageStream.Recv()
								if err == io.EOF {
									break
								}
								require.NoError(t, err)
								last = chunk
							}
							out.MessageStream.Close()
						} else {
							last = out.Message
						}
						if callID(last) == "dynamic-call" {
							toolEvents++
						}
					}
					require.Equal(t, 1, toolEvents)
					if direct && i == 0 {
						require.Equal(t, 1, mdl.calls)
						require.Equal(t, "dynamic-call", callID(last))
					} else {
						require.Equal(t, 2, mdl.calls)
						require.Empty(t, callID(last))
					}
				}
			})
		}
	}
}

func TestSetToolReturnDirectlyParallel(t *testing.T) {
	for _, static := range []bool{false, true} {
		t.Run(fmt.Sprintf("static=%v", static), func(t *testing.T) {
			firstSelected := make(chan struct{})
			d := &dynamicDirectTool{run: func(ctx context.Context, args string) (string, error) {
				if args == `"first"` {
					err := SetToolReturnDirectly(ctx)
					close(firstSelected)
					return args, err
				}
				<-firstSelected
				return args, SetToolReturnDirectly(ctx)
			}}
			mdl := &dynamicDirectModel[*schema.Message]{responses: []*schema.Message{schema.AssistantMessage("", []schema.ToolCall{
				{ID: "first", Function: schema.FunctionCall{Name: "dynamic", Arguments: `"first"`}},
				{ID: "second", Function: schema.FunctionCall{Name: "dynamic", Arguments: `"second"`}},
			})}}
			conf := ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{d}}}
			expected := "first"
			if static {
				conf.ReturnDirectly = map[string]bool{"dynamic": true}
				expected = "second"
			}
			agent, err := NewChatModelAgent(context.Background(), &ChatModelAgentConfig{Name: "parallel", Description: "test", Model: mdl, ToolsConfig: conf})
			require.NoError(t, err)
			iter := agent.Run(context.Background(), &AgentInput{})
			var ids []string
			for {
				ev, ok := iter.Next()
				if !ok {
					break
				}
				require.NoError(t, ev.Err)
				if ev.Output != nil && ev.Output.MessageOutput != nil && ev.Output.MessageOutput.Message.ToolCallID != "" {
					ids = append(ids, ev.Output.MessageOutput.Message.ToolCallID)
				}
			}
			require.Len(t, ids, 2)
			require.ElementsMatch(t, []string{"first", "second"}, ids)
			require.Equal(t, expected, ids[len(ids)-1])
			require.Equal(t, 1, mdl.calls)
		})
	}
}

func TestSetToolReturnDirectlyToolError(t *testing.T) {
	failure := errors.New("tool failed after requesting direct return")
	d := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
		if err := SetToolReturnDirectly(ctx); err != nil {
			return "", err
		}
		return "", failure
	}}
	mdl := &dynamicDirectModel[*schema.Message]{responses: []*schema.Message{
		schema.AssistantMessage("", []schema.ToolCall{{ID: "call", Function: schema.FunctionCall{Name: "dynamic"}}}),
	}}
	agent, err := NewChatModelAgent(context.Background(), &ChatModelAgentConfig{Name: "error", Description: "test", Model: mdl, ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{d}}}})
	require.NoError(t, err)
	iter := agent.Run(context.Background(), &AgentInput{})
	var finalErr error
	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			finalErr = ev.Err
		}
	}
	require.ErrorIs(t, finalErr, failure)
	require.Equal(t, 1, mdl.calls)
}

func TestReturnDirectlyWithoutCallIDs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, mode := range []string{"none", "static", "first", "both"} {
			t.Run(fmt.Sprintf("stream=%v/%s", stream, mode), func(t *testing.T) {
				t.Run("Message", func(t *testing.T) {
					calls := schema.AssistantMessage("", []schema.ToolCall{
						{Function: schema.FunctionCall{Name: "dynamic", Arguments: "first"}},
						{Function: schema.FunctionCall{Name: "dynamic", Arguments: "second"}},
					})
					testDirectWithoutIDs(t, stream, mode, calls, schema.AssistantMessage("continued", nil))
					require.Empty(t, calls.ToolCalls[0].ID)
					require.Empty(t, calls.ToolCalls[1].ID)
				})
				t.Run("AgenticMessage", func(t *testing.T) {
					calls := agenticToolCallMsg("dynamic", "", "first")
					calls.ContentBlocks = append(calls.ContentBlocks,
						schema.NewContentBlock(&schema.AssistantGenText{Text: "between calls"}),
						agenticToolCallMsg("dynamic", "", "second").ContentBlocks[0])
					testDirectWithoutIDs(t, stream, mode, calls, &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant})
					require.Empty(t, calls.ContentBlocks[0].FunctionToolCall.CallID)
					require.Empty(t, calls.ContentBlocks[2].FunctionToolCall.CallID)
				})
			})
		}
	}
}

func testDirectWithoutIDs[M MessageType](t *testing.T, stream bool, mode string, calls, final M) {
	// Force the second call to request direct return before the first. Both
	// calls have the same name and the model omitted both call IDs.
	second := make(chan struct{})
	d := &dynamicDirectTool{run: func(ctx context.Context, arg string) (string, error) {
		if arg == "second" {
			defer close(second)
		} else {
			select {
			case <-second:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		if id := compose.GetToolCallID(ctx); id != "" {
			return "", fmt.Errorf("unexpected tool ID %q", id)
		}
		if mode == "both" || (arg == "first" && (mode == "first" || mode == "static")) {
			return arg, SetToolReturnDirectly(ctx)
		}
		return arg, nil
	}}
	conf := ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{d}}}
	if mode == "static" {
		conf.ReturnDirectly = map[string]bool{"dynamic": true}
	}
	in := &TypedAgentInput[M]{EnableStreaming: stream}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx, _ = initTypedRunCtx(ctx, "test", in)
	mdl := &dynamicDirectModel[M]{responses: []M{calls, final}}
	agent, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[M]{
		Name: "test", Model: mdl, ToolsConfig: conf, OutputKey: "answer",
	})
	require.NoError(t, err)
	it := agent.Run(ctx, in)
	var results []string
	for {
		e, ok := it.Next()
		if !ok {
			break
		}
		require.NoError(t, e.Err)
		if e.Output == nil || e.Output.MessageOutput == nil {
			continue
		}
		msg, err := e.Output.MessageOutput.GetMessage()
		require.NoError(t, err)
		switch m := any(msg).(type) {
		case *schema.Message:
			if m.Role == schema.Tool {
				require.Empty(t, m.ToolCallID)
				results = append(results, m.Content)
			}
		case *schema.AgenticMessage:
			if name, id := extractToolIdentifiers(m); name != "" {
				require.Empty(t, id)
				results = append(results, m.ContentBlocks[0].FunctionToolResult.Content[0].Text.Text)
			}
		}
	}
	require.ElementsMatch(t, []string{"first", "second"}, results)
	if mode == "none" {
		require.Equal(t, 2, mdl.calls)
		return
	}
	require.Equal(t, 1, mdl.calls)
	want := "second"
	if mode == "first" {
		want = "first"
	}
	require.Equal(t, want, results[1])
	if _, ok := any(calls).(*schema.Message); ok {
		require.Equal(t, want, GetSessionValues(ctx)["answer"])
	}
}

func TestParallelToolActionsWithoutCallIDs(t *testing.T) {
	// Both actions must be queued before either of the two calls returns.
	first, second := make(chan struct{}), make(chan struct{})
	d := &dynamicDirectTool{run: func(ctx context.Context, arg string) (string, error) {
		if arg == "second" {
			select {
			case <-first:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		err := SendToolGenAction(ctx, "dynamic", &AgentAction{CustomizedAction: arg})
		if arg == "first" {
			close(first)
			select {
			case <-second:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		} else {
			close(second)
		}
		return arg, err
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mdl := &dynamicDirectModel[Message]{responses: []Message{schema.AssistantMessage("", []schema.ToolCall{
		{Function: schema.FunctionCall{Name: "dynamic", Arguments: "first"}},
		{Function: schema.FunctionCall{Name: "dynamic", Arguments: "second"}},
	})}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "test", Model: mdl, ToolsConfig: ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{d}},
			ReturnDirectly:  map[string]bool{"dynamic": true},
		},
	})
	require.NoError(t, err)
	stateIDs := map[string]string{}
	it := agent.Run(ctx, &AgentInput{}, WithAfterToolCallsHook(func(ctx context.Context) error {
		return compose.ProcessState(ctx, func(_ context.Context, st *State) error {
			for _, msg := range st.Messages {
				if msg.Role == schema.Tool {
					stateIDs[msg.Content] = GetMessageID(msg)
				}
			}
			return nil
		})
	}))
	eventIDs := map[string]string{}
	var actions []any
	for {
		e, ok := it.Next()
		if !ok {
			break
		}
		require.NoError(t, e.Err)
		if e.Output != nil && e.Output.MessageOutput != nil && e.Output.MessageOutput.Role == schema.Tool {
			msg := e.Output.MessageOutput.Message
			eventIDs[msg.Content] = GetMessageID(msg)
			if e.Action != nil {
				actions = append(actions, e.Action.CustomizedAction)
			}
		}
	}
	require.Equal(t, []any{"first", "second"}, actions)
	require.Len(t, eventIDs, 2)
	require.Equal(t, eventIDs, stateIDs)
}

func TestDirectToolCallMixedIDs(t *testing.T) {
	for _, directID := range []string{"", "named"} {
		t.Run(fmt.Sprintf("selected=%q", directID), func(t *testing.T) {
			calls := schema.AssistantMessage("", []schema.ToolCall{
				{Function: schema.FunctionCall{Name: "ordinary", Arguments: "other"}},
				{ID: directID, Function: schema.FunctionCall{Name: "selected", Arguments: "answer"}},
				{ID: "later", Function: schema.FunctionCall{Name: "dynamic", Arguments: `"direct"`}},
			})
			mdl := &dynamicDirectModel[Message]{responses: []Message{calls}}
			in := &AgentInput{}
			ctx, _ := initRunCtx(context.Background(), "test", in)
			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "test", Model: mdl, OutputKey: "answer", ToolsConfig: ToolsConfig{
					ToolsNodeConfig: compose.ToolsNodeConfig{
						ExecuteSequentially: true,
						Tools:               []tool.BaseTool{&agenticEchoTool{name: "ordinary"}, &agenticEchoTool{name: "selected"}, &dynamicDirectTool{}},
					},
					ReturnDirectly: map[string]bool{"selected": true},
				},
			})
			require.NoError(t, err)
			it := agent.Run(ctx, in)
			var names, ids []string
			for {
				e, ok := it.Next()
				if !ok {
					break
				}
				require.NoError(t, e.Err)
				if e.Output != nil && e.Output.MessageOutput != nil && e.Output.MessageOutput.Role == schema.Tool {
					msg := e.Output.MessageOutput.Message
					names = append(names, msg.ToolName)
					ids = append(ids, msg.ToolCallID)
				}
			}
			require.Equal(t, []string{"ordinary", "dynamic", "selected"}, names)
			require.Equal(t, []string{"", "later", directID}, ids)
			require.Equal(t, "echo:answer", GetSessionValues(ctx)["answer"])
		})
	}
}

func TestToolNameMatchesSiblingCallID(t *testing.T) {
	for _, first := range []string{"anonymous", "named"} {
		t.Run(first+" finishes first", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			queued, release := make(chan struct{}), make(chan struct{})
			d := &dynamicDirectTool{run: func(ctx context.Context, arg string) (string, error) {
				// Queue the named call's action before either result is emitted.
				if arg == "named" {
					err := SendToolGenAction(ctx, "dynamic", &AgentAction{CustomizedAction: arg})
					close(queued)
					if err != nil {
						return "", err
					}
				}
				select {
				case <-queued:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				if arg != first {
					select {
					case <-release:
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				return arg, nil
			}}
			mdl := &dynamicDirectModel[Message]{responses: []Message{
				schema.AssistantMessage("", []schema.ToolCall{
					{Function: schema.FunctionCall{Name: "dynamic", Arguments: "anonymous"}},
					{ID: "dynamic", Function: schema.FunctionCall{Name: "dynamic", Arguments: "named"}},
				}),
				schema.AssistantMessage("done", nil),
			}}
			agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "test", Model: mdl, ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{d}}},
			})
			require.NoError(t, err)
			it := agent.Run(ctx, &AgentInput{})
			results := map[string]string{}
			for {
				e, ok := it.Next()
				if !ok {
					break
				}
				require.NoError(t, e.Err)
				if e.Output == nil || e.Output.MessageOutput == nil || e.Output.MessageOutput.Role != schema.Tool {
					continue
				}
				msg := e.Output.MessageOutput.Message
				if len(results) == 0 {
					require.Equal(t, first, msg.Content)
					close(release)
				}
				results[msg.Content] = msg.ToolCallID
				if msg.Content == "named" {
					require.NotNil(t, e.Action)
					require.Equal(t, "named", e.Action.CustomizedAction)
				} else {
					require.Nil(t, e.Action)
				}
			}
			require.Equal(t, map[string]string{"anonymous": "", "named": "dynamic"}, results)
		})
	}
}
