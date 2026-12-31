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
	"fmt"

	"github.com/cloudwego/eino/internal"
)

func pregelChannelBuilder(_ []string, _ []string, _ func() any, _ func() streamReader) channel {
	return &pregelChannel{Values: make(map[string]any)}
}

type pregelChannel struct {
	Values map[string]any

	mergeConfig FanInMergeConfig

	// Only the sources of the current ready input can contribute checkpoint
	// values. Branches may leave other declared predecessors inactive.
	mergedFrom []string
	layout     map[int]internal.StreamLayout
	toolInfo   *nodeInfo // input shape of a verified retry, only during checkpoint conversion
}

func (ch *pregelChannel) setMergeConfig(cfg FanInMergeConfig) {
	ch.mergeConfig.StreamMergeWithSourceEOF = cfg.StreamMergeWithSourceEOF
}

func (ch *pregelChannel) load(c channel) error {
	dc, ok := c.(*pregelChannel)
	if !ok {
		return fmt.Errorf("load pregel channel fail, got %T, want *pregelChannel", c)
	}
	ch.Values = dc.Values
	return nil
}

func (ch *pregelChannel) convertValues(fn func(map[string]any) error) error {
	return fn(ch.Values)
}

func (ch *pregelChannel) reportValues(ins map[string]any) error {
	for k, v := range ins {
		ch.Values[k] = v
	}
	return nil
}

func (ch *pregelChannel) get(isStream bool, name string, edgeHandler *edgeHandlerManager) (
	any, bool, error) {
	if len(ch.Values) == 0 {
		return nil, false, nil
	}
	defer func() { ch.Values = map[string]any{} }()
	values := make([]any, len(ch.Values))
	names := make([]string, len(ch.Values))
	i := 0
	for k, v := range ch.Values {
		resolvedV, err := edgeHandler.handle(k, name, v, isStream)
		if err != nil {
			return nil, false, err
		}
		values[i] = resolvedV
		names[i] = k
		i++
	}

	ch.mergedFrom = nil
	ch.layout = nil
	if len(values) == 1 {
		return values[0], true, nil
	}

	// merge
	mergeOpts := &mergeOptions{
		streamMergeWithSourceEOF: ch.mergeConfig.StreamMergeWithSourceEOF,
		names:                    names,
	}
	v, err := mergeValues(values, mergeOpts)
	if err != nil {
		return nil, false, err
	}
	if isStream {
		ch.mergedFrom = names
		if !mergeOpts.streamMergeWithSourceEOF {
			// Most inputs occupy one slot. Only arrays and flattened
			// readers need a translation back to the original source.
			for i, value := range values {
				sr, ok := value.(streamReaderPacker[map[string]any])
				if !ok {
					break
				}
				if shape := internal.InspectStream(sr.sr); shape.Slots != 1 {
					if ch.layout == nil {
						ch.layout = make(map[int]internal.StreamLayout)
					}
					ch.layout[i] = shape
				}
			}
		}
	}
	return v, true, nil
}

func (ch *pregelChannel) reportSkip(_ []string) bool {
	return false
}
func (ch *pregelChannel) reportDependencies(_ []string) {
	return
}
