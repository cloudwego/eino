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

package compose

import (
	"context"
	"fmt"
	"io"
	"runtime/debug"

	"github.com/cloudwego/eino/internal"
	"github.com/cloudwego/eino/internal/safe"
	"github.com/cloudwego/eino/schema"
)

type pregelRetry struct {
	Position int
	Tool     string
}

type pregelDelivery struct {
	ch   *pregelChannel
	from string
}

type pregelCancellation struct {
	from string
	tool *toolStreamCheckpointError
}

func (ch *pregelChannel) load(c channel) error {
	dc, ok := c.(*pregelChannel)
	if !ok {
		return fmt.Errorf("load pregel channel fail, got %T, want *pregelChannel", c)
	}
	ch.Values = dc.Values
	ch.Held = dc.Held
	ch.Retry = dc.Retry
	ch.Forwarded = dc.Forwarded
	if ch.Order != nil && dc.Order != nil {
		ch.Order = dc.Order
	}
	return nil
}

func (ch *pregelChannel) convertValues(fn func(map[string]any) error) error {
	if ch.Order != nil {
		for _, batch := range ch.Order.Pending {
			if err := fn(batch.Values); err != nil {
				return err
			}
		}
	}
	return fn(ch.Values)
}

// A producer can have several deliveries in flight, including different
// batches at the same join. Retain the exact destination of every value.
type pregelInput struct {
	ch       *pregelChannel // nil for a ready task input
	from     string
	position int
	values   map[string]any
	castTo   string
}

func (ch *pregelChannel) pendingInputs(inputs []pregelInput, target string, edges *edgeHandlerManager) []pregelInput {
	appendValues := func(position int, values map[string]any) {
		for from := range values {
			input := pregelInput{ch: ch, from: from, position: position, values: values}
			// A runtime type check turns a stream of interfaces into a
			// stream of the receiving node's type. Only the ready batch
			// has already passed through resolveInputs at a breakpoint.
			if _, ok := values[from].(streamReader); ok && edges != nil && len(edges.h[from][target]) > 0 {
				input.castTo = target
				if !ch.Held || (ch.waitAll && position != ch.Order.NextBatch) {
					for _, edge := range edges.h[from][target] {
						values[from] = edge.transform(values[from].(streamReader))
					}
				}
			}
			inputs = append(inputs, input)
		}
	}
	position := 0
	if order := ch.Order; order != nil {
		for n, batch := range order.Pending {
			appendValues(n, batch.Values)
		}
		if len(order.Inputs) != 0 {
			position = order.Inputs[0]
		}
	}
	appendValues(position, ch.Values)
	return inputs
}

func (p pregelInput) save(value streamReader, s *streamConverter, handle streamErrorHandler) error {
	part := map[string]any{p.from: value}
	pairs := s.outputPairs
	if p.ch == nil {
		pairs = s.inputPairs
	} else if p.castTo != "" {
		// Keep the producer key for retries, but concatenate its typed
		// chunks with the receiver's converter.
		pairs = map[string]streamConvertPair{p.from: s.inputPairs[p.castTo]}
	}
	if err := convert(part, pairs, true, handle); err != nil {
		closeStreamValues(part)
		return err
	}
	if v, ok := part[p.from]; ok {
		if isTypedNil(v) {
			v = nil
		}
		p.values[p.from] = v
		return nil
	}
	// A canceled tool stream is dropped during conversion.
	if p.ch == nil {
		return nil
	}
	if p.ch.Retry == nil {
		p.ch.Retry = make(map[string]pregelRetry)
	}
	if _, exists := p.ch.Retry[p.from]; exists {
		return fmt.Errorf("cannot rerun multiple pending batches from node %q", p.from)
	}
	p.ch.Retry[p.from] = pregelRetry{Position: p.position}
	return nil
}

type pregelSource interface {
	streamReader
	joinCheckpointReader(done <-chan struct{}) streamReader
}

func (p streamReaderPacker[T]) joinCheckpointReader(done <-chan struct{}) (result streamReader) {
	var chunks []T
	var err error
	defer func() {
		if v := recover(); v != nil {
			err = safe.NewPanicErr(v, debug.Stack())
		}
		if err == nil || err == io.EOF {
			result = packStreamReader(schema.StreamReaderFromArray(chunks))
			return
		}
		// Replay the error without a conversion, which would assert the
		// dynamic type of a possibly nil interface chunk.
		sr, writer := schema.Pipe[T](len(chunks) + 1)
		for _, chunk := range chunks {
			writer.Send(chunk, nil)
		}
		var zero T
		writer.Send(zero, err)
		writer.Close()
		result = packStreamReader(sr)
	}()
	defer p.sr.Close()
	for {
		var v any
		v, err = internal.ReadStream(p.sr, done)
		if err == nil {
			chunk, _ := v.(T) // a nil interface represents the zero value
			chunks = append(chunks, chunk)
			continue
		}
		if _, ok := schema.GetSourceName(err); !ok {
			return nil
		}
	}
}

// A writer can alternate sends across nodes and batches. Start every read
// before waiting for any of them, but keep conversion and updates serial.
func (s *streamConverter) convertPregelStreams(ctx context.Context, inputs []pregelInput, handle streamErrorHandler) error {
	for _, p := range inputs {
		if _, ok := p.values[p.from].(pregelSource); !ok {
			return fmt.Errorf("checkpoint value from node %q is not a stream", p.from)
		}
	}
	type result struct {
		input pregelInput
		value streamReader
	}
	collect, cancel := context.WithCancel(ctx)
	results := make(chan result, len(inputs))
	remaining := 0
	// A registered converter may panic. Stop and collect every reader
	// before unwinding, just as we do on a normal conversion error.
	defer func() {
		cancel()
		for ; remaining > 0; remaining-- {
			(<-results).value.close()
		}
	}()
	for _, p := range inputs {
		src := p.values[p.from].(pregelSource)
		delete(p.values, p.from)
		remaining++
		go func(input pregelInput) { results <- result{input, src.joinCheckpointReader(collect.Done())} }(p)
	}
	for remaining > 0 {
		r := <-results
		remaining--
		if err := ctx.Err(); err != nil {
			r.value.close()
			return err
		}
		if err := r.input.save(r.value, s, handle); err != nil {
			return err
		}
	}
	return nil
}

func (e *toolStreamCheckpointError) belongsToGraph(graph Address) bool {
	if e.signal == nil || e.input == nil {
		return false
	}
	addr := e.signal.Address
	return len(addr) == len(graph)+1 && addr[:len(graph)].Equals(graph) &&
		addr[len(graph)] == (AddressSegment{Type: AddressSegmentNode, ID: e.nodeKey})
}

// A tool error can surface after one or more passthroughs. Only transparent,
// single-source deliveries can be refilled without rerunning a completed node.
func (cp *checkpoint) bindToolRetries(graph Address, canceled []pregelCancellation) error {
	// Multiple copies of one stream share an interrupt signal. Two separate
	// invocations cannot both use the tool's single retry input.
	origins := make(map[string]*toolStreamCheckpointError)
	for _, delivery := range canceled {
		// A nested graph can reuse a node name. Retrying its parent
		// would also repeat the work that led to that tool call.
		tool := delivery.tool
		ch, ok := cp.Channels[tool.nodeKey].(*pregelChannel)
		if !ok || ch.toolInfo == nil || !tool.belongsToGraph(graph) {
			return fmt.Errorf("cannot retry canceled tool %q: not a direct tool of this graph", tool.nodeKey)
		}
		for _, key := range []string{delivery.tool.nodeKey, delivery.from} {
			if prev := origins[key]; prev != nil && prev.signal != delivery.tool.signal {
				return fmt.Errorf("cannot retry multiple canceled invocations through node %q", key)
			}
			origins[key] = delivery.tool
		}
	}
	for _, c := range cp.Channels {
		ch, ok := c.(*pregelChannel)
		if !ok {
			continue
		}
		for from, retry := range ch.Retry {
			origin := origins[from]
			if origin == nil {
				continue
			}
			tool := origin.nodeKey
			key := from
			for hops := 0; key != tool; hops++ {
				p, ok := cp.Channels[key].(*pregelChannel)
				// A single incoming edge cannot change its source when a later
				// batch passes through before the checkpoint is taken.
				if !ok || p.Forwarded == "" || hops >= len(cp.Channels) ||
					(p.predecessors != 1 && (p.Order == nil || p.Order.Position != retry.Position)) {
					return fmt.Errorf("cannot restore canceled tool %q through node %q without repeating completed work", tool, key)
				}
				key = p.Forwarded
			}
			retry.Tool = tool
			ch.Retry[from] = retry
		}
	}
	return nil
}

// Leave the next invocation of a canceled tool in its channel. The ordinary
// task manager runs the retry first, using the original input in cp.Inputs.
func (cm *channelManager) restorePregel(inputs map[string]any) error {
	held := false
	for _, c := range cm.channels {
		ch := c.(*pregelChannel)
		held = held || ch.Held
		for from, retry := range ch.Retry {
			if retry.Tool != "" {
				if cm.retries == nil {
					cm.retries = make(map[string][]pregelDelivery)
				}
				cm.retries[retry.Tool] = append(cm.retries[retry.Tool], pregelDelivery{ch, from})
			}
		}
	}
	if len(cm.retries) > 0 {
		cm.retried = held
		return nil
	}
	return cm.releaseHeld(inputs)
}

func (cm *channelManager) releaseHeld(inputs map[string]any) error {
	for key, ch := range cm.channels {
		p := ch.(*pregelChannel)
		if p.Held {
			p.Held = false
			if err := cm.readReadyChannel(key, inputs); err != nil {
				if cm.isStream {
					closeStreamValues(inputs)
				}
				return err
			}
		}
	}
	return nil
}

// Replace only the canceled deliveries. Other tasks that resumed alongside
// this tool must still report their own outputs and branch decisions.
func (cm *channelManager) deliverRetry(t *task) bool {
	receivers := cm.retries[t.nodeKey]
	if len(receivers) == 0 {
		return false
	}
	values := copyItem(t.output, len(receivers))
	for i, target := range receivers {
		ch, from := target.ch, target.from
		if ch.waitAll {
			ch.Order.put(ch.Retry[from].Position, from, values[i])
		} else {
			if ch.Values == nil {
				ch.Values = make(map[string]any)
			}
			ch.Values[from] = values[i]
		}
		delete(ch.Retry, from)
	}
	delete(cm.retries, t.nodeKey)
	return true
}

func (cm *channelManager) beforeNextStep(tasks []*task) []string {
	if cm.retried {
		cm.retried = false
		return nil // these tasks already hit their breakpoint before the retry
	}
	return getHitKey(tasks, cm.interruptBefore)
}
