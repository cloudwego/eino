package adk

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/require"
)

// transitionCancelTicketAgent is a leaf agent that "creates a ticket" on Run and then
// asks for approval via a stateful interrupt. Resume records that it was resumed
// (as opposed to re-run from scratch).
type transitionCancelTicketAgent struct {
	name        string
	runCount    int32
	resumeCount int32
}

func (a *transitionCancelTicketAgent) Name(_ context.Context) string        { return a.name }
func (a *transitionCancelTicketAgent) Description(_ context.Context) string { return "ticket agent" }

func (a *transitionCancelTicketAgent) Run(ctx context.Context, _ *AgentInput, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	atomic.AddInt32(&a.runCount, 1)
	it, gen := NewAsyncIteratorPair[*AgentEvent]()
	go func() {
		defer gen.Close()
		gen.Send(StatefulInterrupt(ctx, "Approve ticket?", "ticket-1"))
	}()
	return it
}

func (a *transitionCancelTicketAgent) Resume(ctx context.Context, _ *ResumeInfo, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	atomic.AddInt32(&a.resumeCount, 1)
	it, gen := NewAsyncIteratorPair[*AgentEvent]()
	go func() {
		defer gen.Close()
		gen.Send(&AgentEvent{
			AgentName: a.name,
			Output: &AgentOutput{MessageOutput: &MessageVariant{
				IsStreaming: false,
				Message:     schema.AssistantMessage("ticket approved", nil),
				Role:        schema.Assistant,
			}},
		})
	}()
	return it
}

// transitionCancelDoneAgent completes immediately without interrupting.
type transitionCancelDoneAgent struct {
	name     string
	runCount int32
}

func (a *transitionCancelDoneAgent) Name(_ context.Context) string        { return a.name }
func (a *transitionCancelDoneAgent) Description(_ context.Context) string { return "done agent" }

func (a *transitionCancelDoneAgent) Run(ctx context.Context, _ *AgentInput, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	atomic.AddInt32(&a.runCount, 1)
	it, gen := NewAsyncIteratorPair[*AgentEvent]()
	go func() {
		defer gen.Close()
		gen.Send(&AgentEvent{
			AgentName: a.name,
			Output: &AgentOutput{MessageOutput: &MessageVariant{
				IsStreaming: false,
				Message:     schema.AssistantMessage("step done", nil),
				Role:        schema.Assistant,
			}},
		})
	}()
	return it
}

func (a *transitionCancelDoneAgent) Resume(ctx context.Context, _ *ResumeInfo, _ ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	return a.Run(ctx, nil)
}

func drainTransitionCancelEvents(it *AsyncIterator[*AgentEvent]) (interrupted bool, err error, cancelErr bool) {
	for {
		ev, ok := it.Next()
		if !ok {
			break
		}
		if ev.Err != nil {
			err = ev.Err
			var ce *CancelError
			if errors.As(ev.Err, &ce) {
				cancelErr = true
			}
		}
		if ev.Action != nil && ev.Action.Interrupted != nil {
			interrupted = true
		}
	}
	return interrupted, err, cancelErr
}

// runCancelResumeScenario runs the cloudwego/eino#1546 scenario against a
// workflow built from [done, ticket]: (1) run until ticket interrupts for approval,
// (2) resume but cancel before the pending child is dispatched, (3) resume again.
// It asserts the cancel in step 2 did not drop the pending child's approval ID:
// ticket must be resumed exactly once (not re-run) and the completed sibling must
// not re-run.
func runCancelResumeScenario(t *testing.T, wf ResumableAgent, ticket *transitionCancelTicketAgent, done *transitionCancelDoneAgent) {
	t.Helper()
	ctx := context.Background()

	store := newTestStore()
	runner := NewRunner(ctx, RunnerConfig{Agent: wf, CheckPointStore: store})

	// Step 1: fresh run -> done completes, ticket interrupts for approval.
	// Each phase needs its own cancel context: a cancelCtx is spent (stateDone)
	// once its execution ends, so it cannot be reused across run/resume calls.
	runOpt, _ := WithCancel()
	it1 := runner.Query(ctx, "create ticket", WithCheckPointID("cp-1"), runOpt)
	interrupted, err, _ := drainTransitionCancelEvents(it1)
	require.NoError(t, err)
	require.True(t, interrupted, "expected ticket to interrupt for approval")
	require.Equal(t, int32(1), atomic.LoadInt32(&ticket.runCount))

	// Step 2: resume, but cancel before the pending child is dispatched.
	// Fresh cancel context; CancelAfterToolCalls closes cancelChan (honoured at
	// the transition boundary) without firing an immediate graph interrupt.
	cancelOpt, cancelFn := WithCancel()
	handle, _ := cancelFn(WithAgentCancelMode(CancelAfterToolCalls))
	it2, err := runner.Resume(ctx, "cp-1", cancelOpt)
	require.NoError(t, err)
	_, err2, wasCancel := drainTransitionCancelEvents(it2)
	require.True(t, wasCancel, "expected a CancelError from the cancel-resume, got err=%v", err2)
	// The caller must see a successful cancellation, not "execution ended".
	require.NoError(t, handle.Wait(), "handle.Wait() should report a successful cancellation")
	// The cancel must not have dispatched the pending child.
	require.Equal(t, int32(0), atomic.LoadInt32(&ticket.resumeCount), "cancel fired before dispatch; ticket must not be resumed yet")

	// Step 3: resume again (fresh, not cancelled). The pending child approval
	// must still be in the checkpoint so ticket is resumed, not re-run.
	freshOpt, _ := WithCancel()
	it3, err := runner.Resume(ctx, "cp-1", freshOpt)
	require.NoError(t, err)
	_, err3, _ := drainTransitionCancelEvents(it3)
	require.NoError(t, err3)

	t.Logf("ticket run=%d resume=%d | done run=%d",
		atomic.LoadInt32(&ticket.runCount),
		atomic.LoadInt32(&ticket.resumeCount),
		atomic.LoadInt32(&done.runCount))

	// Bug (before fix): step 2 overwrote the checkpoint with a leaf interrupt,
	// dropping the pending child. Step 3 then re-RAN ticket (duplicate ticket).
	require.Equal(t, int32(1), atomic.LoadInt32(&ticket.runCount), "ticket must not be re-run (duplicate ticket)")
	require.Equal(t, int32(1), atomic.LoadInt32(&ticket.resumeCount), "ticket must be resumed exactly once")
	require.Equal(t, int32(1), atomic.LoadInt32(&done.runCount), "completed sibling must not re-run")
}

// TestWorkflowTransitionCancelSequential reproduces cloudwego/eino#1546 for SequentialAgent.
func TestWorkflowTransitionCancelSequential(t *testing.T) {
	ctx := context.Background()
	done := &transitionCancelDoneAgent{name: "done"}
	ticket := &transitionCancelTicketAgent{name: "ticket"}
	wf, err := NewSequentialAgent(ctx, &SequentialAgentConfig{
		Name: "wf", Description: "seq wf", SubAgents: []Agent{done, ticket},
	})
	require.NoError(t, err)
	runCancelResumeScenario(t, wf, ticket, done)
}

// TestWorkflowTransitionCancelLoop reproduces cloudwego/eino#1546 for LoopAgent.
func TestWorkflowTransitionCancelLoop(t *testing.T) {
	ctx := context.Background()
	done := &transitionCancelDoneAgent{name: "done"}
	ticket := &transitionCancelTicketAgent{name: "ticket"}
	wf, err := NewLoopAgent(ctx, &LoopAgentConfig{
		Name: "wf", Description: "loop wf", SubAgents: []Agent{done, ticket}, MaxIterations: 1,
	})
	require.NoError(t, err)
	runCancelResumeScenario(t, wf, ticket, done)
}

// TestWorkflowTransitionCancelParallel reproduces cloudwego/eino#1546 for ParallelAgent.
func TestWorkflowTransitionCancelParallel(t *testing.T) {
	ctx := context.Background()
	done := &transitionCancelDoneAgent{name: "done"}
	ticket := &transitionCancelTicketAgent{name: "ticket"}
	wf, err := NewParallelAgent(ctx, &ParallelAgentConfig{
		Name: "wf", Description: "par wf", SubAgents: []Agent{done, ticket},
	})
	require.NoError(t, err)
	runCancelResumeScenario(t, wf, ticket, done)
}
