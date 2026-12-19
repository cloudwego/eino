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

package plantask

import (
	"context"
	"fmt"
	"github.com/cloudwego/eino/adk/filesystem"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestNew(t *testing.T) {
	ctx := context.Background()

	_, err := New(ctx, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "config is required")

	_, err = New(ctx, &Config{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "backend is required")

	_, err = New(ctx, &Config{Backend: newInMemoryBackend()})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "baseDir is required")

	m, err := New(ctx, &Config{Backend: newInMemoryBackend(), BaseDir: "/tmp/tasks"})
	assert.NoError(t, err)
	assert.NotNil(t, m)
}

func TestMiddlewareBeforeAgent(t *testing.T) {
	ctx := context.Background()
	backend := newInMemoryBackend()
	baseDir := "/tmp/tasks"

	m, err := New(ctx, &Config{Backend: backend, BaseDir: baseDir})
	assert.NoError(t, err)

	mw := m.(*typedMiddleware[*schema.Message])

	ctx, runCtx, err := mw.BeforeAgent(ctx, nil)
	assert.NoError(t, err)
	assert.Nil(t, runCtx)

	runCtx = &adk.ChatModelAgentContext{
		Tools: []tool.BaseTool{},
	}
	ctx, newRunCtx, err := mw.BeforeAgent(ctx, runCtx)
	assert.NoError(t, err)
	assert.NotNil(t, newRunCtx)
	assert.Len(t, newRunCtx.Tools, 4)

	toolNames := make([]string, 0, 4)
	for _, t := range newRunCtx.Tools {
		info, _ := t.Info(ctx)
		toolNames = append(toolNames, info.Name)
	}
	assert.Contains(t, toolNames, "TaskCreate")
	assert.Contains(t, toolNames, "TaskGet")
	assert.Contains(t, toolNames, "TaskUpdate")
	assert.Contains(t, toolNames, "TaskList")
}

func TestIntegration(t *testing.T) {
	ctx := context.Background()
	backend := newInMemoryBackend()
	baseDir := "/tmp/tasks"
	lock := &sync.Mutex{}

	createTool := newTaskCreateTool(backend, baseDir, lock)
	getTool := newTaskGetTool(backend, baseDir, lock)
	updateTool := newTaskUpdateTool(backend, baseDir, lock)
	listTool := newTaskListTool(backend, baseDir, lock)

	result, err := createTool.InvokableRun(ctx, `{"subject": "Task 1", "description": "First task"}`)
	assert.NoError(t, err)
	assert.Contains(t, result, "Task #1")

	result, err = createTool.InvokableRun(ctx, `{"subject": "Task 2", "description": "Second task"}`)
	assert.NoError(t, err)
	assert.Contains(t, result, "Task #2")

	_, err = updateTool.InvokableRun(ctx, `{"taskId": "2", "addBlockedBy": ["1"]}`)
	assert.NoError(t, err)

	result, err = listTool.InvokableRun(ctx, `{}`)
	assert.NoError(t, err)
	assert.Contains(t, result, "#1 [pending] Task 1")
	assert.Contains(t, result, "#2 [pending] Task 2")
	assert.Contains(t, result, "[blocked by #1]")

	_, err = updateTool.InvokableRun(ctx, `{"taskId": "1", "status": "in_progress"}`)
	assert.NoError(t, err)

	result, err = getTool.InvokableRun(ctx, `{"taskId": "1"}`)
	assert.NoError(t, err)
	assert.Contains(t, result, "Status: in_progress")

	_, err = updateTool.InvokableRun(ctx, `{"taskId": "1", "status": "completed"}`)
	assert.NoError(t, err)

	result, err = listTool.InvokableRun(ctx, `{}`)
	assert.NoError(t, err)
	assert.Contains(t, result, "#1 [completed] Task 1")
}

func TestNewTypedAgenticMessage(t *testing.T) {
	ctx := context.Background()
	mw, err := NewTyped[*schema.AgenticMessage](ctx, &Config{
		Backend: newInMemoryBackend(),
		BaseDir: "/tmp/tasks",
	})
	assert.NoError(t, err)
	assert.NotNil(t, mw)

	var _ adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage] = mw
}

func TestSharedBoardConcurrentTaskCreateNoCollision(t *testing.T) {
	ctx := context.Background()
	backend := filesystem.NewInMemoryBackend()

	m1, err := New(ctx, &Config{Backend: backend, BaseDir: "/tmp/shared_tasks"})
	assert.NoError(t, err)
	m2, err := New(ctx, &Config{Backend: backend, BaseDir: "/tmp/shared_tasks/"})
	assert.NoError(t, err)

	_, runCtx1, err := m1.(*typedMiddleware[*schema.Message]).BeforeAgent(ctx, &adk.ChatModelAgentContext{})
	assert.NoError(t, err)
	_, runCtx2, err := m2.(*typedMiddleware[*schema.Message]).BeforeAgent(ctx, &adk.ChatModelAgentContext{})
	assert.NoError(t, err)

	create1 := runCtx1.Tools[0].(tool.InvokableTool)
	create2 := runCtx2.Tools[0].(tool.InvokableTool)
	listTool := runCtx1.Tools[3].(tool.InvokableTool)

	const workers = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			c := create1
			if idx%2 == 1 {
				c = create2
			}
			_, runErr := c.InvokableRun(ctx, fmt.Sprintf(`{"subject": "Task %d", "description": "desc"}`, idx))
			assert.NoError(t, runErr)
		}(i)
	}
	wg.Wait()

	listOut, err := listTool.InvokableRun(ctx, `{}`)
	assert.NoError(t, err)
	for i := 1; i <= workers; i++ {
		assert.Contains(t, listOut, fmt.Sprintf("#%d [pending]", i))
	}
}

func TestFilesystemInMemoryBackendSoftDelete(t *testing.T) {
	ctx := context.Background()
	backend := filesystem.NewInMemoryBackend()

	m, err := New(ctx, &Config{Backend: backend, BaseDir: "/tmp/fs_tasks"})
	assert.NoError(t, err)

	_, runCtx, err := m.(*typedMiddleware[*schema.Message]).BeforeAgent(ctx, &adk.ChatModelAgentContext{})
	assert.NoError(t, err)

	createTool := runCtx.Tools[0].(tool.InvokableTool)
	getTool := runCtx.Tools[1].(tool.InvokableTool)
	updateTool := runCtx.Tools[2].(tool.InvokableTool)
	listTool := runCtx.Tools[3].(tool.InvokableTool)

	_, err = createTool.InvokableRun(ctx, `{"subject": "Temp Task", "description": "to be deleted"}`)
	assert.NoError(t, err)

	_, err = updateTool.InvokableRun(ctx, `{"taskId": "1", "status": "deleted"}`)
	assert.NoError(t, err)

	_, err = getTool.InvokableRun(ctx, `{"taskId": "1"}`)
	assert.Error(t, err)

	listOut, err := listTool.InvokableRun(ctx, `{}`)
	assert.NoError(t, err)
	assert.NotContains(t, listOut, "Temp Task")
}
