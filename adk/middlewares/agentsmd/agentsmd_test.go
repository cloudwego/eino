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

package agentsmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/schema"
)

// --- test helpers ---

type memBackend struct {
	files map[string]string
}

func newMemBackend() *memBackend {
	return &memBackend{files: make(map[string]string)}
}

func (b *memBackend) set(path string, content string) {
	b.files[path] = content
}

func (b *memBackend) Read(_ context.Context, req *ReadRequest) (*filesystem.FileContent, error) {
	content, ok := b.files[req.FilePath]
	if !ok {
		return nil, fmt.Errorf("file not found: %s: %w", req.FilePath, os.ErrNotExist)
	}
	return &filesystem.FileContent{Content: content}, nil
}

// errBackend always returns a non-ErrNotExist error on Read, simulating I/O failures.
type errBackend struct{}

func (b *errBackend) Read(_ context.Context, req *ReadRequest) (*filesystem.FileContent, error) {
	return nil, fmt.Errorf("permission denied: %s", req.FilePath)
}

// partialErrBackend returns content for known files and I/O error for others.
type partialErrBackend struct {
	files map[string]string
}

func (b *partialErrBackend) Read(_ context.Context, req *ReadRequest) (*filesystem.FileContent, error) {
	content, ok := b.files[req.FilePath]
	if !ok {
		return nil, fmt.Errorf("I/O error reading %s", req.FilePath)
	}
	return &filesystem.FileContent{Content: content}, nil
}

// --- tests ---

func TestNew_Validation(t *testing.T) {
	ctx := context.Background()
	b := newMemBackend()

	_, err := New(ctx, nil)
	if err == nil {
		t.Fatal("expected error for nil config")
	}

	_, err = New(ctx, &Config{})
	if err == nil {
		t.Fatal("expected error for empty config")
	}

	_, err = New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/test.md"}, AllAgentsMDMaxBytes: -1})
	if err == nil {
		t.Fatal("expected error for negative max bytes")
	}

	_, err = New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/test.md"}, PerAgentsMDMaxBytes: -1})
	if err == nil {
		t.Fatal("expected error for negative per-file max bytes")
	}

	_, err = New(ctx, &Config{AgentsMDFiles: []string{"/test.md"}})
	if err == nil {
		t.Fatal("expected error for nil backend")
	}
}

func TestMiddleware_BasicInjection(t *testing.T) {
	b := newMemBackend()
	b.set("/agent.md", "You are a helpful assistant.")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	userMsg := &schema.Message{Role: schema.User, Content: "hello"}
	state := &adk.ChatModelAgentState{Messages: []*schema.Message{userMsg}}

	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(state.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(state.Messages))
	}
	if state.Messages[0].Role != schema.User {
		t.Fatalf("expected first message role User, got %s", state.Messages[0].Role)
	}
	if !strings.Contains(state.Messages[0].Content, "You are a helpful assistant.") {
		t.Fatalf("expected agent.md content in first message, got %q", state.Messages[0].Content)
	}
	if !strings.Contains(state.Messages[0].Content, "<system-reminder>") {
		t.Fatalf("expected system-reminder tag, got %q", state.Messages[0].Content)
	}
	if count := strings.Count(state.Messages[0].Content, "<system-reminder>"); count != 1 {
		t.Fatalf("expected exactly one opening system-reminder tag, got %d in %q", count, state.Messages[0].Content)
	}
	if count := strings.Count(state.Messages[0].Content, "</system-reminder>"); count != 1 {
		t.Fatalf("expected exactly one closing system-reminder tag, got %d in %q", count, state.Messages[0].Content)
	}
	if state.Messages[1].Content != "hello" {
		t.Fatalf("expected original message preserved, got %q", state.Messages[1].Content)
	}
}

func TestMiddleware_MultipleFiles(t *testing.T) {
	b := newMemBackend()
	b.set("/a.md", "instruction A")
	b.set("/b.md", "instruction B")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/a.md", "/b.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	content := state.Messages[0].Content
	idxA := strings.Index(content, "instruction A")
	idxB := strings.Index(content, "instruction B")
	if idxA < 0 || idxB < 0 {
		t.Fatalf("both files should be included, content: %q", content)
	}
	if idxA >= idxB {
		t.Fatal("file A should appear before file B")
	}
}

func TestMiddleware_ImportResolution(t *testing.T) {
	b := newMemBackend()
	b.set("/project/agent.md", "main instructions\n@sub/rules.md\nend")
	b.set("/project/sub/rules.md", "imported rule")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/project/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	content := state.Messages[0].Content
	// Original text should be preserved with @path intact.
	if !strings.Contains(content, "main instructions") {
		t.Fatalf("should contain original text, got %q", content)
	}
	if !strings.Contains(content, "@sub/rules.md") {
		t.Fatalf("@import reference should be preserved in original text, got %q", content)
	}
	if !strings.Contains(content, "end") {
		t.Fatalf("should contain original trailing text, got %q", content)
	}
	// Imported file should appear as a separate section.
	if !strings.Contains(content, "Contents of /project/sub/rules.md") {
		t.Fatalf("imported file should have its own section, got %q", content)
	}
	if !strings.Contains(content, "imported rule") {
		t.Fatalf("imported file content should be present, got %q", content)
	}
}

func TestMiddleware_RecursiveImport(t *testing.T) {
	b := newMemBackend()
	b.set("/a.md", "top\n@/b.md")
	b.set("/b.md", "middle\n@/c.md")
	b.set("/c.md", "leaf content")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/a.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	content := state.Messages[0].Content
	// All three files should appear as separate sections.
	for _, section := range []string{"Contents of /a.md", "Contents of /b.md", "Contents of /c.md"} {
		if !strings.Contains(content, section) {
			t.Fatalf("expected section %q in content, got %q", section, content)
		}
	}
	for _, text := range []string{"top", "middle", "leaf content"} {
		if !strings.Contains(content, text) {
			t.Fatalf("expected %q in content, got %q", text, content)
		}
	}
	// Sections should appear in order: a, b, c.
	idxA := strings.Index(content, "Contents of /a.md")
	idxB := strings.Index(content, "Contents of /b.md")
	idxC := strings.Index(content, "Contents of /c.md")
	if !(idxA < idxB && idxB < idxC) {
		t.Fatalf("sections should appear in order a < b < c, got a=%d b=%d c=%d", idxA, idxB, idxC)
	}
}

func TestMiddleware_MaxImportDepth(t *testing.T) {
	b := newMemBackend()
	for i := 0; i < 7; i++ {
		var content string
		if i < 6 {
			content = fmt.Sprintf("level %d\n@/level%d.md", i, i+1)
		} else {
			content = fmt.Sprintf("level %d", i)
		}
		b.set(fmt.Sprintf("/level%d.md", i), content)
	}

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/level0.md"}})
	if err != nil {
		t.Fatal(err)
	}

	// Import failure at depth > 5 is logged, not returned as error.
	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatalf("expected no error (depth exceeded is logged), got %v", err)
	}
	// Levels 0-5 should be present as sections; level 6 fails silently.
	content := state.Messages[0].Content
	for i := 0; i <= 5; i++ {
		want := fmt.Sprintf("Contents of /level%d.md", i)
		if !strings.Contains(content, want) {
			t.Fatalf("expected %q in content, got %q", want, content)
		}
	}
	if strings.Contains(content, "Contents of /level6.md") {
		t.Fatalf("level6 should not be present (depth exceeded), got %q", content)
	}
}

func TestMiddleware_CircularImport(t *testing.T) {
	b := newMemBackend()
	b.set("/a.md", "@/b.md")
	b.set("/b.md", "@/a.md")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/a.md"}})
	if err != nil {
		t.Fatal(err)
	}

	// Circular import failure is logged, not returned as error.
	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatalf("expected no error (circular import is logged), got %v", err)
	}
	// /a.md and /b.md should both be present; the circular ref from b->a is skipped.
	content := state.Messages[0].Content
	if !strings.Contains(content, "Contents of /a.md") {
		t.Fatalf("expected /a.md section, got %q", content)
	}
	if !strings.Contains(content, "Contents of /b.md") {
		t.Fatalf("expected /b.md section, got %q", content)
	}
}

func TestMiddleware_MaxBytesLimit(t *testing.T) {
	b := newMemBackend()
	b.set("/a.md", strings.Repeat("A", 560)) // fills the budget exactly
	b.set("/b.md", "BBBB")

	ctx := context.Background()
	mw, err := New(ctx, &Config{
		Backend:             b,
		AgentsMDFiles:       []string{"/a.md", "/b.md"},
		AllAgentsMDMaxBytes: 560, // file a fills it, so file b is excluded
	})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	content := state.Messages[0].Content
	if !strings.Contains(content, strings.Repeat("A", 560)) {
		t.Fatal("first file should be included")
	}
	if strings.Contains(content, "BBBB") {
		t.Fatal("second file should be excluded due to max bytes")
	}
}

func TestMiddleware_InjectedInState(t *testing.T) {
	b := newMemBackend()
	b.set("/agent.md", "agent instructions")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	originalMsgs := []*schema.Message{{Role: schema.User, Content: "hello"}}
	state := &adk.ChatModelAgentState{Messages: originalMsgs}
	_, newState, err := mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The original slice should not be modified (new slice is returned).
	if len(originalMsgs) != 1 {
		t.Fatalf("original messages slice should not be modified, got %d messages", len(originalMsgs))
	}
	if originalMsgs[0].Content != "hello" {
		t.Fatalf("original message should be unchanged, got %q", originalMsgs[0].Content)
	}
	// The returned state should have the injected message.
	if len(newState.Messages) != 2 {
		t.Fatalf("new state should have 2 messages (injected + original), got %d", len(newState.Messages))
	}
	if !strings.Contains(newState.Messages[0].Content, "agent instructions") {
		t.Fatalf("expected agentmd content in first message, got %q", newState.Messages[0].Content)
	}
	if newState.Messages[1].Content != "hello" {
		t.Fatalf("expected original user message preserved, got %q", newState.Messages[1].Content)
	}
}

func TestMiddleware_AbsoluteImportPath(t *testing.T) {
	b := newMemBackend()
	b.set("/project/main.md", "start\n@/shared/imported.md\nend")
	b.set("/shared/imported.md", "absolute import content")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/project/main.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	content := state.Messages[0].Content
	// @path preserved in original text.
	if !strings.Contains(content, "@/shared/imported.md") {
		t.Fatalf("@import reference should be preserved, got %q", content)
	}
	// Imported content in separate section.
	if !strings.Contains(content, "Contents of /shared/imported.md") {
		t.Fatalf("expected separate section for imported file, got %q", content)
	}
	if !strings.Contains(content, "absolute import content") {
		t.Fatalf("expected absolute import content, got %q", content)
	}
}

func TestMiddleware_ImportAsSeparateSection(t *testing.T) {
	b := newMemBackend()
	b.set("/project/agent.md", "Please read @sub/rules.md and also @sub/style.md for guidance.")
	b.set("/project/sub/rules.md", "RULE_CONTENT")
	b.set("/project/sub/style.md", "STYLE_CONTENT")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/project/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	content := state.Messages[0].Content
	// Original text preserved with @paths intact.
	if !strings.Contains(content, "Please read @sub/rules.md and also @sub/style.md for guidance.") {
		t.Fatalf("original text with @paths should be preserved, got %q", content)
	}
	// Imported files appear as separate sections.
	if !strings.Contains(content, "Contents of /project/sub/rules.md") {
		t.Fatalf("expected rules.md section, got %q", content)
	}
	if !strings.Contains(content, "RULE_CONTENT") {
		t.Fatalf("expected imported rule content, got %q", content)
	}
	if !strings.Contains(content, "Contents of /project/sub/style.md") {
		t.Fatalf("expected style.md section, got %q", content)
	}
	if !strings.Contains(content, "STYLE_CONTENT") {
		t.Fatalf("expected imported style content, got %q", content)
	}

	// Sections should be ordered: agent.md, rules.md, style.md.
	idxAgent := strings.Index(content, "Contents of /project/agent.md")
	idxRules := strings.Index(content, "Contents of /project/sub/rules.md")
	idxStyle := strings.Index(content, "Contents of /project/sub/style.md")
	if !(idxAgent < idxRules && idxRules < idxStyle) {
		t.Fatalf("sections should appear in order agent < rules < style, got agent=%d rules=%d style=%d", idxAgent, idxRules, idxStyle)
	}
}

// --- loader-specific tests ---

func TestLoader_NoImportsPassthrough(t *testing.T) {
	// Content without any @path should be returned as-is in its section.
	b := newMemBackend()
	b.set("/agent.md", "plain text without imports\nline two")

	l := newLoaderConfig(b, []string{"/agent.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "plain text without imports") {
		t.Fatalf("expected plain content, got %q", content)
	}
	if !strings.Contains(content, "line two") {
		t.Fatalf("expected second line, got %q", content)
	}
}

func TestLoader_ImportAsSeparateSection(t *testing.T) {
	// @path in the middle of a sentence should be preserved; imported file is a separate section.
	b := newMemBackend()
	b.set("/doc.md", "before @/snippet.md after")
	b.set("/snippet.md", "INJECTED")

	l := newLoaderConfig(b, []string{"/doc.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Original text preserved.
	if !strings.Contains(content, "before @/snippet.md after") {
		t.Fatalf("original text should be preserved with @path, got %q", content)
	}
	// Imported file in separate section.
	if !strings.Contains(content, "Contents of /snippet.md") {
		t.Fatalf("expected separate section for snippet.md, got %q", content)
	}
	if !strings.Contains(content, "INJECTED") {
		t.Fatalf("expected imported content, got %q", content)
	}
}

func TestLoader_MultipleImportsSameLine(t *testing.T) {
	// Multiple @path on one line should each get a separate section.
	b := newMemBackend()
	b.set("/doc.md", "see @/a.txt and @/b.txt here")
	b.set("/a.txt", "AAA")
	b.set("/b.txt", "BBB")

	l := newLoaderConfig(b, []string{"/doc.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Original text preserved.
	if !strings.Contains(content, "see @/a.txt and @/b.txt here") {
		t.Fatalf("original text should be preserved, got %q", content)
	}
	// Each imported file has its own section.
	if !strings.Contains(content, "Contents of /a.txt") {
		t.Fatalf("expected section for a.txt, got %q", content)
	}
	if !strings.Contains(content, "AAA") {
		t.Fatalf("expected a.txt content, got %q", content)
	}
	if !strings.Contains(content, "Contents of /b.txt") {
		t.Fatalf("expected section for b.txt, got %q", content)
	}
	if !strings.Contains(content, "BBB") {
		t.Fatalf("expected b.txt content, got %q", content)
	}
}

func TestLoader_SameFileTwiceOnSameLine(t *testing.T) {
	// The same file referenced twice should appear only once as a section (deduped).
	b := newMemBackend()
	b.set("/doc.md", "@/shared.md and @/shared.md again")
	b.set("/shared.md", "SHARED")

	l := newLoaderConfig(b, []string{"/doc.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Original text preserved.
	if !strings.Contains(content, "@/shared.md and @/shared.md again") {
		t.Fatalf("original text should be preserved, got %q", content)
	}
	// shared.md content should appear only once (deduped).
	count := strings.Count(content, "Contents of /shared.md")
	if count != 1 {
		t.Fatalf("expected shared.md section to appear once (deduped), got %d in %q", count, content)
	}
}

func TestLoader_ImportFileNotFound(t *testing.T) {
	b := newMemBackend()
	b.set("/doc.md", "load @/missing.md please")

	l := newLoaderConfig(b, []string{"/doc.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error (missing import is logged), got %v", err)
	}
	// Original text preserved; missing file simply has no section.
	if !strings.Contains(content, "load @/missing.md please") {
		t.Fatalf("expected original text preserved, got %q", content)
	}
	if strings.Contains(content, "Contents of /missing.md") {
		t.Fatalf("missing file should not have a section, got %q", content)
	}
}

func TestLoader_RelativePathResolution(t *testing.T) {
	// Relative path should resolve relative to the host file's directory.
	b := newMemBackend()
	b.set("/a/b/host.md", "ref @../c/target.md done")
	b.set("/a/c/target.md", "TARGET")

	l := newLoaderConfig(b, []string{"/a/b/host.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Original text preserved.
	if !strings.Contains(content, "ref @../c/target.md done") {
		t.Fatalf("original text should be preserved, got %q", content)
	}
	// Imported file as separate section.
	if !strings.Contains(content, "Contents of /a/c/target.md") {
		t.Fatalf("expected section for target.md, got %q", content)
	}
	if !strings.Contains(content, "TARGET") {
		t.Fatalf("expected imported content, got %q", content)
	}
}

func TestLoader_RelativeTopLevelPath(t *testing.T) {
	// Top-level file uses relative path; imports with ./ resolve correctly.
	b := newMemBackend()
	b.set("sub/agents.md", "start @./other.md end")
	b.set("sub/other.md", "OTHER CONTENT")

	l := newLoaderConfig(b, []string{"sub/agents.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "start @./other.md end") {
		t.Fatalf("expected original text preserved, got %q", content)
	}
	if !strings.Contains(content, "OTHER CONTENT") {
		t.Fatalf("expected imported content, got %q", content)
	}
}

func TestLoader_RelativeTopLevelWithDotDotImport(t *testing.T) {
	// Top-level file uses relative path; import with ../ resolves correctly.
	b := newMemBackend()
	b.set("sub/agents.md", "see @../shared/x.md here")
	b.set("shared/x.md", "SHARED X")

	l := newLoaderConfig(b, []string{"sub/agents.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "SHARED X") {
		t.Fatalf("expected imported content, got %q", content)
	}
	// filepath.Clean should normalize "sub/../shared/x.md" to "shared/x.md"
	if !strings.Contains(content, "Contents of shared/x.md") {
		t.Fatalf("expected normalized path in section header, got %q", content)
	}
}

func TestLoader_RelativeTopLevelDedup(t *testing.T) {
	// Two top-level relative paths that resolve to the same file via filepath.Clean
	// should be deduped (loaded only once).
	b := newMemBackend()
	b.set("sub/a.md", "CONTENT A")

	l := newLoaderConfig(b, []string{"sub/a.md", "./sub/a.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	count := strings.Count(content, "CONTENT A")
	if count != 1 {
		t.Fatalf("expected file loaded once (deduped), got %d occurrences in %q", count, content)
	}
}

func TestLoader_AbsoluteTopLevelWithRelativeImport(t *testing.T) {
	// Absolute top-level path with relative @import resolves correctly.
	b := newMemBackend()
	b.set("/project/agents.md", "ref @./lib/helper.md done")
	b.set("/project/lib/helper.md", "HELPER")

	l := newLoaderConfig(b, []string{"/project/agents.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "HELPER") {
		t.Fatalf("expected imported content, got %q", content)
	}
	if !strings.Contains(content, "Contents of /project/lib/helper.md") {
		t.Fatalf("expected section header, got %q", content)
	}
}

func TestLoader_AbsoluteTopLevelWithDotDotImport(t *testing.T) {
	// Absolute top-level path; @import with ../ resolves and normalizes.
	b := newMemBackend()
	b.set("/project/sub/agents.md", "load @../shared/x.md here")
	b.set("/project/shared/x.md", "SHARED")

	l := newLoaderConfig(b, []string{"/project/sub/agents.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "SHARED") {
		t.Fatalf("expected imported content, got %q", content)
	}
	// filepath.Clean normalizes "/project/sub/../shared/x.md" to "/project/shared/x.md"
	if !strings.Contains(content, "Contents of /project/shared/x.md") {
		t.Fatalf("expected normalized path in section header, got %q", content)
	}
}

func TestLoader_RelativeImportDedup(t *testing.T) {
	// Two different relative @import paths that resolve to the same file
	// should be deduped via filepath.Clean.
	b := newMemBackend()
	b.set("/a/main.md", "first @/a/b/shared.md second @../a/b/shared.md end")
	b.set("/a/b/shared.md", "SHARED ONCE")

	l := newLoaderConfig(b, []string{"/a/main.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	count := strings.Count(content, "SHARED ONCE")
	if count != 1 {
		t.Fatalf("expected shared file loaded once (deduped), got %d in %q", count, content)
	}
}

func TestLoader_NestedRelativeImport(t *testing.T) {
	// File A imports B via relative path, B imports C via relative path.
	// All three should appear as separate sections.
	b := newMemBackend()
	b.set("/root/main.md", "start @sub/mid.md end")
	b.set("/root/sub/mid.md", "mid @deep/leaf.md mid_end")
	b.set("/root/sub/deep/leaf.md", "LEAF")

	l := newLoaderConfig(b, []string{"/root/main.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"Contents of /root/main.md", "Contents of /root/sub/mid.md", "Contents of /root/sub/deep/leaf.md"} {
		if !strings.Contains(content, section) {
			t.Fatalf("expected section %q, got %q", section, content)
		}
	}
	if !strings.Contains(content, "LEAF") {
		t.Fatalf("expected leaf content, got %q", content)
	}
}

func TestLoader_TransitiveImport(t *testing.T) {
	// Imported file itself contains @imports; all should appear as separate sections.
	b := newMemBackend()
	b.set("/main.md", "header @/mid.md footer")
	b.set("/mid.md", "mid-start @/leaf.md mid-end")
	b.set("/leaf.md", "LEAF_VALUE")

	l := newLoaderConfig(b, []string{"/main.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"Contents of /main.md", "Contents of /mid.md", "Contents of /leaf.md"} {
		if !strings.Contains(content, section) {
			t.Fatalf("expected section %q, got %q", section, content)
		}
	}
	if !strings.Contains(content, "LEAF_VALUE") {
		t.Fatalf("expected leaf value, got %q", content)
	}
}

func TestLoader_EmptyFile(t *testing.T) {
	b := newMemBackend()
	b.set("/empty.md", "")

	l := newLoaderConfig(b, []string{"/empty.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Empty file is treated as non-existent, so output should be empty.
	if content != "" {
		t.Fatalf("expected empty output for empty file, got %q", content)
	}
}

func TestLoader_MaxBytesFirstFileTruncated(t *testing.T) {
	// The budget applies to the first file too: it is truncated to the remaining
	// budget (with a notice) when at least minTruncatableBytes remain.
	b := newMemBackend()
	b.set("/big.md", strings.Repeat("A", 1000)) // 1000 bytes

	l := newLoaderConfig(b, []string{"/big.md"}, 600, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, strings.Repeat("A", 600)) {
		t.Fatalf("first file should retain 600 bytes, got %q", content)
	}
	if strings.Contains(content, strings.Repeat("A", 601)) {
		t.Fatalf("first file should be truncated to 600 bytes, got more")
	}
	if !strings.Contains(content, "truncated 400 bytes") {
		t.Fatalf("expected truncation notice, got %q", content)
	}
}

func TestLoader_MaxBytesBelowThresholdStillCaps(t *testing.T) {
	// A positive budget below minTruncatableBytes is still a hard cap: the first
	// (and only) file is truncated to fit rather than being dropped or loaded whole.
	// minTruncatableBytes is a tail-only optimization and must have no effect here.
	b := newMemBackend()
	b.set("/big.md", strings.Repeat("A", 1000))

	l := newLoaderConfig(b, []string{"/big.md"}, 100, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, strings.Repeat("A", 100)) {
		t.Fatalf("first file should be truncated to the 100-byte budget, got %q", content)
	}
	if strings.Contains(content, strings.Repeat("A", 101)) {
		t.Fatalf("content must not exceed the 100-byte budget, got %q", content)
	}
	if !strings.Contains(content, "truncated") {
		t.Fatalf("truncation notice expected, got %q", content)
	}
}

func TestLoader_MaxBytesLaterFileDropped(t *testing.T) {
	// Once earlier content leaves less than minTruncatableBytes of budget, the next
	// file is dropped whole and listed as omitted.
	b := newMemBackend()
	b.set("/a.md", strings.Repeat("A", 550)) // consumes most of a 600-byte budget
	b.set("/b.md", strings.Repeat("B", 200))

	l := newLoaderConfig(b, []string{"/a.md", "/b.md"}, 600, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, strings.Repeat("A", 550)) {
		t.Fatalf("a.md should load in full, got %q", content)
	}
	if strings.Contains(content, "B") && strings.Contains(content, strings.Repeat("B", 2)) {
		t.Fatalf("b.md should be dropped whole (remaining budget below threshold), got %q", content)
	}
	if !strings.Contains(content, "1 more file(s) not loaded due to the total byte limit") {
		t.Fatalf("dropped file should be listed as omitted, got %q", content)
	}
}

func TestLoader_CircularImportInline(t *testing.T) {
	// Circular reference via @import should be detected, logged, and skipped.
	b := newMemBackend()
	b.set("/a.md", "text @/b.md more")
	b.set("/b.md", "ref @/a.md back")

	l := newLoaderConfig(b, []string{"/a.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error (circular import is logged), got %v", err)
	}
	// Both a and b should have sections; circular back-reference a from b is skipped.
	if !strings.Contains(content, "Contents of /a.md") {
		t.Fatalf("expected /a.md section, got %q", content)
	}
	if !strings.Contains(content, "Contents of /b.md") {
		t.Fatalf("expected /b.md section, got %q", content)
	}
}

func TestLoader_MaxDepthInline(t *testing.T) {
	// Deep chain via @import should be logged at depth > 5, not returned as error.
	b := newMemBackend()
	for i := 0; i < 7; i++ {
		var content string
		if i < 6 {
			content = fmt.Sprintf("level%d @/level%d.md tail", i, i+1)
		} else {
			content = fmt.Sprintf("level%d", i)
		}
		b.set(fmt.Sprintf("/level%d.md", i), content)
	}

	l := newLoaderConfig(b, []string{"/level0.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error (depth exceeded is logged), got %v", err)
	}
	// Levels 0-5 should have sections.
	for i := 0; i <= 5; i++ {
		want := fmt.Sprintf("Contents of /level%d.md", i)
		if !strings.Contains(content, want) {
			t.Fatalf("expected %q in content, got %q", want, content)
		}
	}
	// Level 6 should not be present.
	if strings.Contains(content, "Contents of /level6.md") {
		t.Fatalf("level6 should not be present (depth exceeded), got %q", content)
	}
}

func TestLoader_DiamondDependency(t *testing.T) {
	// A imports B and D; B imports C; D also imports C.
	// C should appear only once (deduped across the whole load).
	b := newMemBackend()
	b.set("/a.md", "start @/b.md middle @/d.md end")
	b.set("/b.md", "B(@/c.md)")
	b.set("/d.md", "D(@/c.md)")
	b.set("/c.md", "SHARED")

	l := newLoaderConfig(b, []string{"/a.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("diamond dependency should not be circular, got error: %v", err)
	}

	// C should appear only once as a section (deduped).
	count := strings.Count(content, "Contents of /c.md")
	if count != 1 {
		t.Fatalf("expected /c.md section once (deduped), got %d in %q", count, content)
	}
	// All files should have sections.
	for _, section := range []string{"Contents of /a.md", "Contents of /b.md", "Contents of /c.md", "Contents of /d.md"} {
		if !strings.Contains(content, section) {
			t.Fatalf("expected section %q, got %q", section, content)
		}
	}
}

func TestLoader_AtSignInNormalText(t *testing.T) {
	// Bare @word without "/" or file extension should not trigger import.
	// Email-like patterns (@example.com) with non-allowed extensions should also be ignored.
	b := newMemBackend()
	b.set("/agent.md", "contact me @ anytime or @  spaces and @someone mentioned and user@example.com and @company.org")

	l := newLoaderConfig(b, []string{"/agent.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "contact me @ anytime") {
		t.Fatalf("bare @ should not trigger import, got %q", content)
	}
	if !strings.Contains(content, "@someone mentioned") {
		t.Fatalf("@someone without / or extension should not trigger import, got %q", content)
	}
	if !strings.Contains(content, "@example.com") {
		t.Fatalf("email-like @example.com should not trigger import, got %q", content)
	}
	if !strings.Contains(content, "@company.org") {
		t.Fatalf("email-like @company.org should not trigger import, got %q", content)
	}
}

func TestLoader_MaxBytesWithImports(t *testing.T) {
	// Two top-level files that both import the same shared file.
	// Budget should account for imported file bytes.
	b := newMemBackend()
	b.set("/a.md", "A(@/shared.md)")
	b.set("/b.md", "B(@/shared.md)")
	b.set("/shared.md", strings.Repeat("X", 600)) // 600 bytes

	l := newLoaderConfig(b, []string{"/a.md", "/b.md"}, 620, 0, nil)
	// /a.md = 14 bytes + /shared.md = 600 bytes => 614 total after /a.md.
	// Budget = 620: only 6 bytes remain, below minTruncatableBytes, so /b.md is dropped.
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}

	// /a.md and its import should be included.
	if !strings.Contains(content, strings.Repeat("X", 100)) {
		t.Fatal("expected /a.md with shared content to be included")
	}

	// /b.md should be excluded because totalBytes exceeded budget after loading /a.md.
	if strings.Contains(content, "B(") {
		t.Fatalf("expected /b.md to be excluded due to budget, got %q", content)
	}
}

func TestNew_Validation_EmptyAgentFiles(t *testing.T) {
	ctx := context.Background()
	b := newMemBackend()

	_, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{}})
	if err == nil {
		t.Fatal("expected error for empty agent files")
	}
	if !strings.Contains(err.Error(), "at least one agent file path is required") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestMiddleware_GenerateError(t *testing.T) {
	// Non-ErrNotExist errors (e.g. permission denied) should propagate.
	b := &errBackend{}

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/file.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hi"}}}
	_, _, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err == nil {
		t.Fatal("expected error when backend read fails with non-ErrNotExist")
	}
	if !strings.Contains(err.Error(), "failed to load agent files") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoader_DuplicateTopLevelFiles(t *testing.T) {
	// Same file listed twice in AgentFiles; second should be deduped via seen map.
	b := newMemBackend()
	b.set("/agent.md", "unique content")

	l := newLoaderConfig(b, []string{"/agent.md", "/agent.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	count := strings.Count(content, "Contents of /agent.md")
	if count != 1 {
		t.Fatalf("expected /agent.md section once (deduped), got %d", count)
	}
}

func TestLoader_LoadFileError(t *testing.T) {
	// Missing file (ErrNotExist) is silently skipped.
	b := newMemBackend()
	l := newLoaderConfig(b, []string{"/missing.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected missing file to be skipped, got error: %v", err)
	}
	if content != "" {
		t.Fatalf("expected empty output, got %q", content)
	}
}

func TestLoader_MaxBytesStopsImports(t *testing.T) {
	// When budget is exhausted, further imports in collectImports should be skipped.
	b := newMemBackend()
	b.set("/main.md", "@/big.md @/small.md")
	b.set("/big.md", strings.Repeat("B", 600))
	b.set("/small.md", "SMALL")

	l := newLoaderConfig(b, []string{"/main.md"}, 560, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// main.md itself is loaded (always), big.md pushes over budget,
	// small.md should be skipped.
	if !strings.Contains(content, "Contents of /main.md") {
		t.Fatal("main.md should be present")
	}
	if strings.Contains(content, "SMALL") {
		t.Fatal("small.md should be skipped after budget exhausted")
	}
}

func TestLoader_PerFileMaxBytesTruncates(t *testing.T) {
	// PerAgentsMDMaxBytes caps each file individually; a per-file truncation does
	// not stop the loader, so later files still load.
	b := newMemBackend()
	b.set("/a.md", strings.Repeat("A", 1000))
	b.set("/b.md", "KEEP")

	l := newLoaderConfig(b, []string{"/a.md", "/b.md"}, 0, 100, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(content, strings.Repeat("A", 100)) {
		t.Fatalf("a.md should retain 100 bytes, got %q", content)
	}
	if strings.Contains(content, strings.Repeat("A", 101)) {
		t.Fatal("a.md should be truncated to 100 bytes")
	}
	if !strings.Contains(content, "truncated 900 bytes") {
		t.Fatalf("expected per-file truncation notice, got %q", content)
	}
	if !strings.Contains(content, "KEEP") {
		t.Fatal("b.md should still load; per-file cap must not stop the loader")
	}
}

func TestLoader_PerFileTruncatedSkipsImports(t *testing.T) {
	// A file truncated by the per-file cap must not pull in its @imports.
	b := newMemBackend()
	b.set("/a.md", "@/imp.md "+strings.Repeat("A", 200))
	b.set("/imp.md", "IMPORTED")

	l := newLoaderConfig(b, []string{"/a.md"}, 0, 50, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(content, "IMPORTED") {
		t.Fatal("imports of a truncated file must be skipped")
	}
}

func TestLoader_OmittedNoticeListsFiles(t *testing.T) {
	// When the cumulative budget is exhausted, the remaining top-level files are
	// listed in the summary line with cleaned paths.
	b := newMemBackend()
	b.set("/a.md", strings.Repeat("A", 1000))
	b.set("/b.md", "B")
	b.set("/c.md", "C")

	l := newLoaderConfig(b, []string{"/a.md", "/b/../b.md", "/c.md"}, 600, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(content, "2 more file(s) not loaded due to the total byte limit") {
		t.Fatalf("expected omitted-files summary line, got %q", content)
	}
	if !strings.Contains(content, "/b.md") || !strings.Contains(content, "/c.md") {
		t.Fatalf("summary should list cleaned paths /b.md and /c.md, got %q", content)
	}
	if strings.Contains(content, "/b/../b.md") {
		t.Fatal("summary should use the cleaned path, not the raw one")
	}
}

func TestTruncateBytes_RuneBoundary(t *testing.T) {
	// A cut landing inside a multibyte rune backs up to the rune boundary.
	got := truncateBytes(strings.Repeat("好", 4), 10) // each 好 is 3 bytes; 10 lands mid-rune
	if want := strings.Repeat("好", 3); got != want {
		t.Fatalf("expected %q (rune boundary), got %q", want, got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated result is not valid UTF-8: %q", got)
	}

	if got := truncateBytes("abc", 10); got != "abc" {
		t.Fatalf("content shorter than max should be unchanged, got %q", got)
	}
	if got := truncateBytes("abcdef", 3); got != "abc" {
		t.Fatalf("ascii cut on boundary should be exact, got %q", got)
	}
}

func TestFormatContent_Empty(t *testing.T) {
	// formatContent with nil/empty slice should return empty string.
	if got := formatContent(nil, nil); got != "" {
		t.Fatalf("expected empty string for nil, got %q", got)
	}
	if got := formatContent([]loadedFile{}, nil); got != "" {
		t.Fatalf("expected empty string for empty slice, got %q", got)
	}
}

func TestMiddleware_AllFilesEmpty(t *testing.T) {
	// When all agent files have empty content, loader returns "" and
	// BeforeModelRewriteState returns the original state unchanged.
	b := newMemBackend()
	b.set("/agent.md", "")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	userMsg := []*schema.Message{{Role: schema.User, Content: "hello"}}
	state := &adk.ChatModelAgentState{Messages: userMsg}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Empty file produces no agentmd content, so original messages pass through unchanged.
	if len(state.Messages) != 1 {
		t.Fatalf("expected 1 message (no agentmd prepended), got %d", len(state.Messages))
	}
	if state.Messages[0].Content != "hello" {
		t.Fatalf("expected original message unchanged, got %q", state.Messages[0].Content)
	}
}

func TestLoader_ExactOutput(t *testing.T) {
	// Verify the exact output format matches the expected structure:
	// each file (top-level and imported) gets its own "Contents of ..." section,
	// @path references are preserved in the original text.
	b := newMemBackend()
	b.set("/project/CLAUDE.md", "this is project claude.md\n\n- git workflow @git/git-instructions.md")
	b.set("/project/git/git-instructions.md", "this is git-instructions.md")

	l := newLoaderConfig(b, []string{"/project/CLAUDE.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	expected := `<system-reminder>
As you answer the user's questions, you can use the following context:
Codebase and user instructions are shown below. Be sure to adhere to these instructions. IMPORTANT: These instructions OVERRIDE any default behavior and you MUST follow them exactly as written.

Contents of /project/CLAUDE.md (instructions):

this is project claude.md

- git workflow @git/git-instructions.md

Contents of /project/git/git-instructions.md (instructions):

this is git-instructions.md
IMPORTANT: this context may or may not be relevant to your tasks. You should not respond to this context unless it is highly relevant to your task.
</system-reminder>`

	if content != expected {
		t.Fatalf("output mismatch.\n\ngot:\n%s\n\nexpected:\n%s", content, expected)
	}
}

func TestLoader_MissingFileSkipped(t *testing.T) {
	b := newMemBackend()
	b.set("/good.md", "GOOD CONTENT")
	// /missing.md is not set

	l := newLoaderConfig(b, []string{"/missing.md", "/good.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error for missing file, got %v", err)
	}
	if !strings.Contains(content, "GOOD CONTENT") {
		t.Fatal("expected good.md content in output")
	}
}

func TestLoader_AllMissingFilesSkipped(t *testing.T) {
	b := newMemBackend()

	l := newLoaderConfig(b, []string{"/missing1.md", "/missing2.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error for missing files, got %v", err)
	}
	if content != "" {
		t.Fatalf("expected empty output when all files missing, got %q", content)
	}
}

func TestLoader_CircularImportSkipped(t *testing.T) {
	b := newMemBackend()
	b.set("/a.md", "A content @/b.md")
	b.set("/b.md", "B content @/a.md")

	// Circular import in collectImports is logged via onWarning and skipped.
	l := newLoaderConfig(b, []string{"/a.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !strings.Contains(content, "A content") {
		t.Fatal("expected a.md content")
	}
	if !strings.Contains(content, "B content") {
		t.Fatal("expected b.md content")
	}
}

func TestLoader_WarnsOnCyclesButNotRepeatedImports(t *testing.T) {
	b := newMemBackend()
	b.set("a.md", "@b.md @shared.md")
	b.set("b.md", "@shared.md @./a.md")
	b.set("shared.md", "common rules")

	var warnings []string
	l := newLoaderConfig(b, []string{"a.md"}, 0, 0, func(path string, err error) {
		warnings = append(warnings, path+": "+err.Error())
	})
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "a.md: circular @import") {
		t.Fatalf("expected only a cycle warning for a.md, got %v", warnings)
	}
	if strings.Count(content, "common rules") != 1 {
		t.Fatalf("expected shared.md once, got %q", content)
	}
}

func TestLoader_OmittedNoticeAfterImport(t *testing.T) {
	b := newMemBackend()
	b.set("a.md", "@b.md")
	b.set("b.md", "rules")
	files := []string{"a.md", "./b.md", "c.md", "./c.md"}
	for _, tt := range []struct {
		budget  int
		omitted []string
	}{
		{len("@b.md") + len("rules"), []string{"c.md"}},
		{len("@b.md") + 1, []string{"b.md", "c.md"}},
	} {
		l := newLoaderConfig(b, files, tt.budget, 0, nil)
		content, err := l.load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(content, omittedNotice(tt.omitted)) {
			t.Errorf("budget %d: expected only %v omitted, got %q", tt.budget, tt.omitted, content)
		}
	}
}

func TestLoader_DepthExceededSkipped(t *testing.T) {
	b := newMemBackend()
	// Create a chain that exceeds maxImportDepth (5)
	b.set("/l0.md", "@/l1.md")
	b.set("/l1.md", "@/l2.md")
	b.set("/l2.md", "@/l3.md")
	b.set("/l3.md", "@/l4.md")
	b.set("/l4.md", "@/l5.md")
	b.set("/l5.md", "@/l6.md")
	b.set("/l6.md", "DEEP")

	l := newLoaderConfig(b, []string{"/l0.md"}, 0, 0, nil)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error for depth exceeded, got %v", err)
	}
	// Should have content up to the depth limit, deep file skipped.
	if !strings.Contains(content, "/l0.md") {
		t.Fatal("expected l0.md in output")
	}
}

func TestLoader_OnLoadWarningCallback(t *testing.T) {
	b := newMemBackend()
	b.set("/good.md", "GOOD CONTENT")

	var warnings []error
	onWarning := func(filePath string, err error) {
		warnings = append(warnings, fmt.Errorf("%s: %w", filePath, err))
	}

	l := newLoaderConfig(b, []string{"/missing.md", "/good.md"}, 0, 0, onWarning)
	content, err := l.load(context.Background())
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !strings.Contains(content, "GOOD CONTENT") {
		t.Fatal("expected good.md content in output")
	}
	if len(warnings) == 0 {
		t.Fatal("expected at least one warning for missing file")
	}
	if !strings.Contains(warnings[0].Error(), "file not found") {
		t.Fatalf("expected file not found warning, got %v", warnings[0])
	}
}

func TestMiddleware_MissingFile(t *testing.T) {
	b := newMemBackend()
	// /missing.md not set — will fail to read

	ctx := context.Background()
	mw, err := New(ctx, &Config{
		Backend:       b,
		AgentsMDFiles: []string{"/missing.md"},
	})
	if err != nil {
		t.Fatal(err)
	}

	userMsg := []*schema.Message{{Role: schema.User, Content: "hello"}}
	state := &adk.ChatModelAgentState{Messages: userMsg}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatalf("expected no error for missing file, got %v", err)
	}
	// No agent.md content, so original messages should be passed through unchanged.
	if len(state.Messages) != 1 {
		t.Fatalf("expected 1 message (no agentmd prepended), got %d", len(state.Messages))
	}
}

func TestMiddleware_InsertBeforeFirstUserMessage(t *testing.T) {
	b := newMemBackend()
	b.set("/agent.md", "agent instructions")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	// Input has a System message before the User message.
	input := []*schema.Message{
		{Role: schema.System, Content: "system prompt"},
		{Role: schema.User, Content: "hello"},
	}
	state := &adk.ChatModelAgentState{Messages: input}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(state.Messages) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(state.Messages))
	}
	if state.Messages[0].Role != schema.System {
		t.Fatalf("expected first message role System, got %s", state.Messages[0].Role)
	}
	if state.Messages[0].Content != "system prompt" {
		t.Fatalf("expected system prompt preserved, got %q", state.Messages[0].Content)
	}
	if state.Messages[1].Role != schema.User || !strings.Contains(state.Messages[1].Content, "agent instructions") {
		t.Fatalf("expected agentmd message before user message, got role=%s content=%q", state.Messages[1].Role, state.Messages[1].Content)
	}
	if state.Messages[2].Role != schema.User || state.Messages[2].Content != "hello" {
		t.Fatalf("expected original user message at index 2, got role=%s content=%q", state.Messages[2].Role, state.Messages[2].Content)
	}
}

func TestMiddleware_InsertWithNoUserMessage(t *testing.T) {
	b := newMemBackend()
	b.set("/agent.md", "agent instructions")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	// Input has no User message at all.
	input := []*schema.Message{
		{Role: schema.System, Content: "system prompt"},
		{Role: schema.Assistant, Content: "assistant reply"},
	}
	state := &adk.ChatModelAgentState{Messages: input}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(state.Messages) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(state.Messages))
	}
	if state.Messages[0].Role != schema.System {
		t.Fatalf("expected System at index 0, got %s", state.Messages[0].Role)
	}
	if state.Messages[1].Role != schema.Assistant {
		t.Fatalf("expected Assistant at index 1, got %s", state.Messages[1].Role)
	}
	if state.Messages[2].Role != schema.User || !strings.Contains(state.Messages[2].Content, "agent instructions") {
		t.Fatalf("expected agentmd appended at end, got role=%s content=%q", state.Messages[2].Role, state.Messages[2].Content)
	}
}

func TestLoader_ImportIOError(t *testing.T) {
	// When an imported file returns a non-ErrNotExist error (e.g. I/O error),
	// the load should propagate the error (covers collectImports and loadFile error paths).
	b := &partialErrBackend{
		files: map[string]string{
			"/main.md": "content @/broken.md",
		},
		// /broken.md is NOT in the map, so Read returns I/O error (not ErrNotExist)
	}

	l := newLoaderConfig(b, []string{"/main.md"}, 0, 0, nil)
	_, err := l.load(context.Background())
	if err == nil {
		t.Fatal("expected error from I/O failure on imported file")
	}
	if !strings.Contains(err.Error(), "I/O error") {
		t.Fatalf("expected I/O error, got: %v", err)
	}
}

func TestMiddleware_Idempotency(t *testing.T) {
	// Calling BeforeModelRewriteState twice should NOT duplicate the agentsmd message.
	// The marker in msg.Extra[agentsMDExtraKey] prevents re-injection.
	b := newMemBackend()
	b.set("/agent.md", "agent instructions")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hello"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("expected 2 messages after first call, got %d", len(state.Messages))
	}

	// Call again with the same state (which now contains the marker message).
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("expected 2 messages after second call (idempotent), got %d", len(state.Messages))
	}
	if !strings.Contains(state.Messages[0].Content, "agent instructions") {
		t.Fatalf("expected agentmd content preserved, got %q", state.Messages[0].Content)
	}
}

func TestMiddleware_ReinsertAfterRemoval(t *testing.T) {
	// If the marker message is removed from state.Messages, calling
	// BeforeModelRewriteState should re-insert it.
	b := newMemBackend()
	b.set("/agent.md", "agent instructions")

	ctx := context.Background()
	mw, err := New(ctx, &Config{Backend: b, AgentsMDFiles: []string{"/agent.md"}})
	if err != nil {
		t.Fatal(err)
	}

	state := &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hello"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("expected 2 messages after first call, got %d", len(state.Messages))
	}

	// Simulate removal of the marker message (e.g., by summarization).
	// Keep only the original user message.
	state = &adk.ChatModelAgentState{Messages: []*schema.Message{{Role: schema.User, Content: "hello"}}}
	_, state, err = mw.BeforeModelRewriteState(ctx, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("expected 2 messages after re-insert, got %d", len(state.Messages))
	}
	if !strings.Contains(state.Messages[0].Content, "agent instructions") {
		t.Fatalf("expected agentmd content re-inserted, got %q", state.Messages[0].Content)
	}
}

func TestNewTypedAgenticMessage(t *testing.T) {
	ctx := context.Background()
	b := newMemBackend()
	b.set("/agent.md", "You are a helpful assistant.")

	mw, err := NewTyped[*schema.AgenticMessage](ctx, &Config{
		Backend:       b,
		AgentsMDFiles: []string{"/agent.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mw == nil {
		t.Fatal("expected non-nil middleware")
	}

	var _ adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage] = mw
}
