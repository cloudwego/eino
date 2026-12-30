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

package adk

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/tool"
	toolutils "github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

func TestReturnDirectlyStreamAfterResume(t *testing.T) {
	t.Run("Message", func(t *testing.T) {
		testDirectStreamResume(t, toolCallMsg(toolCall("result", "direct", "{}"), toolCall("gate", "approval", "{}")))
	})
	t.Run("AgenticMessage", func(t *testing.T) {
		msg := agenticToolCallMsg("direct", "result", "{}")
		msg.ContentBlocks = append(msg.ContentBlocks, agenticToolCallMsg("approval", "gate", "{}").ContentBlocks...)
		testDirectStreamResume(t, msg)
	})
}

func testDirectStreamResume[M MessageType](t *testing.T, calls M) {
	ctx := context.Background()
	mdl := &dynamicDirectModel[M]{responses: []M{calls}}
	directCalls := 0
	direct := toolutils.NewStreamTool(&schema.ToolInfo{Name: "direct"},
		func(ctx context.Context, _ struct{}) (*schema.StreamReader[string], error) {
			directCalls++
			// Attach an action to the pending event for either message type.
			err := compose.ProcessState(ctx, func(_ context.Context, st *typedState[M]) error {
				st.setToolGenAction(compose.GetToolCallID(ctx), &AgentAction{CustomizedAction: "done"})
				return nil
			})
			if err != nil {
				return nil, err
			}
			return schema.StreamReaderFromArray([]string{"first ", "second"}), nil
		})
	agent, err := NewTypedChatModelAgent(ctx, &TypedChatModelAgentConfig[M]{
		Name: "agent", Model: mdl,
		ToolsConfig: ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{direct, &myStatefulTool{name: "approval", t: t}}},
			ReturnDirectly:  map[string]bool{"direct": true},
		},
	})
	require.NoError(t, err)
	runner := NewTypedRunner(TypedRunnerConfig[M]{Agent: agent, EnableStreaming: true, CheckPointStore: newMyStore()})
	iter := runner.Query(ctx, "run", WithCheckPointID("cp"))
	next := func() *TypedAgentEvent[M] {
		t.Helper()
		ev, ok := iter.Next()
		require.True(t, ok)
		require.NoError(t, ev.Err)
		return ev
	}

	first := next()
	require.NotNil(t, first.Output)
	require.NotNil(t, first.Output.MessageOutput)
	_, err = first.Output.MessageOutput.GetMessage()
	require.NoError(t, err)
	// Withhold approval once, forcing the same pending event through two checkpoints.
	for _, data := range []any{nil, "approved"} {
		ev := next()
		require.NotNil(t, ev.Action)
		require.NotNil(t, ev.Action.Interrupted)
		contexts := ev.Action.Interrupted.InterruptContexts
		require.Len(t, contexts, 1)
		require.NotEmpty(t, contexts[0].ID)
		_, ok := iter.Next()
		require.False(t, ok, "direct result emitted before approval")
		require.Equal(t, 1, directCalls)
		iter, err = runner.ResumeWithParams(ctx, "cp", &ResumeParams{Targets: map[string]any{contexts[0].ID: data}})
		require.NoError(t, err)
	}

	for _, want := range []struct{ id, name, text string }{
		{"gate", "approval", "approved"},
		{"result", "direct", "first second"},
	} {
		ev := next()
		require.NotNil(t, ev.Output)
		out := ev.Output.MessageOutput
		require.NotNil(t, out)
		if want.id == "result" {
			require.True(t, out.IsStreaming)
			require.NotNil(t, out.MessageStream)
			require.Equal(t, &AgentAction{CustomizedAction: "done"}, ev.Action)
		} else {
			require.Nil(t, ev.Action)
		}
		msg, err := out.GetMessage()
		require.NoError(t, err)
		require.NotEmpty(t, GetMessageID(msg))
		switch m := any(msg).(type) {
		case *schema.Message:
			require.Equal(t, schema.Tool, out.Role)
			require.Equal(t, want.name, out.ToolName)
			require.Equal(t, schema.Tool, m.Role)
			require.Equal(t, want.name, m.ToolName)
			require.Equal(t, want.id, m.ToolCallID)
			require.Equal(t, want.text, m.Content)
		case *schema.AgenticMessage:
			require.Equal(t, schema.AgenticRoleTypeUser, out.AgenticRole)
			require.Empty(t, out.ToolName)
			require.Equal(t, out.AgenticRole, m.Role)
			require.Len(t, m.ContentBlocks, 1)
			result := m.ContentBlocks[0].FunctionToolResult
			require.NotNil(t, result)
			require.Equal(t, want.id, result.CallID)
			require.Equal(t, want.name, result.Name)
			var text string
			for _, part := range result.Content {
				require.NotNil(t, part.Text)
				text += part.Text.Text
			}
			require.Equal(t, want.text, text)
		}
	}
	_, ok := iter.Next()
	require.False(t, ok)
	require.Equal(t, 1, mdl.calls)
	require.Equal(t, 1, directCalls)
}

func TestCopyCheckpointStateClosesPendingStream(t *testing.T) {
	codec := &gobSerializer{}
	for _, end := range []error{io.EOF, io.ErrUnexpectedEOF} {
		t.Run(end.Error(), func(t *testing.T) {
			reader, writer := schema.Pipe[Message](3)
			defer writer.Close()
			writer.Send(schema.ToolMessage("result", "id"), nil)
			writer.Send(nil, end)
			state := &State{ReturnDirectlyEvent: EventFromMessage(nil, reader, schema.Tool, "direct")}
			cloned, handled, err := codec.CopyCheckpointState(state)
			require.True(t, handled)
			require.True(t, writer.Send(nil, nil), "the checkpoint must release the source reader")
			if end != io.EOF {
				require.ErrorIs(t, err, end)
				require.Nil(t, cloned)
				return
			}
			require.NoError(t, err)
			msg, err := cloned.(*State).ReturnDirectlyEvent.Output.MessageOutput.GetMessage()
			require.NoError(t, err)
			require.Equal(t, "result", msg.Content)
		})
	}

	// An ordinary event still goes through the default state copier.
	event := EventFromMessage(schema.ToolMessage("ready", "id"), nil, schema.Tool, "direct")
	for _, state := range []any{(*State)(nil), &State{}, &agenticState{}, &State{ReturnDirectlyEvent: event}} {
		_, handled, err := codec.CopyCheckpointState(state)
		require.NoError(t, err)
		require.False(t, handled)
	}
}
