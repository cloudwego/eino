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
	"fmt"
)

func pregelChannelBuilder(_ []string, _ []string, zero func() any, _ func() streamReader) channel {
	return &pregelChannel{Values: make(map[string]any), zeroValue: zero}
}

type pregelChannel struct {
	Values    map[string]any
	Order     *pregelOrder
	Held      bool
	Retry     map[string]pregelRetry
	Forwarded string

	zeroValue    func() any
	selective    bool
	predecessors int
	waitAll      bool
	feedback     map[string]bool
	passthrough  bool
	toolInfo     *nodeInfo
	mergeConfig  FanInMergeConfig
}

// Only nodes on a path to a selected join need to checkpoint report order.
type pregelOrder struct {
	Position   int
	Bypassed   map[string]bool
	Unreported int // predecessors still able to deliver for this ordinary invocation
	Inputs     []int
	NextBatch  int
	NextOutput int
	Pending    map[int]pregelBatch
}

type pregelBatch struct {
	Values   map[string]any
	Skipped  map[string]bool
	Reserved int // one-based output position reserved by an ordinary node
}

func (r *runner) configureJoins(channels map[string]channel, parents map[string]map[string]struct{}) bool {
	var queue []string
	for key := range r.options.allPredecessorNodes {
		if len(parents[key]) > 1 {
			queue = append(queue, key)
		}
	}
	if len(queue) == 0 {
		return false
	}
	// A tool can deliver to an ordinary sibling outside the join's ancestry.
	// It needs its own retry slot, but no batch counters.
	for key, c := range channels {
		ch := c.(*pregelChannel)
		ch.selective = true
		ch.predecessors = len(parents[key])
		if call := r.chanSubscribeTo[key]; call != nil {
			info := call.action.nodeInfo
			if call.action.meta != nil && call.action.meta.component == ComponentOfToolsNode {
				ch.toolInfo = info
			}
			ch.passthrough = call.action.isPassthrough && call.preProcessor == nil && call.postProcessor == nil &&
				(info == nil || (info.inputKey == "" && info.outputKey == "")) && len(r.preNodeHandlerManager.h[key]) == 0
		}
	}
	for i := 0; i < len(queue); i++ {
		key := queue[i]
		if key == START {
			continue
		}
		ch := channels[key].(*pregelChannel)
		if ch.Order != nil {
			continue
		}
		ch.Order = &pregelOrder{Position: -1} // no value emitted yet
		if ch.predecessors > 1 {
			ch.waitAll = r.options.allPredecessorNodes[key]
			ch.Order.Pending = make(map[int]pregelBatch)
		}
		for parent := range parents[key] {
			queue = append(queue, parent)
		}
	}
	return true
}

// Position numbers belong to a node's outgoing edges, not to a graph run
// or a super step. A skip can traverse several edges before an earlier
// invocation finishes, so its delivery order alone cannot identify a batch.
func (cm *channelManager) position(from string) int {
	if from == START {
		return 0
	}
	if order := cm.channels[from].(*pregelChannel).Order; order != nil {
		return order.Position
	}
	return 0
}

func (cm *channelManager) reportPregelValues(ch *pregelChannel, values map[string]any) {
	order := ch.Order
	for from, value := range values {
		n := cm.position(from)
		if !ch.waitAll {
			ch.Values[from] = value
			order.Inputs = append(order.Inputs, n)
			continue
		}
		order.put(n, from, value)
	}
}

func (o *pregelOrder) put(n int, from string, value any) {
	batch := o.Pending[n]
	if batch.Values == nil {
		batch.Values = make(map[string]any)
	}
	batch.Values[from] = value
	o.Pending[n] = batch
}

func (cm *channelManager) advancePosition(name string) error {
	ch := cm.channels[name].(*pregelChannel)
	order := ch.Order
	if order == nil || len(order.Inputs) == 0 {
		return nil
	}
	n := order.Inputs[0]
	for _, other := range order.Inputs[1:] {
		if other != n {
			return fmt.Errorf("node %q received inputs from different batches in one step, include it in WithAllPredecessorNodes", name)
		}
	}
	// A second delivery for an already emitted position can start a new
	// iteration on a feedback edge. A split on a forward edge can shift
	// subsequent batches only if the inputs can themselves repeat.
	if n < order.NextBatch && order.Pending[n].Reserved == 0 && !cm.singleRunInputs(name) {
		for parent := range ch.Values {
			if !cm.feedbackEdges(name)[parent] && !cm.isFeedback(name, parent, n) {
				return fmt.Errorf("node %q would split one input across different batches, include it in WithAllPredecessorNodes", name)
			}
		}
	}
	if ch.Held {
		return nil
	}
	order.Bypassed = order.Pending[n].Skipped
	order.Unreported = ch.predecessors - len(ch.Values) - len(order.Bypassed)
	order.Position = order.outputPosition(n)
	order.Inputs = order.Inputs[:0]
	return nil
}

// When every upstream path can fire only once, distinct super steps at
// this ordinary node are distinct invocations. Give each its own output
// position, even though both paths started at START's position zero.
func (cm *channelManager) singleRunInputs(node string) bool {
	// Propagate a bound of one report from START. A join is limited by
	// any one of its inputs. An ordinary node needs the bound on every
	// path, and must have consumed those reports in a single invocation.
	// A cycle alone cannot establish a bound for one of its own edges.
	var queue []string
	for next, parents := range cm.controlPredecessors {
		if _, ok := parents[START]; ok {
			queue = append(queue, next)
		}
	}
	bounded := make(map[string]int)
	for i := 0; i < len(queue); i++ {
		key := queue[i]
		bounded[key]++
		ch := cm.channels[key].(*pregelChannel)
		if ch.Order == nil || key == node {
			continue
		}
		if ch.waitAll {
			if bounded[key] != 1 {
				continue
			}
		} else if bounded[key] != ch.predecessors ||
			(ch.predecessors > 1 && (ch.Order.NextOutput != 1 || ch.Order.Unreported != 0)) {
			continue
		}
		for _, next := range cm.successors[key] {
			if _, ok := cm.controlPredecessors[next][key]; ok {
				queue = append(queue, next)
			}
		}
	}
	return bounded[node] == len(cm.controlPredecessors[node])
}

func (cm *channelManager) feedbackEdges(node string) map[string]bool {
	ch := cm.channels[node].(*pregelChannel)
	if ch.feedback == nil {
		ch.feedback = make(map[string]bool)
		for parent := range cm.controlPredecessors[node] {
			if cm.isFeedback(node, parent, -1) {
				ch.feedback[parent] = true
			}
		}
	}
	return ch.feedback
}

func (cm *channelManager) isFeedback(node, parent string, position int) bool {
	// A feedback producer must be reached through this node. Merely
	// finding a cycle is insufficient: two forward paths may both lie
	// inside a larger loop and still be delivering the same iteration.
	seen := make(map[string]bool)
	queue := []string{parent}
	for i := 0; i < len(queue); i++ {
		key := queue[i]
		if key == START {
			return false
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if key == node {
			continue
		}
		var skipped map[string]bool
		if position >= 0 {
			// An unentered loop may have several entrances. Ignore only
			// edges explicitly bypassed for this batch. An empty join can
			// be part of the bypassed loop, but a pending value keeps it live.
			ch := cm.channels[key].(*pregelChannel)
			batch := ch.Order.Pending[position]
			if len(batch.Values) != 0 {
				return false
			}
			skipped = batch.Skipped
			if ch.Order.NextBatch > position {
				// In a loop with multiple entrances the previous activation
				// may already have consumed its branch reports.
				if ch.Order.Position != position || (!ch.waitAll && len(ch.Order.Bypassed) == 0) {
					return false
				}
				skipped = ch.Order.Bypassed
			}
		}
		for prev := range cm.controlPredecessors[key] {
			if !skipped[prev] {
				queue = append(queue, prev)
			}
		}
	}
	return seen[node] // an unrelated, disconnected producer is not a back edge
}

// An AnyPredecessor node executes immediately, once per super step. If
// input n arrives while a previous branch decision is unresolved, reserve
// an output position for that earlier value or skip. Distinct invocations
// from the same input position (e.g. a feedback edge) still get distinct
// output positions.
func (o *pregelOrder) outputPosition(n int) int {
	if o.Pending == nil { // single predecessor
		return n
	}
	batch := o.Pending[n]
	delete(o.Pending, n)
	if batch.Reserved != 0 {
		return batch.Reserved - 1
	}
	for o.NextBatch < n {
		earlier := o.Pending[o.NextBatch]
		o.NextOutput++
		earlier.Reserved = o.NextOutput
		o.Pending[o.NextBatch] = earlier
		o.NextBatch++
	}
	if o.NextBatch == n {
		o.NextBatch++
	}
	position := o.NextOutput
	o.NextOutput++
	return position
}

func (cm *channelManager) skipAt(parent, node string, n int) (int, bool) {
	ch := cm.channels[node].(*pregelChannel)
	if ch.Order == nil {
		return 0, false
	}
	if ch.predecessors < 2 {
		return n, ch.predecessors == 1
	}
	order := ch.Order
	batch := order.Pending[n]
	if n < order.NextBatch && batch.Reserved == 0 {
		// A late skip cannot cause another invocation, but it can rule
		// out a second value from this predecessor.
		if order.NextOutput == 1 && order.Unreported > 0 {
			order.Unreported--
		}
		return 0, false
	}
	required := ch.predecessors
	if !ch.waitAll {
		// A bypassed loop cannot produce a report on its own back edge.
		// Conversely, leaving the loop does not skip another iteration.
		feedback := cm.feedbackEdges(node)
		if feedback[parent] {
			return 0, false
		}
		required -= len(feedback)
	}
	if batch.Skipped[parent] {
		return 0, false
	}
	if batch.Skipped == nil {
		batch.Skipped = make(map[string]bool)
	}
	batch.Skipped[parent] = true
	order.Pending[n] = batch
	if len(batch.Values) != 0 {
		return 0, false
	}
	if len(batch.Skipped) < required {
		for prev := range cm.controlPredecessors[node] {
			if !batch.Skipped[prev] && !cm.isFeedback(node, prev, n) {
				return 0, false
			}
		}
		// Every remaining input belongs to the unentered loop. It cannot
		// report independently, so let this batch advance as fully skipped.
		for prev := range cm.controlPredecessors[node] {
			batch.Skipped[prev] = true
		}
	}
	if ch.waitAll {
		return n, true
	}
	return order.outputPosition(n), true
}

func (ch *pregelChannel) setMergeConfig(cfg FanInMergeConfig) {
	ch.mergeConfig.StreamMergeWithSourceEOF = cfg.StreamMergeWithSourceEOF
}

// END, cancellation or a stalled cycle can leave a join incomplete.
func (cm *channelManager) closePendingStreams() {
	for _, c := range cm.channels {
		ch := c.(*pregelChannel)
		closeStreamValues(ch.Values)
		if ch.Order != nil {
			for _, batch := range ch.Order.Pending {
				closeStreamValues(batch.Values)
			}
		}
	}
}

func closeStreamValues(values map[string]any) {
	for _, v := range values {
		if sr, ok := v.(streamReader); ok {
			sr.close()
		}
	}
}

func (cm *channelManager) closeUnsubmitted(tasks []*task) {
	if !cm.isStream || !cm.selective {
		return
	}
	for _, t := range tasks {
		if sr, ok := t.input.(streamReader); ok {
			sr.close()
		}
	}
}

func (ch *pregelChannel) reportValues(ins map[string]any) error {
	for k, v := range ins {
		ch.Values[k] = v
	}
	return nil
}

func (cm *channelManager) prepareNextStep(ctx context.Context, atLimit bool, after []string) {
	if cm.selective && cm.isStream {
		cm.atLimit = atLimit || ctx.Err() != nil
		cm.interruptAfter = len(after) > 0
	}
}

func (cm *channelManager) hasPendingInterrupt() bool {
	if cm.interruptAfter {
		return true
	}
	if cm.retried {
		return false // only the previous before-node breakpoint has been consumed
	}
	for _, key := range cm.interruptBefore {
		if ch, ok := cm.channels[key].(*pregelChannel); ok && ch.ready() {
			return true
		}
	}
	return false
}

// Merging converted streams starts readers. Keep ownership in the channels
// until all siblings have passed validation and will actually be scheduled.
func (cm *channelManager) readyPregelStreams(result map[string]any) (map[string]any, error) {
	end := cm.channels[END].(*pregelChannel).ready()
	hold := !end && cm.hasPendingInterrupt()
	if cm.atLimit && !end && !hold {
		return result, nil
	}
	merges := make(map[string]streamMerge)
	for key, c := range cm.channels {
		ch := c.(*pregelChannel)
		if !ch.ready() {
			continue
		}
		ch.Held = hold
		if err := cm.advancePosition(key); err != nil {
			return nil, err
		}
		values, opts, err := ch.resolveInputs(true, key, cm.edgeHandlerManager)
		if err != nil {
			return nil, err
		}
		merge, err := prepareStreamMerge(values[0].(streamReader), values, opts)
		if err != nil {
			return nil, fmt.Errorf("get value from ready channel[%s] fail: %w", key, err)
		}
		if hold {
			result[key] = nil // interrupt detection needs the key only
			continue
		}
		// Even when END wins, a malformed sibling must still fail validation.
		if !end || key == END {
			merges[key] = merge
		}
	}
	for key, merge := range merges {
		stream := merge.open()
		cm.channels[key].(*pregelChannel).Values = map[string]any{}
		value, err := cm.preNodeHandlerManager.handle(key, stream, true)
		if err != nil {
			stream.close()
			closeStreamValues(result)
			return nil, err
		}
		result[key] = value
	}
	return result, nil
}

// Leave a complete batch in Pending until it is actually needed. During
// checkpointing a canceled producer can then be retried without discarding
// values from the other producers in this batch.
func (ch *pregelChannel) ready() bool {
	if !ch.waitAll {
		return len(ch.Values) > 0
	}
	order := ch.Order
	for {
		batch := order.Pending[order.NextBatch]
		if len(batch.Values)+len(batch.Skipped) < ch.predecessors {
			return false
		}
		if len(batch.Values) != 0 {
			return true
		}
		delete(order.Pending, order.NextBatch)
		order.NextBatch++
	}
}

func (ch *pregelChannel) resolveInputs(isStream bool, name string, edgeHandler *edgeHandlerManager) (
	[]any, *mergeOptions, error) {
	if !ch.ready() {
		return nil, nil, nil
	}
	order := ch.Order
	inputs := ch.Values
	if ch.waitAll {
		inputs = order.Pending[order.NextBatch].Values
		if !ch.Held {
			ch.Values = inputs
			order.Bypassed = order.Pending[order.NextBatch].Skipped
			order.Position = order.NextBatch
			delete(order.Pending, order.NextBatch)
			order.NextBatch++
		}
	}
	values := make([]any, len(inputs))
	names := make([]string, len(inputs))
	if ch.passthrough && !ch.Held {
		ch.Forwarded = ""
	}
	i := 0
	for k, v := range inputs {
		// An empty stream checkpointed as nil has reported for this
		// batch, but has no value to merge on a non-streaming resume.
		if ch.selective && !isStream && v == nil {
			continue
		}
		resolvedV, err := edgeHandler.handle(k, name, v, isStream)
		if err != nil {
			return nil, nil, err
		}
		values[i] = resolvedV
		names[i] = k
		if ch.Held {
			inputs[k] = resolvedV
		} else if ch.passthrough && len(inputs) == 1 && len(edgeHandler.h[k][name]) == 0 {
			ch.Forwarded = k
		}
		i++
	}

	if i == 0 {
		return []any{ch.zeroValue()}, nil, nil
	}
	values, names = values[:i], names[:i]
	if len(values) == 1 {
		return values, nil, nil
	}
	return values, &mergeOptions{
		streamMergeWithSourceEOF: ch.mergeConfig.StreamMergeWithSourceEOF,
		names:                    names,
	}, nil
}

func (ch *pregelChannel) get(isStream bool, name string, edgeHandler *edgeHandlerManager) (
	any, bool, error) {
	values, mergeOpts, err := ch.resolveInputs(isStream, name, edgeHandler)
	if err != nil || len(values) == 0 {
		return nil, false, err
	}
	if len(values) == 1 {
		ch.Values = map[string]any{}
		return values[0], true, nil
	}
	v, err := mergeValues(values, mergeOpts)
	if err != nil {
		return nil, false, err
	}
	ch.Values = map[string]any{}
	return v, true, nil
}

func (ch *pregelChannel) reportSkip(_ []string) bool {
	return false
}

func (ch *pregelChannel) reportDependencies(_ []string) {
	return
}
