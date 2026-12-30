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

package adk

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

func TestAgenticToolExitStaysInsideAgentTool(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			ctx := context.Background()
			// Both calls are first in their batch and have no provider ID.
			child, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[AgenticMessage]{
				Name: "child", Description: "nested agent", Exit: ExitTool{},
				Model: &dynamicDirectModel[AgenticMessage]{responses: []AgenticMessage{
					agenticToolCallMsg("exit", "", `{"final_result":"finished"}`),
				}},
			})
			require.NoError(t, err)
			parent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
				Name: "parent",
				Model: &dynamicDirectModel[Message]{responses: []Message{
					toolCallMsg(toolCall("", "child", `{"request":"work"}`)),
					schema.AssistantMessage("continued", nil),
				}},
				ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
					Tools: []tool.BaseTool{NewTypedAgentTool[AgenticMessage](ctx, child)},
				}},
			})
			require.NoError(t, err)

			// Observe the child's events separately from the parent's Message stream.
			inner, gen := NewAsyncIteratorPair[*agenticAgentEvent]()
			runner := NewRunner(ctx, RunnerConfig{Agent: parent, EnableStreaming: stream})
			events, _ := drainEvents(runner.Query(ctx, "start", WithToolOptions([]tool.Option{
				withTypedAgentToolEventGenerator(gen),
			})))
			gen.Close()

			var parentTools []string
			var final Message
			for _, event := range events {
				require.NoError(t, event.Err)
				assert.Nil(t, event.Action, "the child's exit reached the parent")
				if event.Output != nil && event.Output.MessageOutput != nil {
					final, err = event.Output.MessageOutput.GetMessage()
					require.NoError(t, err)
					if final.Role == schema.Tool {
						require.Empty(t, final.ToolCallID)
						parentTools = append(parentTools, final.ToolName)
					}
				}
			}
			assert.Equal(t, []string{"child"}, parentTools)
			require.NotNil(t, final)
			assert.Equal(t, "continued", final.Content)

			var exits []string
			for _, event := range drainAgenticEvents(inner) {
				require.NoError(t, event.Err)
				require.NotNil(t, event.Output)
				require.NotNil(t, event.Output.MessageOutput)
				msg, err := event.Output.MessageOutput.GetMessage()
				require.NoError(t, err)
				if event.Action != nil && event.Action.Exit {
					name, id := extractToolIdentifiers(msg)
					require.Empty(t, id)
					exits = append(exits, name)
				}
			}
			assert.Equal(t, []string{"exit"}, exits)
		})
	}
}

func TestAgenticDirectGraphWithoutCallIDs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			ctx := context.Background()
			calls := agenticToolCallMsg("echo", "", "first")
			calls.ContentBlocks = append(calls.ContentBlocks,
				schema.NewContentBlock(&schema.AssistantGenText{Text: "between calls"}),
				agenticToolCallMsg("echo", "", "selected").ContentBlocks[0])
			model := &dynamicDirectModel[AgenticMessage]{responses: []AgenticMessage{calls}}
			graph, err := newAgenticReact(ctx, &agenticReactConfig{
				model:               model,
				modelWrapperConf:    &typedModelWrapperConfig[AgenticMessage]{},
				toolsConfig:         &compose.ToolsNodeConfig{Tools: []tool.BaseTool{&agenticEchoTool{name: "echo"}}},
				toolsReturnDirectly: map[string]bool{"echo": true},
			})
			require.NoError(t, err)
			runnable, err := graph.Compile(ctx)
			require.NoError(t, err)

			// The graph's result is selected independently of the tool event order.
			in := &agenticReactInput{Messages: []AgenticMessage{schema.UserAgenticMessage("start")}}
			var out AgenticMessage
			if stream {
				sr, streamErr := runnable.Stream(ctx, in)
				require.NoError(t, streamErr)
				out, err = concatMessageStream(sr)
			} else {
				out, err = runnable.Invoke(ctx, in)
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			require.Len(t, out.ContentBlocks, 1)
			require.Equal(t, &schema.FunctionToolResult{
				Name: "echo", CallID: "", Content: textToFunctionToolResultBlocks("echo:selected"),
			}, out.ContentBlocks[0].FunctionToolResult)
			require.Equal(t, 1, model.calls)
		})
	}
}

func TestToolActionExpiresWithBatch(t *testing.T) {
	for _, tt := range []struct{ first, second string }{
		{"", ""},      // same position
		{"other", ""}, // previous ID is the next tool's name
		{"reused", "reused"},
	} {
		t.Run(fmt.Sprintf("ids=%q,%q", tt.first, tt.second), func(t *testing.T) {
			checkToolActionScope(t, []Message{
				toolCallMsg(toolCall(tt.first, "missing", "A")),
				toolCallMsg(toolCall(tt.second, "other", "B")),
				schema.AssistantMessage("done", nil),
			})
			checkToolActionScope(t, []AgenticMessage{
				agenticToolCallMsg("missing", tt.first, "A"),
				agenticToolCallMsg("other", tt.second, "B"),
				{Role: schema.AgenticRoleTypeAssistant},
			})
		})
	}
}

func checkToolActionScope[M MessageType](t *testing.T, responses []M) {
	t.Helper()
	ctx := context.Background()
	agent, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[M]{
		Name: "test", Model: &dynamicDirectModel[M]{responses: responses},
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
			Tools: []tool.BaseTool{&agenticEchoTool{name: "other"}},
			// Unknown tools bypass the event sender, leaving the action unclaimed.
			UnknownToolsHandler: func(ctx context.Context, name, _ string) (string, error) {
				return "fallback", SendToolGenAction(ctx, name, NewExitAction())
			},
		}},
	})
	require.NoError(t, err)
	events := agent.Run(ctx, &TypedAgentInput[M]{})
	var seen int
	for e, ok := events.Next(); ok; e, ok = events.Next() {
		require.NoError(t, e.Err)
		if e.Output == nil || e.Output.MessageOutput == nil {
			continue
		}
		msg, err := e.Output.MessageOutput.GetMessage()
		require.NoError(t, err)
		var name string
		switch m := any(msg).(type) {
		case Message:
			name = m.ToolName
		case AgenticMessage:
			name, _ = extractToolIdentifiers(m)
		}
		if name == "other" {
			require.Nil(t, e.Action)
			seen++
		}
	}
	require.Equal(t, 1, seen)
}

func TestNestedToolsNodeCannotSelectParentCall(t *testing.T) {
	ctx := context.Background()
	// The plain node's call and the outer call have the same name and
	// position, but only the outer one belongs to the agent's tool batch.
	child := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
		if err := SetToolReturnDirectly(ctx); err == nil {
			return "", fmt.Errorf("nested node selected the parent call")
		}
		return "inner", SendToolGenAction(ctx, "dynamic", NewExitAction())
	}}
	node, err := compose.NewToolNode(ctx, &compose.ToolsNodeConfig{Tools: []tool.BaseTool{child}})
	require.NoError(t, err)
	parent := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
		got, err := node.Invoke(ctx, toolCallMsg(toolCall("", "dynamic", "child")))
		if err != nil {
			return "", err
		}
		return got[0].Content, nil
	}}
	model := &dynamicDirectModel[Message]{responses: []Message{
		toolCallMsg(toolCall("", "dynamic", "parent")), schema.AssistantMessage("done", nil),
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "test", Model: model,
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{parent}}},
	})
	require.NoError(t, err)
	events, _ := drainEvents(agent.Run(ctx, &AgentInput{}))
	var results []string
	for _, ev := range events {
		require.NoError(t, ev.Err)
		if ev.Output != nil && ev.Output.MessageOutput != nil && ev.Output.MessageOutput.Role == schema.Tool {
			require.Nil(t, ev.Action)
			results = append(results, ev.Output.MessageOutput.Message.Content)
		}
	}
	require.Equal(t, []string{"inner"}, results)
	require.Equal(t, 2, model.calls)
}

func TestDetachedToolNodeIsNotAnAgentTool(t *testing.T) {
	ctx := context.Background()
	detached := &dynamicDirectTool{run: func(ctx context.Context, _ string) (string, error) {
		if SetToolReturnDirectly(ctx) == nil {
			return "", fmt.Errorf("hook selected a tool outside the agent batch")
		}
		return "inner", SendToolGenAction(ctx, "dynamic", NewExitAction())
	}}
	node, err := compose.NewToolNode(ctx, &compose.ToolsNodeConfig{Tools: []tool.BaseTool{detached}})
	require.NoError(t, err)
	// Outside an agent there is still no state in which to record actions.
	_, err = node.Invoke(ctx, toolCallMsg(toolCall("", "dynamic", "standalone")))
	require.Error(t, err)
	model := &dynamicDirectModel[Message]{responses: []Message{
		toolCallMsg(toolCall("", "other", "A")),
		toolCallMsg(toolCall("", "other", "B")),
		schema.AssistantMessage("done", nil),
	}}
	agent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
		Name: "test", Model: model,
		ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
			Tools: []tool.BaseTool{&agenticEchoTool{name: "other"}},
		}},
	})
	require.NoError(t, err)
	calls := 0
	events := agent.Run(ctx, &AgentInput{}, WithAfterToolCallsHook(func(ctx context.Context) error {
		calls++
		_, err := node.Invoke(ctx, toolCallMsg(toolCall("", "dynamic", "hook")))
		return err
	}))
	for ev, ok := events.Next(); ok; ev, ok = events.Next() {
		require.NoError(t, ev.Err)
		require.Nil(t, ev.Action)
	}
	require.Equal(t, 2, calls)
	require.Equal(t, 3, model.calls)
}

func TestChildAgentHookCannotSelectParentCall(t *testing.T) {
	for _, id := range []string{"", "outer"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("id=%q/stream=%v", id, stream), func(t *testing.T) {
				ctx := context.Background()
				model := &dynamicDirectModel[Message]{responses: []Message{
					toolCallMsg(toolCall("", "dynamic", "{}")),
					schema.AssistantMessage("child continued", nil),
				}}
				child, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
					Name: "child", Description: "inner", Model: model,
					ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
						Tools: []tool.BaseTool{&dynamicDirectTool{}},
					}},
				})
				require.NoError(t, err)
				parent, err := NewChatModelAgent(ctx, &ChatModelAgentConfig{
					Name: "parent",
					Model: &dynamicDirectModel[Message]{responses: []Message{
						toolCallMsg(toolCall(id, "child", `{"request":"work"}`)),
						schema.AssistantMessage("done", nil),
					}},
					ToolsConfig: ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
						Tools: []tool.BaseTool{NewAgentTool(ctx, child)},
					}},
				})
				require.NoError(t, err)

				var hooks int
				hook := WithAfterToolCallsHook(func(ctx context.Context) error {
					hooks++
					assert.Equal(t, id, compose.GetToolCallID(ctx))
					assert.Error(t, SetToolReturnDirectly(ctx))
					return nil
				})
				events, _ := drainEvents(parent.Run(ctx, &AgentInput{EnableStreaming: stream},
					WithAgentToolRunOptions(map[string][]AgentRunOption{"child": {hook}})))
				for _, ev := range events {
					require.NoError(t, ev.Err)
					if ev.Output != nil && ev.Output.MessageOutput != nil {
						_, err := ev.Output.MessageOutput.GetMessage()
						require.NoError(t, err)
					}
				}
				require.Equal(t, 1, hooks)
				require.Equal(t, 2, model.calls)
			})
		}
	}
}
