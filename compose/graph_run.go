/*
 * Copyright 2024 CloudWeGo Authors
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

package compose

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/cloudwego/eino/internal"
	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/internal/serialization"
)

type chanCall struct {
	action          *composableRunnable
	writeTo         []string
	writeToBranches []*GraphBranch

	controls []string // branch must control

	preProcessor, postProcessor *composableRunnable
}

type chanBuilder func(dependencies []string, indirectDependencies []string, zeroValue func() any, emptyStream func() streamReader) channel

type runner struct {
	chanSubscribeTo map[string]*chanCall

	successors          map[string][]string
	dataPredecessors    map[string][]string
	controlPredecessors map[string][]string

	inputChannels *chanCall

	chanBuilder chanBuilder // could be nil
	eager       bool
	dag         bool

	runCtx func(ctx context.Context) context.Context

	options graphCompileOptions

	inputType  reflect.Type
	outputType reflect.Type

	// take effect as a subgraph through toComposableRunnable
	inputStreamFilter          streamMapFilter
	inputConverter             handlerPair
	inputFieldMappingConverter handlerPair

	*genericHelper

	// checks need to do because cannot check at compile
	runtimeCheckEdges    map[string]map[string]bool
	runtimeCheckBranches map[string][]bool

	edgeHandlerManager      *edgeHandlerManager
	preNodeHandlerManager   *preNodeHandlerManager
	preBranchHandlerManager *preBranchHandlerManager

	checkPointer         *checkPointer
	interruptBeforeNodes []string
	interruptAfterNodes  []string

	mergeConfigs map[string]FanInMergeConfig
}

func (r *runner) invoke(ctx context.Context, input any, opts ...Option) (any, error) {
	return r.run(ctx, false, input, opts...)
}

func (r *runner) transform(ctx context.Context, input streamReader, opts ...Option) (streamReader, error) {
	if r.options.localInterrupts {
		return nil, newGraphRunError(errors.New("WithLocalInterrupts only supports Invoke"))
	}
	s, err := r.run(ctx, true, input, opts...)
	if err != nil {
		return nil, err
	}

	return s.(streamReader), nil
}

type runnableCallWrapper func(context.Context, *composableRunnable, any, ...any) (any, error)

func runnableInvoke(ctx context.Context, r *composableRunnable, input any, opts ...any) (any, error) {
	return r.i(ctx, input, opts...)
}

func runnableTransform(ctx context.Context, r *composableRunnable, input any, opts ...any) (any, error) {
	return r.t(ctx, input.(streamReader), opts...)
}

func (r *runner) run(ctx context.Context, isStream bool, input any, opts ...Option) (result any, err error) {
	haveOnStart := false // delay triggering onGraphStart until state initialization is complete, so that the state can be accessed within onGraphStart.
	defer func() {
		if panicValue := recover(); panicValue != nil {
			panic(panicValue)
		}
		if !haveOnStart {
			ctx, input = onGraphStart(ctx, input, isStream)
		}
		if err != nil {
			ctx, err = onGraphError(ctx, err)
		} else {
			ctx, result = onGraphEnd(ctx, result, isStream)
		}
	}()

	var runWrapper runnableCallWrapper
	runWrapper = runnableInvoke
	if isStream {
		runWrapper = runnableTransform
	}

	// Initialize channel and task managers.
	cm := r.initChannelManager(isStream)
	tm := r.initTaskManager(runWrapper, getGraphCancel(ctx), opts...)
	maxSteps := r.options.maxRunSteps

	maxSteps, err = r.resolveMaxSteps(maxSteps, opts)
	if err != nil {
		return nil, err
	}

	// Extract and validate options for each node.
	optMap, extractErr := extractOption(r.chanSubscribeTo, opts...)
	if extractErr != nil {
		return nil, newGraphRunError(fmt.Errorf("graph extract option fail: %w", extractErr))
	}

	path, isSubGraph := getNodePath(ctx)
	checkPointID, writeToCheckPointID, stateModifier, forceNewRun := getCheckPointInfo(opts...)
	subGraphCheckpointPublisher := getSubGraphCheckpointPublisher(opts...)
	ctx, cp, err := r.loadCheckPoint(ctx, path, cm, checkPointID, stateModifier, forceNewRun)
	if err != nil {
		return nil, err
	}
	if cp == nil && r.runCtx != nil {
		ctx = r.runCtx(ctx)
	}
	ctx, input = onGraphStart(ctx, input, isStream)
	haveOnStart = true

	// A DAG can accumulate waits over several batches. Keep them local to
	// this invocation so concurrent calls do not share interrupt state.
	local := r.options.localInterrupts
	tempInfo := newInterruptTempInfo()
	saveInterrupt := func(pending []*task) error {
		return r.handleInterrupt(ctx, tempInfo, pending, cm.channels, isStream, isSubGraph,
			writeToCheckPointID, subGraphCheckpointPublisher)
	}

	var nextTasks []*task
	if cp != nil {
		if local {
			// Default-mode checkpoints may leave ready siblings in channels.
			// Only newly ready nodes can hit another before breakpoint.
			if !tm.interruptRequested() {
				tempInfo.interruptBeforeNodes, err = r.restoreReadyInputs(cm, cp)
				if err != nil {
					return nil, newGraphRunError(fmt.Errorf("restore ready inputs fail: %w", err))
				}
				// A timed-out task can still mutate the state it received.
				// Save only the previous waits, before handing state to tasks.
				if tm.cancel != nil && len(cp.RerunNodes) > 0 && !tempInfo.hasBreakpoint() {
					tempInfo.previousWaits, err = r.checkPointer.snapshotSerializer(ctx).Marshal(&checkpoint{
						InterruptID2Addr:  cp.InterruptID2Addr,
						InterruptID2State: cp.InterruptID2State,
					})
					if err != nil {
						return nil, newGraphRunError(fmt.Errorf("snapshot interrupt state: %w", err))
					}
				}
			}
			// Building tasks consumes nested checkpoints and resume targets.
			// Stop before doing either, including when only END is ready.
			if tempInfo.hasBreakpoint() || tm.interruptRequested() {
				tempInfo.restored = cp
				return nil, saveInterrupt(nil)
			}
		}

		nextTasks, err = r.restoreTasks(ctx, cp.Inputs, cp.SkipPreHandler, cp.RerunNodes, isStream, optMap)
		if err != nil {
			return nil, newGraphRunError(fmt.Errorf("restore tasks fail: %w", err))
		}
	} else {
		var isEnd bool
		nextTasks, result, isEnd, err = r.calculateNextTasks(ctx, []*task{{
			nodeKey: START,
			call:    r.inputChannels,
			output:  input,
		}}, cm, optMap)
		if err != nil {
			return nil, newGraphRunError(fmt.Errorf("calculate next tasks fail: %w", err))
		}
		if isEnd {
			return result, nil
		}
		if len(nextTasks) == 0 && !local {
			return nil, newGraphRunError(fmt.Errorf("no tasks to execute after graph start"))
		}

		// A START branch can request a stop before the first batch is submitted.
		tempInfo.interruptBeforeNodes = getHitKey(nextTasks, r.interruptBeforeNodes)
		if tempInfo.hasBreakpoint() || (local && tm.interruptRequested()) {
			return nil, saveInterrupt(nextTasks)
		}
	}

	var lastCompletedTasks []*task
	for step := 0; ; step++ {
		select {
		case <-ctx.Done():
			_, _ = tm.waitAll()
			return nil, newGraphRunError(fmt.Errorf("context has been canceled: %w", ctx.Err()))
		default:
		}
		if !r.dag && step >= maxSteps {
			return nil, newGraphRunError(ErrExceedMaxSteps)
		}

		if len(nextTasks) == 0 && tm.num == 0 {
			// Reading END converts and consumes its inputs. Keep them in the
			// checkpoint until every independent path has finished.
			if local {
				if tempInfo.hasWaitingNodes() {
					return nil, saveInterrupt(nil)
				}
				value, ready, readErr := cm.readChannel(END)
				if readErr != nil {
					return nil, newGraphRunError(readErr)
				}
				if ready {
					return value, nil
				}
			}
			return nil, newGraphRunError(fmt.Errorf("no tasks to execute, last completed nodes: %v", printTask(lastCompletedTasks)))
		}

		if err = tm.submit(nextTasks); err != nil {
			return nil, newGraphRunError(fmt.Errorf("failed to submit tasks: %w", err))
		}

		completed, canceled, timedOut := tm.wait()
		if !local {
			tempInfo.collectCanceledInfo(canceled, timedOut, completed)
		}
		if err = r.resolveInterruptCompletedTasks(tempInfo, completed); err != nil {
			return nil, err
		}
		lastCompletedTasks = completed

		// By default an interrupt stops scheduling immediately. In local
		// mode only successful tasks release their successors' dependencies.
		if local || !tempInfo.hasWaitingNodes() {
			var isEnd bool
			nextTasks, result, isEnd, err = r.calculateNextTasks(ctx, tempInfo.successfulTasks(completed), cm, optMap)
			if err != nil {
				return nil, newGraphRunError(fmt.Errorf("failed to calculate next tasks: %w", err))
			}
			if isEnd {
				return result, nil
			}

			// A post-handler or branch may request a stop after wait received
			// the task result. Do not submit its successors on the next step.
			if local {
				canceled = canceled || tm.interruptRequested()
				tempInfo.collectCanceledInfo(canceled, timedOut, completed)
			}
			tempInfo.interruptBeforeNodes = getHitKey(nextTasks, r.interruptBeforeNodes)
			if !canceled && !tempInfo.hasBreakpoint() {
				continue
			}
		}

		// A global stop drains outstanding work under the existing timeout.
		// Include late interrupts in the same checkpoint as earlier waits.
		drained, timedOut := tm.waitAll()
		tempInfo.addTimedOut(timedOut)
		if err = r.resolveInterruptCompletedTasks(tempInfo, drained); err != nil {
			return nil, err
		}
		if !local && tempInfo.hasWaitingNodes() {
			// Preserve the default checkpoint layout: leave ready data in
			// the channels and restore only the interrupted tasks up front.
			successful := tempInfo.successfulTasks(append(completed, drained...))
			if err = r.forwardCompletedTasks(ctx, successful, cm); err != nil {
				return nil, fmt.Errorf("failed to forward completed tasks in interrupt: %w", err)
			}
			return nil, saveInterrupt(nil)
		}

		more, value, isEnd, calcErr := r.calculateNextTasks(ctx, tempInfo.successfulTasks(drained), cm, optMap)
		if calcErr != nil {
			return nil, newGraphRunError(fmt.Errorf("failed to calculate next tasks: %w", calcErr))
		}
		if isEnd {
			return value, nil
		}

		tempInfo.interruptBeforeNodes = append(tempInfo.interruptBeforeNodes, getHitKey(more, r.interruptBeforeNodes)...)
		return nil, saveInterrupt(append(nextTasks, more...))
	}
}

func (r *runner) resolveMaxSteps(maxSteps int, opts []Option) (int, error) {
	if r.dag {
		for i := range opts {
			if opts[i].maxRunSteps > 0 {
				return 0, newGraphRunError(fmt.Errorf("cannot set max run steps in dag"))
			}
		}
		return maxSteps, nil
	}
	for i := range opts {
		if opts[i].maxRunSteps > 0 {
			maxSteps = opts[i].maxRunSteps
		}
	}
	if maxSteps < 1 {
		return 0, newGraphRunError(errors.New("max run steps limit must be at least 1"))
	}
	return maxSteps, nil
}

func (r *runner) loadCheckPoint(ctx context.Context, path *NodePath, cm *channelManager,
	checkPointID *string, stateModifier StateModifier, forceNewRun bool) (context.Context, *checkpoint, error) {
	if checkPointID != nil && r.checkPointer.store == nil {
		return ctx, nil, newGraphRunError(fmt.Errorf("receive checkpoint id but have not set checkpoint store"))
	}
	// A nested checkpoint supplied by the parent takes precedence over the store.
	cp := getCheckPointFromCtx(ctx)
	fromStore := cp == nil && checkPointID != nil && !forceNewRun
	var err error
	if fromStore {
		cp, err = getCheckPointFromStore(ctx, *checkPointID, r.checkPointer)
		if err != nil {
			return ctx, nil, newGraphRunError(fmt.Errorf("load checkpoint from store fail: %w", err))
		}
	}
	if cp == nil {
		return ctx, nil, nil
	}
	if err = r.validateCheckpointIntegrity(cp); err != nil {
		return ctx, nil, newGraphRunError(fmt.Errorf("invalid checkpoint: %w", err))
	}
	if fromStore {
		path = NewNodePath()
		ctx = setStateModifier(ctx, stateModifier)
		ctx = setCheckPointToCtx(ctx, cp, r.checkPointer.serializer)
	}
	ctx, err = r.restoreCheckPointState(ctx, *path, getStateModifier(ctx), cp, cm.isStream, cm)
	return ctx, cp, err
}

func (r *runner) restoreCheckPointState(
	ctx context.Context,
	path NodePath,
	sm StateModifier,
	cp *checkpoint,
	isStream bool,
	cm *channelManager,
) (context.Context, error) {
	err := r.checkPointer.restoreCheckPoint(cp, isStream)
	if err != nil {
		return ctx, newGraphRunError(fmt.Errorf("restore checkpoint fail: %w", err))
	}

	err = cm.loadChannels(cp.Channels)
	if err != nil {
		return ctx, newGraphRunError(err)
	}
	if sm != nil && cp.State != nil {
		err = sm(ctx, path, cp.State)
		if err != nil {
			return ctx, newGraphRunError(fmt.Errorf("state modifier fail: %w", err))
		}
	}
	if cp.State != nil {
		isResumeTarget, hasData, data := GetResumeContext[any](ctx)
		if isResumeTarget && hasData {
			cp.State = data
		}

		var parent *internalState
		if prev := ctx.Value(stateKey{}); prev != nil {
			if p, ok := prev.(*internalState); ok {
				parent = p
			}
		}

		ctx = context.WithValue(ctx, stateKey{}, &internalState{state: cp.State, parent: parent})
	}

	return ctx, nil
}

func (r *runner) restoreReadyInputs(cm *channelManager, cp *checkpoint) ([]string, error) {
	ready, err := cm.getFromReadyChannels(true)
	if err != nil {
		return nil, err
	}
	if cp.Inputs == nil {
		cp.Inputs = make(map[string]any)
	}
	for _, key := range cp.RerunNodes {
		delete(ready, key)
	}
	for key, input := range ready {
		if _, pending := cp.Inputs[key]; pending {
			delete(ready, key)
			continue
		}
		cp.Inputs[key] = input
	}
	var before []string
	for _, key := range r.interruptBeforeNodes {
		if _, ok := ready[key]; ok {
			before = append(before, key)
		}
	}
	return before, nil
}

func newInterruptTempInfo() *interruptTempInfo {
	return &interruptTempInfo{
		subGraphInterrupts:  map[string]*subGraphInterruptError{},
		rerunInputs:         make(map[string]any),
		interruptRerunExtra: map[string]any{},
	}
}

type interruptTempInfo struct {
	restored             *checkpoint
	subGraphInterrupts   map[string]*subGraphInterruptError
	subGraphBreakpoint   bool
	interruptRerunNodes  []string
	interruptBeforeNodes []string
	interruptAfterNodes  []string
	interruptRerunExtra  map[string]any
	rerunInputs          map[string]any // A nil value marks a rerun without a persisted input.
	timedOut             map[string]bool
	previousWaits        []byte

	signals []*core.InterruptSignal
}

func (ti *interruptTempInfo) hasWaitingNodes() bool {
	return len(ti.subGraphInterrupts) > 0 || len(ti.interruptRerunNodes) > 0
}

func (ti *interruptTempInfo) hasBreakpoint() bool {
	return ti.subGraphBreakpoint || len(ti.interruptBeforeNodes) > 0 || len(ti.interruptAfterNodes) > 0
}

// Breakpoints stop scheduling in the enclosing graph, but their node names
// stay in the graph that owns them. Ordinary subgraph waits remain local.
func hasNestedBreakpoint(info *InterruptInfo) bool {
	if info == nil {
		return false
	}
	if len(info.BeforeNodes) > 0 || len(info.AfterNodes) > 0 {
		return true
	}
	for _, sub := range info.SubGraphs {
		if hasNestedBreakpoint(sub) {
			return true
		}
	}
	return false
}

// The reporting task can be a consumer of an interrupted stream. Only
// persist the original input of the producer that will actually rerun.
func (ti *interruptTempInfo) addRerun(key string, t *task) {
	if _, exists := ti.rerunInputs[key]; !exists {
		ti.interruptRerunNodes = append(ti.interruptRerunNodes, key)
		ti.rerunInputs[key] = nil
	}
	if t.nodeKey == key && t.originalInput != nil {
		ti.rerunInputs[key] = t.originalInput
	}
}

func (ti *interruptTempInfo) successfulTasks(completed []*task) []*task {
	if !ti.hasWaitingNodes() {
		return completed
	}
	var successful []*task
	for _, t := range completed {
		if _, rerun := ti.rerunInputs[t.nodeKey]; !rerun && t.err == nil {
			successful = append(successful, t)
		}
	}
	return successful
}

func (ti *interruptTempInfo) appendSignal(signal *core.InterruptSignal) {
	if signal == nil {
		return
	}
	for _, existing := range ti.signals {
		if existing == signal || signal.ID != "" && existing.ID == signal.ID {
			return
		}
	}
	ti.signals = append(ti.signals, signal)
}

func (ti *interruptTempInfo) addTimedOut(tasks []*task) {
	for _, t := range tasks {
		ti.addRerun(t.nodeKey, t)
		if ti.previousWaits == nil {
			continue
		}
		if ti.timedOut == nil {
			ti.timedOut = make(map[string]bool, len(tasks))
		}
		ti.timedOut[t.nodeKey] = true
	}
}

func (ti *interruptTempInfo) collectCanceledInfo(canceled bool, canceledTasks, completedTasks []*task) {
	if !canceled {
		return
	}

	if len(canceledTasks) > 0 {
		ti.addTimedOut(canceledTasks)
	} else {
		// A graceful stop covers the whole batch, including any explicit
		// after breakpoints already recorded for these same tasks.
		ti.interruptAfterNodes = ti.interruptAfterNodes[:0]
		for _, t := range completedTasks {
			ti.interruptAfterNodes = append(ti.interruptAfterNodes, t.nodeKey)
		}
	}
}

func (r *runner) resolveInterruptCompletedTasks(tempInfo *interruptTempInfo, completedTasks []*task) (err error) {
	for _, completedTask := range completedTasks {
		if completedTask.err != nil {
			if info := isSubGraphInterrupt(completedTask.err); info != nil {
				tempInfo.subGraphInterrupts[completedTask.nodeKey] = info
				tempInfo.appendSignal(info.signal)
				if r.options.localInterrupts && hasNestedBreakpoint(info.Info) {
					tempInfo.subGraphBreakpoint = true
				}
				continue
			}

			ire := &core.InterruptSignal{}
			if errors.As(completedTask.err, &ire) {
				// A downstream node can observe an interrupt while consuming a
				// stream produced by an earlier node. Rerun the addressed node.
				rerunNodeKey := r.interruptOriginNodeKey(completedTask, ire.Address)
				tempInfo.addRerun(rerunNodeKey, completedTask)
				if ire.Info != nil {
					tempInfo.interruptRerunExtra[rerunNodeKey] = ire.InterruptInfo.Info
				}

				tempInfo.appendSignal(ire)
				continue
			}

			return wrapGraphNodeError(completedTask.nodeKey, completedTask.err)
		}

		for _, key := range r.interruptAfterNodes {
			if key == completedTask.nodeKey {
				tempInfo.interruptAfterNodes = append(tempInfo.interruptAfterNodes, key)
				break
			}
		}
	}
	return nil
}

func (r *runner) interruptOriginNodeKey(completedTask *task, address Address) string {
	taskAddress := GetCurrentAddress(completedTask.ctx)
	if len(taskAddress) == 0 || taskAddress[len(taskAddress)-1].Type != AddressSegmentNode {
		return completedTask.nodeKey
	}

	graphAddress := taskAddress[:len(taskAddress)-1]
	if len(address) <= len(graphAddress) || !address[:len(graphAddress)].Equals(graphAddress) {
		return completedTask.nodeKey
	}

	segment := address[len(graphAddress)]
	if segment.Type == AddressSegmentNode {
		if _, ok := r.chanSubscribeTo[segment.ID]; ok {
			return segment.ID
		}
	}
	return completedTask.nodeKey
}

func getHitKey(tasks []*task, keys []string) []string {
	var ret []string
	for _, t := range tasks {
		for _, key := range keys {
			if key == t.nodeKey {
				ret = append(ret, t.nodeKey)
			}
		}
	}
	return ret
}

func (r *runner) interruptContextError(ctx context.Context) error {
	if !r.options.localInterrupts {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return newGraphRunError(fmt.Errorf("context has been canceled: %w", err))
	}
	return nil
}

func (r *runner) handleInterrupt(
	ctx context.Context,
	tempInfo *interruptTempInfo,
	nextTasks []*task,
	channels map[string]channel,
	isStream bool,
	isSubGraph bool,
	checkPointID *string,
	publishSubGraphCheckpoint func(*subGraphInterruptError),
) error {
	if err := r.interruptContextError(ctx); err != nil {
		return err
	}
	cp := tempInfo.restored
	if cp == nil {
		cp = &checkpoint{Inputs: make(map[string]any), SkipPreHandler: make(map[string]bool)}
	}
	cp.Channels = channels
	if r.runCtx != nil {
		// current graph has enable state
		if state, ok := ctx.Value(stateKey{}).(*internalState); ok {
			state.mu.Lock()
			copiedState, err := deepCopyState(state.state)
			state.mu.Unlock()
			if err != nil {
				return fmt.Errorf("failed to copy state: %w", err)
			}
			cp.State = copiedState
		}
	}

	intInfo := &InterruptInfo{
		State:           cp.State,
		AfterNodes:      tempInfo.interruptAfterNodes,
		BeforeNodes:     tempInfo.interruptBeforeNodes,
		RerunNodes:      tempInfo.interruptRerunNodes,
		RerunNodesExtra: tempInfo.interruptRerunExtra,
		SubGraphs:       make(map[string]*InterruptInfo),
	}

	info := cp.State

	is, err := core.Interrupt(ctx, info, nil, tempInfo.signals)
	if err != nil {
		return fmt.Errorf("failed to interrupt: %w", err)
	}

	if tempInfo.restored != nil {
		restorePendingInfo(cp, intInfo)
		restorePendingSignals(cp, is, nil)
	} else if len(tempInfo.timedOut) > 0 {
		var previous checkpoint
		if err = r.checkPointer.snapshotSerializer(ctx).Unmarshal(tempInfo.previousWaits, &previous); err != nil {
			return fmt.Errorf("restore interrupt state: %w", err)
		}
		restorePendingSignals(&previous, is, tempInfo.timedOut)
	}
	cp.InterruptID2Addr, cp.InterruptID2State = core.SignalToPersistenceMaps(is)

	for _, t := range nextTasks {
		cp.Inputs[t.nodeKey] = t.input
	}
	if tempInfo.hasWaitingNodes() {
		cp.SubGraphs = make(map[string]*checkpoint)
		for key, sub := range tempInfo.subGraphInterrupts {
			cp.RerunNodes = append(cp.RerunNodes, key)
			cp.SkipPreHandler[key] = true
			cp.SubGraphs[key] = sub.CheckPoint
			intInfo.SubGraphs[key] = sub.Info
		}
		cp.RerunNodes = append(cp.RerunNodes, tempInfo.interruptRerunNodes...)
		for key, input := range tempInfo.rerunInputs {
			if input != nil {
				cp.Inputs[key] = input
			}
		}
		if err = r.validateCheckpointIntegrity(cp); err != nil {
			return fmt.Errorf("invalid checkpoint: %w", err)
		}
	}
	err = r.checkPointer.convertCheckPoint(cp, isStream, is)
	if err != nil {
		return fmt.Errorf("failed to convert checkpoint: %w", err)
	}
	if !isSubGraph && checkPointID != nil {
		if err = r.checkPointer.set(ctx, *checkPointID, cp); err != nil {
			return fmt.Errorf("failed to set checkpoint: %w, checkPointID: %s", err, *checkPointID)
		}
	}
	// The store may finish writing even if the context was canceled during Set.
	if err = r.interruptContextError(ctx); err != nil {
		return err
	}
	if isSubGraph {
		subGraphInterrupt := &subGraphInterruptError{
			Info:       intInfo,
			CheckPoint: cp,
			signal:     is,
		}
		if publishSubGraphCheckpoint != nil {
			publishSubGraphCheckpoint(subGraphInterrupt)
		}
		return subGraphInterrupt
	}

	intInfo.InterruptContexts = core.ToInterruptContexts(is, nil)
	return &interruptError{Info: intInfo}
}

// Before dispatch all waits are pending. After dispatch only timed-out nodes
// lack a result that can replace or clear their previous interrupt state.
func restorePendingSignals(cp *checkpoint, is *core.InterruptSignal, timedOut map[string]bool) {
	n := len(is.Address)
	for id, addr := range cp.InterruptID2Addr {
		if timedOut != nil {
			if len(addr) <= n || !addr[:n].Equals(is.Address) || addr[n].Type != AddressSegmentNode || !timedOut[addr[n].ID] {
				continue
			}
		} else if addr.Equals(is.Address) {
			is.ID, is.InterruptState = id, cp.InterruptID2State[id]
			continue
		}
		is.Subs = append(is.Subs, &core.InterruptSignal{
			ID: id, Address: addr, InterruptState: cp.InterruptID2State[id],
		})
	}
}

func restorePendingInfo(cp *checkpoint, info *InterruptInfo) {
	for _, key := range cp.RerunNodes {
		if sub := cp.SubGraphs[key]; sub != nil {
			nested := &InterruptInfo{State: sub.State, SubGraphs: make(map[string]*InterruptInfo)}
			restorePendingInfo(sub, nested)
			info.SubGraphs[key] = nested
		} else {
			info.RerunNodes = append(info.RerunNodes, key)
		}
	}
}

// deepCopyState creates a deep copy of the state using serialization
func deepCopyState(state any) (any, error) {
	if state == nil {
		return nil, nil
	}
	serializer := &serialization.InternalSerializer{}
	data, err := serializer.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal state: %w", err)
	}

	// Create new instance of the same type
	stateType := reflect.TypeOf(state)
	isPtr := stateType.Kind() == reflect.Ptr
	if isPtr {
		stateType = stateType.Elem()
	}
	newStatePtr := reflect.New(stateType).Interface()
	if err := serializer.Unmarshal(data, newStatePtr); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state: %w", err)
	}
	if isPtr {
		return newStatePtr, nil
	}
	return reflect.ValueOf(newStatePtr).Elem().Interface(), nil
}

func (r *runner) forwardCompletedTasks(ctx context.Context, completed []*task, cm *channelManager) error {
	values, controls, err := r.resolveCompletedTasks(ctx, completed, cm.isStream, cm)
	if err != nil {
		return err
	}
	if err = cm.updateValues(ctx, values); err != nil {
		return fmt.Errorf("update channel fail: %w", err)
	}
	if err = cm.updateDependencies(ctx, controls); err != nil {
		return fmt.Errorf("update channel fail: %w", err)
	}
	return nil
}

func (r *runner) calculateNextTasks(ctx context.Context, completedTasks []*task, cm *channelManager, optMap map[string][]any) ([]*task, any, bool, error) {
	if err := r.forwardCompletedTasks(ctx, completedTasks, cm); err != nil {
		return nil, nil, false, err
	}
	nodeMap, err := cm.getFromReadyChannels(r.options.localInterrupts)
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to update and get channels: %w", err)
	}
	var nextTasks []*task
	if len(nodeMap) > 0 {
		// Check if we've reached the END node.
		if v, ok := nodeMap[END]; ok {
			return nil, v, true, nil
		}

		// Create and submit the next batch of tasks.
		nextTasks, err = r.createTasks(ctx, nodeMap, optMap)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to create tasks: %w", err)
		}
	}
	return nextTasks, nil, false, nil
}

func (r *runner) createTasks(ctx context.Context, nodeMap map[string]any, optMap map[string][]any) ([]*task, error) {
	var nextTasks []*task
	for nodeKey, nodeInput := range nodeMap {
		call, ok := r.chanSubscribeTo[nodeKey]
		if !ok {
			return nil, fmt.Errorf("node[%s] has not been registered", nodeKey)
		}

		taskCtx := ctx
		var subGraphCheckpointReady <-chan *subGraphInterruptError
		taskOpts := optMap[nodeKey]
		if call.action.nodeInfo != nil && call.action.nodeInfo.compileOption != nil {
			taskCtx = forwardCheckPoint(taskCtx, nodeKey)
		}
		if isSubGraphCall(call) {
			taskOpts, subGraphCheckpointReady = withSubGraphCheckpointPublisher(taskOpts)
		}

		nextTasks = append(nextTasks, &task{
			ctx:                     AppendAddressSegment(taskCtx, AddressSegmentNode, nodeKey),
			nodeKey:                 nodeKey,
			call:                    call,
			input:                   nodeInput,
			option:                  taskOpts,
			subGraphCheckpointReady: subGraphCheckpointReady,
		})
	}
	return nextTasks, nil
}

func getCheckPointInfo(opts ...Option) (checkPointID *string, writeToCheckPointID *string, stateModifier StateModifier, forceNewRun bool) {
	for _, opt := range opts {
		if opt.checkPointID != nil {
			checkPointID = opt.checkPointID
		}
		if opt.writeToCheckPointID != nil {
			writeToCheckPointID = opt.writeToCheckPointID
		}
		if opt.stateModifier != nil {
			stateModifier = opt.stateModifier
		}
		forceNewRun = opt.forceNewRun
	}
	if writeToCheckPointID == nil {
		writeToCheckPointID = checkPointID
	}
	return
}

func (r *runner) restoreTasks(
	ctx context.Context,
	inputs map[string]any,
	skipPreHandler map[string]bool,
	rerunNodes []string,
	isStream bool,
	optMap map[string][]any) ([]*task, error) {
	ret := make([]*task, 0, len(inputs))
	syntheticInputs := make(map[string]struct{})
	for _, key := range rerunNodes {
		if _, hasInput := inputs[key]; hasInput {
			continue
		}

		call, ok := r.chanSubscribeTo[key]
		if !ok {
			return nil, fmt.Errorf("channel[%s] from checkpoint is not registered", key)
		}
		if isStream {
			inputs[key] = call.action.inputEmptyStream()
		} else {
			inputs[key] = call.action.inputZeroValue()
		}
		syntheticInputs[key] = struct{}{}
	}
	for key, input := range inputs {
		call, ok := r.chanSubscribeTo[key]
		if !ok {
			return nil, fmt.Errorf("channel[%s] from checkpoint is not registered", key)
		}

		taskCtx := ctx
		var subGraphCheckpointReady <-chan *subGraphInterruptError
		taskOpts := optMap[key]
		if call.action.nodeInfo != nil && call.action.nodeInfo.compileOption != nil {
			// sub graph
			taskCtx = forwardCheckPoint(taskCtx, key)
		}
		if isSubGraphCall(call) {
			taskOpts, subGraphCheckpointReady = withSubGraphCheckpointPublisher(taskOpts)
		}

		newTask := &task{
			ctx:                     AppendAddressSegment(taskCtx, AddressSegmentNode, key),
			nodeKey:                 key,
			call:                    call,
			input:                   input,
			option:                  taskOpts,
			skipPreHandler:          skipPreHandler[key],
			subGraphCheckpointReady: subGraphCheckpointReady,
		}
		if _, ok := syntheticInputs[key]; ok {
			newTask.syntheticRerunInput = true
		}
		ret = append(ret, newTask)
	}
	return ret, nil
}

func (r *runner) validateCheckpointIntegrity(cp *checkpoint) error {
	for _, key := range cp.RerunNodes {
		call, ok := r.chanSubscribeTo[key]
		if !ok || !isSubGraphCall(call) {
			continue
		}
		if subCP, hasSubGraph := cp.SubGraphs[key]; hasSubGraph && subCP != nil {
			continue
		}
		if _, hasInput := cp.Inputs[key]; hasInput {
			continue
		}
		return fmt.Errorf("subgraph node %q is marked for rerun without a nested checkpoint or persisted input", key)
	}
	return nil
}

func isSubGraphCall(call *chanCall) bool {
	if call == nil || call.action == nil || call.action.meta == nil {
		return false
	}
	cmp := call.action.meta.component
	return cmp == ComponentOfGraph || cmp == ComponentOfChain || cmp == ComponentOfWorkflow
}

func (r *runner) resolveCompletedTasks(ctx context.Context, completedTasks []*task, isStream bool, cm *channelManager) (map[string]map[string]any, map[string][]string, error) {
	writeChannelValues := make(map[string]map[string]any)
	newDependencies := make(map[string][]string)
	for _, t := range completedTasks {
		for _, key := range t.call.controls {
			newDependencies[key] = append(newDependencies[key], t.nodeKey)
		}

		// update channel & new_next_tasks
		vs := copyItem(t.output, len(t.call.writeTo)+len(t.call.writeToBranches)*2)
		nextNodeKeys, err := r.calculateBranch(ctx, t.nodeKey, t.call,
			vs[len(t.call.writeTo)+len(t.call.writeToBranches):], isStream, cm)
		if err != nil {
			return nil, nil, fmt.Errorf("calculate next step fail, node: %s, error: %w", t.nodeKey, err)
		}

		for _, key := range nextNodeKeys {
			newDependencies[key] = append(newDependencies[key], t.nodeKey)
		}
		nextNodeKeys = append(nextNodeKeys, t.call.writeTo...)

		// If branches generates more than one successor, the inputs need to be copied accordingly.
		if len(nextNodeKeys) > 0 {
			toCopyNum := len(nextNodeKeys) - len(t.call.writeTo) - len(t.call.writeToBranches)
			nVs := copyItem(vs[len(t.call.writeTo)+len(t.call.writeToBranches)-1], toCopyNum+1)
			vs = append(vs[:len(t.call.writeTo)+len(t.call.writeToBranches)-1], nVs...)

			for i, next := range nextNodeKeys {
				if _, ok := writeChannelValues[next]; !ok {
					writeChannelValues[next] = make(map[string]any)
				}
				writeChannelValues[next][t.nodeKey] = vs[i]
			}
		}
	}
	return writeChannelValues, newDependencies, nil
}

func (r *runner) calculateBranch(ctx context.Context, curNodeKey string, startChan *chanCall, input []any, isStream bool, cm *channelManager) ([]string, error) {
	if len(input) < len(startChan.writeToBranches) {
		// unreachable
		return nil, errors.New("calculate next input length is shorter than branches")
	}

	ret := make([]string, 0, len(startChan.writeToBranches))

	skippedNodes := make(map[string]struct{})
	for i, branch := range startChan.writeToBranches {
		// check branch input type if needed
		var err error
		input[i], err = r.preBranchHandlerManager.handle(curNodeKey, i, input[i], isStream)
		if err != nil {
			return nil, fmt.Errorf("branch[%s]-[%d] pre handler fail: %w", curNodeKey, branch.idx, err)
		}

		// process branch output
		var ws []string
		if isStream {
			ws, err = branch.collect(ctx, input[i].(streamReader))
			if err != nil {
				return nil, fmt.Errorf("branch collect run error: %w", err)
			}
		} else {
			ws, err = branch.invoke(ctx, input[i])
			if err != nil {
				return nil, fmt.Errorf("branch invoke run error: %w", err)
			}
		}

		for node := range branch.endNodes {
			skipped := true
			for _, w := range ws {
				if node == w {
					skipped = false
					break
				}
			}
			if skipped {
				skippedNodes[node] = struct{}{}
			}
		}

		ret = append(ret, ws...)
	}

	// When a node has multiple branches,
	// there may be a situation where a succeeding node is selected by some branches and discarded by the other branches,
	// in which case the succeeding node should not be skipped.
	var skippedNodeList []string
	for _, selected := range ret {
		if _, ok := skippedNodes[selected]; ok {
			delete(skippedNodes, selected)
		}
	}
	for skipped := range skippedNodes {
		skippedNodeList = append(skippedNodeList, skipped)
	}

	err := cm.reportBranch(curNodeKey, skippedNodeList)
	if err != nil {
		return nil, err
	}
	return ret, nil
}

func (r *runner) initTaskManager(runWrapper runnableCallWrapper, cancelVal *graphCancelSignal, opts ...Option) *taskManager {
	tm := &taskManager{
		runWrapper:        runWrapper,
		opts:              opts,
		needAll:           !r.eager,
		done:              internal.NewUnboundedChan[*task](),
		runningTasks:      make(map[string]*task),
		persistRerunInput: cancelVal != nil,
	}
	if cancelVal != nil {
		tm.cancel = cancelVal
	}
	return tm
}

func (r *runner) initChannelManager(isStream bool) *channelManager {
	builder := r.chanBuilder
	if builder == nil {
		builder = pregelChannelBuilder
	}

	chs := make(map[string]channel)
	for ch := range r.chanSubscribeTo {
		chs[ch] = builder(r.controlPredecessors[ch], r.dataPredecessors[ch], r.chanSubscribeTo[ch].action.inputZeroValue, r.chanSubscribeTo[ch].action.inputEmptyStream)
	}

	chs[END] = builder(r.controlPredecessors[END], r.dataPredecessors[END], r.outputZeroValue, r.outputEmptyStream)

	dataPredecessors := make(map[string]map[string]struct{})
	for k, vs := range r.dataPredecessors {
		dataPredecessors[k] = make(map[string]struct{})
		for _, v := range vs {
			dataPredecessors[k][v] = struct{}{}
		}
	}
	controlPredecessors := make(map[string]map[string]struct{})
	for k, vs := range r.controlPredecessors {
		controlPredecessors[k] = make(map[string]struct{})
		for _, v := range vs {
			controlPredecessors[k][v] = struct{}{}
		}
	}

	for k, v := range chs {
		if cfg, ok := r.mergeConfigs[k]; ok {
			v.setMergeConfig(cfg)
		}
	}

	return &channelManager{
		isStream:            isStream,
		channels:            chs,
		successors:          r.successors,
		dataPredecessors:    dataPredecessors,
		controlPredecessors: controlPredecessors,

		edgeHandlerManager:    r.edgeHandlerManager,
		preNodeHandlerManager: r.preNodeHandlerManager,
	}
}

func (r *runner) toComposableRunnable() *composableRunnable {
	cr := &composableRunnable{
		i: func(ctx context.Context, input any, opts ...any) (output any, err error) {
			tos, err := convertOption[Option](opts...)
			if err != nil {
				return nil, err
			}
			return r.invoke(ctx, input, tos...)
		},
		t: func(ctx context.Context, input streamReader, opts ...any) (output streamReader, err error) {
			tos, err := convertOption[Option](opts...)
			if err != nil {
				return nil, err
			}
			return r.transform(ctx, input, tos...)
		},

		inputType:     r.inputType,
		outputType:    r.outputType,
		genericHelper: r.genericHelper,
		optionType:    nil, // if option type is nil, graph will transmit all options.
	}

	return cr
}

func copyItem(item any, n int) []any {
	if n < 2 {
		return []any{item}
	}

	ret := make([]any, n)
	if s, ok := item.(streamReader); ok {
		ss := s.copy(n)
		for i := range ret {
			ret[i] = ss[i]
		}

		return ret
	}

	for i := range ret {
		ret[i] = item
	}

	return ret
}

func printTask(ts []*task) string {
	if len(ts) == 0 {
		return "[]"
	}
	sb := strings.Builder{}
	sb.WriteString("[")
	for i := 0; i < len(ts)-1; i++ {
		sb.WriteString(ts[i].nodeKey)
		sb.WriteString(", ")
	}
	sb.WriteString(ts[len(ts)-1].nodeKey)
	sb.WriteString("]")
	return sb.String()
}
