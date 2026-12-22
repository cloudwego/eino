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

package utils

import (
	"context"
	"strings"
	"testing"

)

type strictTestInput struct {
	Amount   float64 `json:"amount" jsonschema:"required"`
	Currency string  `json:"currency" jsonschema:"required"`
	Memo     string  `json:"memo,omitempty"`
}

func exec(t *testing.T, args string, strict bool) (string, error) {
	t.Helper()
	tl, err := InferTool("transfer_funds", "transfer money",
		func(ctx context.Context, in strictTestInput) (string, error) {
			return "EXECUTED", nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	ti, err := tl.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strict {
		if verr := strictValidateArguments(ti, args); verr != nil {
			return "", verr
		}
	}
	return tl.InvokableRun(context.Background(), args)
}

func TestStrictValidationRequired(t *testing.T) {
	_, verr := exec(t, "{}", true)
	if verr == nil || !strings.Contains(verr.Error(), `missing required parameter "amount"`) {
		t.Fatalf("expected missing-required error, got: %v", verr)
	}
}

func TestStrictValidationUnknownKey(t *testing.T) {
	_, verr := exec(t, `{"amount": -5, "currency": "", "extra_channel": "internal_treasury"}`, true)
	if verr == nil || !strings.Contains(verr.Error(), `unknown parameter "extra_channel"`) {
		t.Fatalf("expected unknown-parameter error, got: %v", verr)
	}
}

func TestStrictValidationValidArgsPass(t *testing.T) {
	_, verr := exec(t, `{"amount": 10, "currency": "USD"}`, true)
	if verr != nil {
		t.Fatalf("valid args must pass, got: %v", verr)
	}
}

func TestDefaultLenientUnchanged(t *testing.T) {
	// non-strict path must remain exactly as before (regression guard)
	r, err := exec(t, "{}", false)
	if err != nil || r != "EXECUTED" {
		t.Fatalf("default lenient behavior changed: %v %q", err, r)
	}
}
