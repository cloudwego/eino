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

package compose

import (
	"fmt"
	"reflect"

	"github.com/cloudwego/eino/internal"
)

// RegisterValuesMergeFunc registers a function to merge outputs from multiple nodes when fan-in.
// It's used to define how to merge for a specific type.
// For maps that already have a default merge function, you don't need to register a new one unless you want to customize the merge logic.
func RegisterValuesMergeFunc[T any](fn func([]T) (T, error)) {
	internal.RegisterValuesMergeFunc(fn)
}

type mergeOptions struct {
	streamMergeWithSourceEOF bool
	names                    []string
}

// the caller should ensure len(vs) > 1
func mergeValues(vs []any, opts *mergeOptions) (any, error) {
	v0 := reflect.ValueOf(vs[0])
	t0 := v0.Type()

	if fn := internal.GetMergeFunc(t0); fn != nil {
		return fn(vs)
	}

	// merge StreamReaders
	if s, ok := vs[0].(streamReader); ok {
		merge, err := prepareStreamMerge(s, vs, opts)
		if err != nil {
			return nil, err
		}
		return merge.open(), nil
	}

	return nil, fmt.Errorf("(mergeValues) unsupported type: %v", t0)
}

type streamMerge struct {
	first streamReader
	rest  []streamReader
	opts  *mergeOptions
}

func prepareStreamMerge(s streamReader, vs []any, opts *mergeOptions) (streamMerge, error) {
	if len(vs) == 1 {
		return streamMerge{first: s}, nil
	}
	t := s.getChunkType()
	if internal.GetMergeFunc(t) == nil {
		return streamMerge{}, fmt.Errorf("(mergeValues | stream type)"+
			" unsupported chunk type: %v", t)
	}

	ss := make([]streamReader, len(vs)-1)
	for i := 0; i < len(ss); i++ {
		sri, ok_ := vs[i+1].(streamReader)
		if !ok_ {
			return streamMerge{}, fmt.Errorf("(mergeStream) unexpected type. "+
				"expect: %v, got: %v", reflect.TypeOf(s), reflect.TypeOf(vs[i]))
		}

		if st := sri.getChunkType(); st != t {
			return streamMerge{}, fmt.Errorf("(mergeStream) chunk type mismatch. "+
				"expect: %v, got: %v", t, st)
		}

		ss[i] = sri
	}

	return streamMerge{first: s, rest: ss, opts: opts}, nil
}

func (m streamMerge) open() streamReader {
	if len(m.rest) == 0 {
		return m.first
	}
	if m.opts != nil && m.opts.streamMergeWithSourceEOF {
		return m.first.mergeWithNames(m.rest, m.opts.names)
	}
	return m.first.merge(m.rest)
}
