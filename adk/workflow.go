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
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/internal/safe"
	"github.com/cloudwego/eino/schema"
)

type workflowAgentMode int

const (
	workflowAgentModeUnknown workflowAgentMode = iota
	workflowAgentModeSequential
	workflowAgentModeLoop
	workflowAgentModeParallel
)

type workflowAgent struct {
	name        string
	description string
	subAgents   []*flowAgent

	mode workflowAgentMode

	maxIterations int
}

func (a *workflowAgent) Name(_ context.Context) string {
	return a.name
}

func (a *workflowAgent) Description(_ context.Context) string {
	return a.description
}

func (a *workflowAgent) GetType() string {
	switch a.mode {
	case workflowAgentModeSequential:
		return "Sequential"
	case workflowAgentModeParallel:
		return "Parallel"
	case workflowAgentModeLoop:
		return "Loop"
	default:
		return "WorkflowAgent"
	}
}

func (a *workflowAgent) Run(ctx context.Context, _ *AgentInput, opts ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	iterator, generator := NewAsyncIteratorPair[*AgentEvent]()

	go func() {

		var err error
		defer func() {
			panicErr := recover()
			if panicErr != nil {
				e := safe.NewPanicErr(panicErr, debug.Stack())
				generator.Send(&AgentEvent{Err: e})
			} else if err != nil {
				generator.Send(&AgentEvent{Err: err})
			}

			generator.Close()
		}()

		// Different workflow execution based on mode
		switch a.mode {
		case workflowAgentModeSequential:
			err = a.runSequential(ctx, generator, nil, nil, opts...)
		case workflowAgentModeLoop:
			err = a.runLoop(ctx, generator, nil, nil, opts...)
		case workflowAgentModeParallel:
			err = a.runParallel(ctx, generator, nil, nil, opts...)
		default:
			err = fmt.Errorf("unsupported workflow agent mode: %d", a.mode)
		}
	}()

	return iterator
}

type sequentialWorkflowState struct {
	InterruptIndex int
}

type parallelWorkflowState struct {
	SubAgentEvents map[int][]*agentEventWrapper
}

type loopWorkflowState struct {
	LoopIterations int
	SubAgentIndex  int
}

func init() {
	schema.RegisterName[*sequentialWorkflowState]("eino_adk_sequential_workflow_state")
	schema.RegisterName[*parallelWorkflowState]("eino_adk_parallel_workflow_state")
	schema.RegisterName[*loopWorkflowState]("eino_adk_loop_workflow_state")
}

func (a *workflowAgent) Resume(ctx context.Context, info *ResumeInfo, opts ...AgentRunOption) *AsyncIterator[*AgentEvent] {
	iterator, generator := NewAsyncIteratorPair[*AgentEvent]()

	go func() {
		var err error
		defer func() {
			panicErr := recover()
			if panicErr != nil {
				e := safe.NewPanicErr(panicErr, debug.Stack())
				generator.Send(&AgentEvent{Err: e})
			} else if err != nil {
				generator.Send(&AgentEvent{Err: err})
			}

			generator.Close()
		}()

		state := info.InterruptState
		if state == nil {
			panic(fmt.Sprintf("workflowAgent.Resume: agent '%s' was asked to resume but has no state", a.Name(ctx)))
		}

		// Different workflow execution based on the type of our restored state.
		switch s := state.(type) {
		case *sequentialWorkflowState:
			err = a.runSequential(ctx, generator, s, info, opts...)
		case *parallelWorkflowState:
			err = a.runParallel(ctx, generator, s, info, opts...)
		case *loopWorkflowState:
			err = a.runLoop(ctx, generator, s, info, opts...)
		default:
			err = fmt.Errorf("unsupported workflow agent state type: %T", s)
		}
	}()
	return iterator
}

// WorkflowInterruptInfo stores interrupt information for workflow agents.
// CheckpointSchema: persisted via InterruptInfo.Data (gob).
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
type WorkflowInterruptInfo struct {
	OrigInput *AgentInput

	SequentialInterruptIndex int
	SequentialInterruptInfo  *InterruptInfo

	LoopIterations int

	ParallelInterruptInfo map[int] /*index*/ *InterruptInfo
}

func (a *workflowAgent) runSequential(ctx context.Context,
	generator *AsyncGenerator[*AgentEvent], seqState *sequentialWorkflowState, info *ResumeInfo,
	opts ...AgentRunOption) (err error) {

	startIdx := 0

	seqCtx := ctx

	// If we are resuming, find which sub-agent to start from and prepare its context.
	if seqState != nil {
		startIdx = seqState.InterruptIndex

		var steps []string
		for i := 0; i < startIdx; i++ {
			steps = append(steps, a.subAgents[i].Name(seqCtx))
		}

		seqCtx = updateRunPathOnly(seqCtx, steps...)
	}

	for i := startIdx; i < len(a.subAgents); i++ {
		subAgent := a.subAgents[i]

		// Cancel check at transition boundary between sub-agents.
		// Transition boundaries are always safe to cancel at — no sub-agent
		// work is in progress, so any cancel mode is honoured.
		if cancelCtx := getCancelContext(ctx); cancelCtx != nil && cancelCtx.shouldCancel() {
			// Preserve a pending child interrupt: a leaf interrupt here would overwrite
			// the checkpoint and drop the child's approval ID, re-running it on next resume.
			if seqState != nil && info != nil && info.InterruptInfo != nil {
				if wfInfo, ok := info.Data.(*WorkflowInterruptInfo); ok && wfInfo != nil && wfInfo.SequentialInterruptInfo != nil {
					generator.Send(newPreservedChildCancelEvent(cancelCtx, wfInfo.SequentialInterruptInfo))
					return nil
				}
			}
			state := &sequentialWorkflowState{InterruptIndex: i}
			event := cancelAtTransition(ctx, "Sequential workflow cancel at transition", state)
			generator.Send(event)
			return nil
		}

		var subIterator *AsyncIterator[*AgentEvent]
		childCancelCtx := deriveCheckpointAwareSubAgentCancelContext(seqCtx, opts)
		childOpts := appendCancelContextOption(opts, childCancelCtx)
		if seqState != nil {
			wfInfo, _ := info.Data.(*WorkflowInterruptInfo)
			if wfInfo != nil && wfInfo.SequentialInterruptInfo != nil {
				// Sub-agent was interrupted — resume it.
				subIterator = subAgent.Resume(seqCtx, &ResumeInfo{
					EnableStreaming: info.EnableStreaming,
					InterruptInfo:   wfInfo.SequentialInterruptInfo,
				}, childOpts...)
			} else {
				subIterator = subAgent.Run(seqCtx, nil, childOpts...)
			}
			seqState = nil
		} else {
			subIterator = subAgent.Run(seqCtx, nil, childOpts...)
		}

		seqCtx = updateRunPathOnly(seqCtx, subAgent.Name(seqCtx))

		var lastActionEvent *AgentEvent
		for {
			event, ok := subIterator.Next()
			if !ok {
				break
			}

			if event.Err != nil {
				// exit if report error
				generator.Send(event)
				return nil
			}

			if lastActionEvent != nil {
				generator.Send(lastActionEvent)
				lastActionEvent = nil
			}

			if event.Action != nil {
				lastActionEvent = event
				continue
			}
			generator.Send(event)
		}

		if lastActionEvent != nil {
			if lastActionEvent.Action.internalInterrupted != nil {
				// A sub-agent interrupted. Wrap it with our own state, including the index.
				state := &sequentialWorkflowState{
					InterruptIndex: i,
				}
				// Use CompositeInterrupt to funnel the sub-interrupt and add our own state.
				// The context for the composite interrupt must be the one from *before* the sub-agent ran.
				event := CompositeInterrupt(ctx, "Sequential workflow interrupted", state,
					lastActionEvent.Action.internalInterrupted)

				// For backward compatibility, populate the deprecated Data field.
				event.Action.Interrupted.Data = &WorkflowInterruptInfo{
					OrigInput:                getRunCtx(ctx).RootInput,
					SequentialInterruptIndex: i,
					SequentialInterruptInfo:  lastActionEvent.Action.Interrupted,
				}
				event.AgentName = lastActionEvent.AgentName
				event.RunPath = lastActionEvent.RunPath

				generator.Send(event)
				return nil
			}

			if lastActionEvent.Action.Exit {
				// Forward the event
				generator.Send(lastActionEvent)
				return nil
			}

			generator.Send(lastActionEvent)
		}
	}

	return nil
}

// BreakLoopAction is a programmatic-only agent action used to prematurely
// terminate the execution of a loop workflow agent.
// When a loop workflow agent receives this action from a sub-agent, it will stop its
// current iteration and will not proceed to the next one.
// It will mark the BreakLoopAction as Done, signalling to any 'upper level' loop agent
// that this action has been processed and should be ignored further up.
// This action is not intended to be used by LLMs.
type BreakLoopAction struct {
	// From records the name of the agent that initiated the break loop action.
	From string
	// Done is a state flag that can be used by the framework to mark when the
	// action has been handled.
	Done bool
	// CurrentIterations is populated by the framework to record at which
	// iteration the loop was broken.
	CurrentIterations int
}

// NewBreakLoopAction creates a new BreakLoopAction, signaling a request
// to terminate the current loop.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
func NewBreakLoopAction(agentName string) *AgentAction {
	return &AgentAction{BreakLoop: &BreakLoopAction{
		From: agentName,
	}}
}

func (a *workflowAgent) runLoop(ctx context.Context, generator *AsyncGenerator[*AgentEvent],
	loopState *loopWorkflowState, resumeInfo *ResumeInfo, opts ...AgentRunOption) (err error) {

	if len(a.subAgents) == 0 {
		return nil
	}

	startIter := 0
	startIdx := 0

	loopCtx := ctx

	if loopState != nil {
		// We are resuming.
		startIter = loopState.LoopIterations
		startIdx = loopState.SubAgentIndex

		// Rebuild the loopCtx to have the correct RunPath up to the point of resumption.
		var steps []string
		for i := 0; i < startIter; i++ {
			for _, subAgent := range a.subAgents {
				steps = append(steps, subAgent.Name(loopCtx))
			}
		}
		for i := 0; i < startIdx; i++ {
			steps = append(steps, a.subAgents[i].Name(loopCtx))
		}
		loopCtx = updateRunPathOnly(loopCtx, steps...)
	}

	for i := startIter; i < a.maxIterations || a.maxIterations == 0; i++ {
		for j := startIdx; j < len(a.subAgents); j++ {
			subAgent := a.subAgents[j]

			if cancelCtx := getCancelContext(ctx); cancelCtx != nil && cancelCtx.shouldCancel() {
				// Preserve a pending child interrupt; a leaf interrupt would overwrite the
				// checkpoint and drop the child's approval ID (duplicate re-run on resume).
				if loopState != nil && resumeInfo != nil && resumeInfo.InterruptInfo != nil {
					if wfInfo, ok := resumeInfo.Data.(*WorkflowInterruptInfo); ok && wfInfo != nil && wfInfo.SequentialInterruptInfo != nil {
						generator.Send(newPreservedChildCancelEvent(cancelCtx, wfInfo.SequentialInterruptInfo))
						return nil
					}
				}
				state := &loopWorkflowState{LoopIterations: i, SubAgentIndex: j}
				event := cancelAtTransition(ctx, "Loop workflow cancel at transition", state)
				generator.Send(event)
				return nil
			}

			var subIterator *AsyncIterator[*AgentEvent]
			childCancelCtx := deriveCheckpointAwareSubAgentCancelContext(loopCtx, opts)
			childOpts := appendCancelContextOption(opts, childCancelCtx)
			if loopState != nil {
				wfInfo, _ := resumeInfo.Data.(*WorkflowInterruptInfo)
				if wfInfo != nil && wfInfo.SequentialInterruptInfo != nil {
					// Sub-agent was interrupted — resume it.
					subIterator = subAgent.Resume(loopCtx, &ResumeInfo{
						EnableStreaming: resumeInfo.EnableStreaming,
						InterruptInfo:   wfInfo.SequentialInterruptInfo,
					}, childOpts...)
				} else {
					subIterator = subAgent.Run(loopCtx, nil, childOpts...)
				}
				loopState = nil // Only resume the first time.
			} else {
				subIterator = subAgent.Run(loopCtx, nil, childOpts...)
			}

			loopCtx = updateRunPathOnly(loopCtx, subAgent.Name(loopCtx))

			var lastActionEvent *AgentEvent
			var breakLoopEvent *AgentEvent
			for {
				event, ok := subIterator.Next()
				if !ok {
					break
				}

				if event.Err != nil {
					generator.Send(event)
					return nil
				}

				if lastActionEvent != nil {
					if lastActionEvent.Action.BreakLoop != nil && !lastActionEvent.Action.BreakLoop.Done {
						lastActionEvent.Action.BreakLoop.Done = true
						lastActionEvent.Action.BreakLoop.CurrentIterations = i
						breakLoopEvent = lastActionEvent
					}
					generator.Send(lastActionEvent)
					lastActionEvent = nil
				}

				if event.Action != nil {
					lastActionEvent = event
					continue
				}
				generator.Send(event)
			}

			if lastActionEvent != nil {
				if lastActionEvent.Action.BreakLoop != nil && !lastActionEvent.Action.BreakLoop.Done {
					lastActionEvent.Action.BreakLoop.Done = true
					lastActionEvent.Action.BreakLoop.CurrentIterations = i
					breakLoopEvent = lastActionEvent
				}

				if lastActionEvent.Action.internalInterrupted != nil {
					// A sub-agent interrupted. Wrap it with our own loop state.
					state := &loopWorkflowState{
						LoopIterations: i,
						SubAgentIndex:  j,
					}
					// Use CompositeInterrupt to funnel the sub-interrupt and add our own state.
					event := CompositeInterrupt(ctx, "Loop workflow interrupted", state,
						lastActionEvent.Action.internalInterrupted)

					// For backward compatibility, populate the deprecated Data field.
					event.Action.Interrupted.Data = &WorkflowInterruptInfo{
						OrigInput:                getRunCtx(ctx).RootInput,
						LoopIterations:           i,
						SequentialInterruptIndex: j,
						SequentialInterruptInfo:  lastActionEvent.Action.Interrupted,
					}
					event.AgentName = lastActionEvent.AgentName
					event.RunPath = lastActionEvent.RunPath

					generator.Send(event)
					return
				}

				if lastActionEvent.Action.Exit {
					generator.Send(lastActionEvent)
					return
				}

				generator.Send(lastActionEvent)
			}

			if breakLoopEvent != nil {
				return
			}
		}

		// Reset the sub-agent index for the next iteration of the outer loop.
		startIdx = 0
	}

	return nil
}

func (a *workflowAgent) runParallel(ctx context.Context, generator *AsyncGenerator[*AgentEvent],
	parState *parallelWorkflowState, resumeInfo *ResumeInfo, opts ...AgentRunOption) error {

	if len(a.subAgents) == 0 {
		return nil
	}

	var (
		wg                  sync.WaitGroup
		subInterruptSignals []*core.InterruptSignal
		dataMap             = make(map[int]*InterruptInfo)
		mu                  sync.Mutex
		agentNames          map[string]bool
		err                 error
		childContexts       = make([]context.Context, len(a.subAgents))
	)

	// If resuming, get the scoped ResumeInfo for each child that needs to be resumed.
	if parState != nil {
		agentNames, err = getNextResumeAgents(ctx, resumeInfo)
		if err != nil {
			return err
		}
	}

	// Fork contexts for each sub-agent
	for i := range a.subAgents {
		childContexts[i] = forkRunCtx(ctx)

		// If we're resuming and this agent has existing events, add them to the child context
		if parState != nil && parState.SubAgentEvents != nil {
			if existingEvents, ok := parState.SubAgentEvents[i]; ok {
				// Add existing events to the child's lane events
				childRunCtx := getRunCtx(childContexts[i])
				if childRunCtx != nil && childRunCtx.Session != nil {
					if childRunCtx.Session.LaneEvents == nil {
						childRunCtx.Session.LaneEvents = &laneEvents{}
					}
					childRunCtx.Session.LaneEvents.Events = append(childRunCtx.Session.LaneEvents.Events, existingEvents...)
				}
			}
		}
	}

	// Cancel check before spawning parallel goroutines. No sub-agent work
	// is in progress, so any cancel mode is honoured at this boundary.
	if cancelCtx := getCancelContext(ctx); cancelCtx != nil && cancelCtx.shouldCancel() {
		// Preserve pending child interrupts; a leaf interrupt would overwrite the
		// checkpoint, drop approval IDs and break the next resume.
		if parState != nil && len(agentNames) > 0 && resumeInfo != nil && resumeInfo.InterruptInfo != nil {
			if wfInfo, ok := resumeInfo.Data.(*WorkflowInterruptInfo); ok && wfInfo != nil && len(wfInfo.ParallelInterruptInfo) > 0 {
				var combined []*InterruptCtx
				for _, ci := range wfInfo.ParallelInterruptInfo {
					if ci != nil {
						combined = append(combined, ci.InterruptContexts...)
					}
				}
				generator.Send(newPreservedChildCancelEvent(cancelCtx, &InterruptInfo{InterruptContexts: combined}))
				return nil
			}
		}
		state := &parallelWorkflowState{}
		event := cancelAtTransition(ctx, "Parallel workflow cancel before spawn", state)
		generator.Send(event)
		return nil
	}

	for i := range a.subAgents {
		wg.Add(1)
		go func(idx int, agent *flowAgent) {
			defer func() {
				panicErr := recover()
				if panicErr != nil {
					e := safe.NewPanicErr(panicErr, debug.Stack())
					generator.Send(&AgentEvent{Err: e})
				}
				wg.Done()
			}()

			var iterator *AsyncIterator[*AgentEvent]

			if _, ok := agentNames[agent.Name(ctx)]; ok {
				childResumeInfo := &ResumeInfo{
					EnableStreaming: resumeInfo.EnableStreaming,
				}
				if wfInfo, ok := resumeInfo.Data.(*WorkflowInterruptInfo); ok && wfInfo != nil {
					childResumeInfo.InterruptInfo = wfInfo.ParallelInterruptInfo[idx]
				}
				childCancelCtx := deriveCheckpointAwareSubAgentCancelContext(childContexts[idx], opts)
				childOpts := appendCancelContextOption(opts, childCancelCtx)
				iterator = agent.Resume(childContexts[idx], childResumeInfo, childOpts...)
			} else if parState != nil {
				// We are resuming, but this child is not in the next points map.
				// This means it finished successfully, so we don't run it.
				return
			} else {
				childCancelCtx := deriveCheckpointAwareSubAgentCancelContext(childContexts[idx], opts)
				childOpts := appendCancelContextOption(opts, childCancelCtx)
				iterator = agent.Run(childContexts[idx], nil, childOpts...)
			}

			for {
				event, ok := iterator.Next()
				if !ok {
					break
				}
				if event.Action != nil && event.Action.internalInterrupted != nil {
					mu.Lock()
					subInterruptSignals = append(subInterruptSignals, event.Action.internalInterrupted)
					dataMap[idx] = event.Action.Interrupted
					mu.Unlock()
					break
				}
				generator.Send(event)
			}
		}(i, a.subAgents[i])
	}

	wg.Wait()

	if len(subInterruptSignals) == 0 {
		// Join all child contexts back to the parent
		joinRunCtxs(ctx, childContexts...)
		return nil
	}

	if len(subInterruptSignals) > 0 {
		// Before interrupting, collect the current events from each child context
		subAgentEvents := make(map[int][]*agentEventWrapper)
		for i, childCtx := range childContexts {
			childRunCtx := getRunCtx(childCtx)
			if childRunCtx != nil && childRunCtx.Session != nil && childRunCtx.Session.LaneEvents != nil {
				subAgentEvents[i] = childRunCtx.Session.LaneEvents.Events
			}
		}

		state := &parallelWorkflowState{
			SubAgentEvents: subAgentEvents,
		}
		event := CompositeInterrupt(ctx, "Parallel workflow interrupted", state, subInterruptSignals...)

		// For backward compatibility, populate the deprecated Data field.
		event.Action.Interrupted.Data = &WorkflowInterruptInfo{
			OrigInput:             getRunCtx(ctx).RootInput,
			ParallelInterruptInfo: dataMap,
		}
		event.AgentName = a.Name(ctx)
		event.RunPath = getRunCtx(ctx).RunPath

		generator.Send(event)
	}

	return nil
}

func cancelAtTransition(ctx context.Context, info string, state any) *AgentEvent {
	// state is the workflow checkpoint state (e.g. sequentialWorkflowState);
	// nil for subContexts because this is a leaf interrupt with no child signals.
	is, err := core.Interrupt(ctx, info, state, nil,
		core.WithLayerPayload(getRunCtx(ctx).RunPath))
	if err != nil {
		return &AgentEvent{Err: err}
	}

	contexts := core.ToInterruptContexts(is, allowedAddressSegmentTypes)

	return &AgentEvent{
		Action: &AgentAction{
			Interrupted: &InterruptInfo{
				InterruptContexts: contexts,
			},
			internalInterrupted: is,
		},
	}
}

// newPreservedChildCancelEvent builds a CancelError that leaves the stored checkpoint
// intact when a workflow is cancelled at a transition with a pending child interrupt.
// It carries no interrupt signal, so the Runner persists no new checkpoint; the saved
// child's approval IDs stay resumable instead of being dropped by a leaf interrupt.
//
// The cancellation is marked handled BEFORE the error is emitted: the cancel wrapper
// runs a deferred markDone when the event drains, and emitting the error unmarked would
// let markDone set stateDone first, making the caller's handle.Wait() report
// ErrExecutionEnded instead of a successful cancellation.
func newPreservedChildCancelEvent(cancelCtx *cancelContext, childInfo *InterruptInfo) *AgentEvent {
	cancelErr, _ := cancelCtx.createAndMarkCancelHandled()
	if childInfo != nil {
		cancelErr.InterruptContexts = childInfo.InterruptContexts
	}
	return &AgentEvent{Err: cancelErr}
}

// SequentialAgentConfig is the configuration for NewSequentialAgent.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
type SequentialAgentConfig struct {
	Name        string
	Description string
	SubAgents   []Agent
}

// ParallelAgentConfig is the configuration for NewParallelAgent.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
type ParallelAgentConfig struct {
	Name        string
	Description string
	SubAgents   []Agent
}

// LoopAgentConfig is the configuration for NewLoopAgent.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
type LoopAgentConfig struct {
	Name        string
	Description string
	SubAgents   []Agent

	MaxIterations int
}

func newWorkflowAgent(ctx context.Context, name, desc string,
	subAgents []Agent, mode workflowAgentMode, maxIterations int) (*flowAgent, error) {

	wa := &workflowAgent{
		name:        name,
		description: desc,
		mode:        mode,

		maxIterations: maxIterations,
	}

	fas := make([]Agent, len(subAgents))
	for i, subAgent := range subAgents {
		fas[i] = toFlowAgent(ctx, subAgent, WithDisallowTransferToParent())
	}

	fa, err := setSubAgents(ctx, wa, fas)
	if err != nil {
		return nil, err
	}

	wa.subAgents = fa.subAgents

	return fa, nil
}

// NewSequentialAgent creates an agent that runs sub-agents sequentially.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
func NewSequentialAgent(ctx context.Context, config *SequentialAgentConfig) (ResumableAgent, error) {
	return newWorkflowAgent(ctx, config.Name, config.Description, config.SubAgents, workflowAgentModeSequential, 0)
}

// NewParallelAgent creates an agent that runs sub-agents in parallel.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
func NewParallelAgent(ctx context.Context, config *ParallelAgentConfig) (ResumableAgent, error) {
	return newWorkflowAgent(ctx, config.Name, config.Description, config.SubAgents, workflowAgentModeParallel, 0)
}

// NewLoopAgent creates an agent that loops over sub-agents with a max iteration limit.
//
// NOT RECOMMENDED: Workflow agents are built on agent transfer with full context sharing,
// which has not proven to be more effective empirically. Consider using
// ChatModelAgent with AgentTool or DeepAgent instead for most multi-agent scenarios.
func NewLoopAgent(ctx context.Context, config *LoopAgentConfig) (ResumableAgent, error) {
	return newWorkflowAgent(ctx, config.Name, config.Description, config.SubAgents, workflowAgentModeLoop, config.MaxIterations)
}
