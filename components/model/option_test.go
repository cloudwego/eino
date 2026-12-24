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

package model

import (
	"testing"

	"github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"

	"github.com/cloudwego/eino/internal/generic"
	"github.com/cloudwego/eino/schema"
)

func TestOptions(t *testing.T) {
	convey.Convey("test options", t, func() {
		var (
			modelName                  = "model"
			temperature        float32 = 0.9
			maxToken                   = 5000
			topP               float32 = 0.8
			defaultModel               = "default_model"
			defaultTemperature float32 = 1.0
			defaultMaxTokens           = 1000
			defaultTopP        float32 = 0.5
			tools                      = []*schema.ToolInfo{{Name: "asd"}, {Name: "qwe"}}
			toolChoice                 = schema.ToolChoiceForced
			allowedToolNames           = []string{"web_search"}
		)

		opts := GetCommonOptions(
			&Options{
				Model:       &defaultModel,
				Temperature: &defaultTemperature,
				MaxTokens:   &defaultMaxTokens,
				TopP:        &defaultTopP,
			},
			WithModel(modelName),
			WithTemperature(temperature),
			WithMaxTokens(maxToken),
			WithTopP(topP),
			WithStop([]string{"hello", "bye"}),
			WithTools(tools),
			WithToolChoice(toolChoice, allowedToolNames...),
		)

		convey.So(opts, convey.ShouldResemble, &Options{
			Model:            &modelName,
			Temperature:      &temperature,
			MaxTokens:        &maxToken,
			TopP:             &topP,
			Stop:             []string{"hello", "bye"},
			Tools:            tools,
			ToolChoice:       &toolChoice,
			AllowedToolNames: allowedToolNames,
		})
	})

	convey.Convey("test nil tools option", t, func() {
		opts := GetCommonOptions(
			&Options{
				Tools: []*schema.ToolInfo{
					{Name: "asd"},
					{Name: "qwe"},
				},
			},
			WithTools(nil),
		)

		convey.So(opts.Tools, convey.ShouldNotBeNil)
		convey.So(len(opts.Tools), convey.ShouldEqual, 0)
	})

	convey.Convey("test agentic tool choice option", t, func() {
		var (
			toolChoice   = schema.ToolChoiceForced
			allowedTools = []*schema.AllowedTool{
				{FunctionName: "agentic_tool"},
			}
		)
		opts := GetCommonOptions(
			nil,
			WithAgenticToolChoice(&schema.AgenticToolChoice{
				Type: toolChoice,
				Forced: &schema.AgenticForcedToolChoice{
					Tools: allowedTools,
				},
			}),
		)

		convey.So(opts.AgenticToolChoice, convey.ShouldNotBeNil)
		convey.So(opts.AgenticToolChoice.Type, convey.ShouldEqual, toolChoice)
		convey.So(opts.AgenticToolChoice.Forced, convey.ShouldNotBeNil)
		convey.So(opts.AgenticToolChoice.Forced.Tools, convey.ShouldResemble, allowedTools)
	})
}

func TestCommonOptionsCanBeReused(t *testing.T) {
	tool := &schema.ToolInfo{Name: "lookup"}
	deferredTool := &schema.ToolInfo{Name: "search"}
	stops := []string{"stop"}
	tools := []*schema.ToolInfo{tool}
	deferred := []*schema.ToolInfo{deferredTool}
	allowed := []string{"lookup"}
	opts := []Option{
		WithModel("model"),
		WithTemperature(0.5),
		WithMaxTokens(100),
		WithTopP(0.75),
		WithStop(stops),
		WithTools(tools),
		WithDeferredTools(deferred),
		WithToolChoice(schema.ToolChoiceForced, allowed...),
	}
	want := &Options{
		Model:            generic.PtrOf("model"),
		Temperature:      generic.PtrOf(float32(0.5)),
		MaxTokens:        generic.PtrOf(100),
		TopP:             generic.PtrOf(float32(0.75)),
		Stop:             []string{"stop"},
		Tools:            []*schema.ToolInfo{tool},
		DeferredTools:    []*schema.ToolInfo{deferredTool},
		ToolChoice:       generic.PtrOf(schema.ToolChoiceForced),
		AllowedToolNames: []string{"lookup"},
	}

	stops[0] = "changed input"
	tools[0] = nil
	deferred[0] = nil
	allowed[0] = "changed input"
	first := GetCommonOptions(nil, opts...)
	assert.Equal(t, want, first)

	*first.Model = "changed result"
	*first.Temperature = 0
	*first.MaxTokens = 0
	*first.TopP = 0
	*first.ToolChoice = ""
	first.Stop[0] = "changed result"
	first.Tools[0] = nil
	first.DeferredTools[0] = nil
	first.AllowedToolNames[0] = "changed result"
	assert.Equal(t, want, GetCommonOptions(nil, opts...))

	empty := GetCommonOptions(nil, WithStop(nil), WithDeferredTools(nil), WithToolChoice(schema.ToolChoiceForced))
	assert.Nil(t, empty.Stop)
	assert.Equal(t, []*schema.ToolInfo{}, empty.DeferredTools)
	assert.Nil(t, empty.AllowedToolNames)
}

type implOption struct {
	userID int64
	name   string
}

func WithUserID(uid int64) Option {
	return WrapImplSpecificOptFn[implOption](func(i *implOption) {
		i.userID = uid
	})
}

func WithName(n string) Option {
	return WrapImplSpecificOptFn[implOption](func(i *implOption) {
		i.name = n
	})
}

func TestImplSpecificOption(t *testing.T) {
	convey.Convey("impl_specific_option", t, func() {
		opt := GetImplSpecificOptions(&implOption{}, WithUserID(101), WithName("Wang"))

		convey.So(opt, convey.ShouldEqual, &implOption{
			userID: 101,
			name:   "Wang",
		})
	})
}
