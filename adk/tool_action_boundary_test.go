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
