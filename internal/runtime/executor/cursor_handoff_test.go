package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	cp "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cursor/proto"
	ex "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

func cursorUpdate(field protowire.Number, data []byte) []byte {
	return cp.FrameConnectMessage(cursorTestField(1, cursorTestField(field, data)), 0)
}

func cursorFixtureEOF(inline bool) error {
	if inline {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestCursorHeartbeatDuringListedBatch(t *testing.T) {
	stream := newFakeCursorStream()
	stream.data = make(chan []byte, 4)
	stream.data <- cursorListed(2)
	stream.data <- cursorTestCall(1, "one")
	stream.data <- cursorUpdate(13, nil)
	stream.data <- cursorTestCall(2, "two")
	close(stream.data)
	var sizes []int
	handler := cursorMCPHandler{parallel: true, send: func(calls ...pendingMcpExec) {
		sizes = append(sizes, len(calls))
	}}
	if err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, handler, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 1 || sizes[0] != 2 {
		t.Fatalf("batch sizes = %v, want [2]", sizes)
	}
}

func TestCursorLateListAfterFallback(t *testing.T) {
	for _, tc := range []struct {
		boundary protowire.Number
		want     int
		next     [][]byte
	}{
		{13, 2, [][]byte{cursorListed(1), cursorTestCall(2, "two"), cursorTestCall(3, "three"), cursorListed(2)}},
		{17, 2, [][]byte{cursorListed(1), cursorTestCall(2, "two"), cursorTestCall(3, "three"), cursorListed(2)}},
		{13, 2, [][]byte{cursorListed(2), cursorTestCall(2, "two"), cursorUpdate(13, nil), cursorTestCall(3, "three")}},
		{17, 2, [][]byte{cursorListed(2), cursorTestCall(2, "two"), cursorUpdate(13, nil), cursorTestCall(3, "three")}},
		{17, 2, [][]byte{cursorUpdate(16, nil), cursorListed(2), cursorTestCall(2, "two"), cursorUpdate(13, nil), cursorTestCall(3, "three")}},
		{13, 1, [][]byte{cursorTestCall(2, "two"), cursorListed(2), cursorUpdate(13, nil)}},
	} {
		stream := newFakeCursorStream()
		stream.data = make(chan []byte, 2)
		stream.data <- append(cursorTestCall(1, "one"), cursorUpdate(tc.boundary, nil)...)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		results := make(chan []toolResultInfo)
		calls := make(chan []pendingMcpExec, 3)
		done := make(chan error, 1)
		go func() {
			handler := cursorMCPHandler{parallel: true, send: func(batch ...pendingMcpExec) { calls <- batch }}
			done <- processH2SessionFrames(ctx, stream, nil, nil, nil, handler, results, nil, nil)
		}()
		select {
		case first := <-calls:
			select {
			case results <- []toolResultInfo{{ToolCallId: first[0].ToolCallId}}:
			case <-ctx.Done():
				t.Fatal("first result not consumed")
			}
		case <-ctx.Done():
			t.Fatal("fallback did not deliver first call")
		}
		stream.data <- bytes.Join(tc.next, nil)
		select {
		case second := <-calls:
			if len(second) != tc.want {
				t.Errorf("after boundary %d got %d calls, want %d", tc.boundary, len(second), tc.want)
			}
		case <-ctx.Done():
			t.Error("missing second batch")
		}
		cancel()
		<-done
	}
}

type cursorResultStream struct {
	*fakeCursorStream
	writes chan []byte
}

func (s *cursorResultStream) Write(data []byte) error {
	s.writes <- bytes.Clone(data)
	return nil
}

func cursorClaudeRequest(ctx context.Context, e *CursorExecutor, result bool) (*ex.StreamResult, error) {
	messages := `{"role":"user","content":"test"}`
	if result {
		id := normalizeToolCallID("one")
		messages += `,{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"lookup","input":{}}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":true,"content":"lookup failed"}]}`
	}
	payload := []byte(`{"model":"cursor-test-model","stream":true,"messages":[` + messages + `]}`)
	return e.ExecuteStream(ctx, cursorTestAuth(), ex.Request{Model: "cursor-test-model", Payload: payload},
		ex.Options{SourceFormat: tr.FormatClaude, OriginalRequest: payload})
}

func TestCursorTurnEndedWaitsForFailedTool(t *testing.T) {
	s := &cursorResultStream{newFakeCursorStream(), make(chan []byte, 4)}
	s.data = make(chan []byte, 2)
	s.data <- append(cursorTestCall(42, "one"), cursorUpdate(14, nil)...)
	e := newCursorExecutorHarness(processH2SessionFrames)
	e.openStream = func(string) (cursorStream, error) { return s, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, err := cursorClaudeRequest(ctx, e, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cursorStreamPayload(collectCursorStream(t, first)), normalizeToolCallID("one")) {
		t.Fatal("missing tool request")
	}
	cancel()
	<-s.writes
	next, err := cursorClaudeRequest(t.Context(), e, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-s.writes:
		_, payload, _, _ := cp.ParseConnectFrame(data)
		exec := cursorReplyFields(t, cursorReplyFields(t, payload)[2])
		success := cursorReplyFields(t, cursorReplyFields(t, exec[11])[1])
		if !bytes.Equal(success[2], []byte{1}) || !bytes.Contains(success[1], []byte("lookup failed")) {
			t.Errorf("MCP result lost the Claude failure flag or content: %x", success)
		}
	case <-s.dead:
		t.Fatal("stream closed before tool result")
	case <-time.After(2 * time.Second):
		t.Fatal("no tool result")
	}
	s.data <- append(cursorUpdate(1, cursorTestField(1, []byte("recovered"))), cursorUpdate(14, nil)...)
	if body := cursorStreamPayload(collectCursorStream(t, next)); !strings.Contains(body, "recovered") {
		t.Fatalf("missing resumed response: %s", body)
	}
}

func TestCursorEOFBeforeBatchIsNotSuccess(t *testing.T) {
	e := newCursorExecutorHarness(processH2SessionFrames)
	e.openStream = func(string) (cursorStream, error) {
		s := newFakeCursorStream()
		s.data = make(chan []byte, 1)
		s.data <- cursorTestCall(42, "one")
		close(s.data)
		return s, nil
	}
	_, err := cursorClaudeRequest(t.Context(), e, false)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("pending call at EOF: got %v, want unexpected EOF", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sessions) != 0 {
		t.Fatal("published a session on a closed upstream")
	}
}

func TestCursorEOFWithParkedCall(t *testing.T) {
	s := newFakeCursorStream()
	s.data = make(chan []byte, 1)
	s.data <- append(cursorTestCall(42, "one"), cursorListed(1)...)
	close(s.data)
	e := newCursorExecutorHarness(processH2SessionFrames)
	e.openStream = func(string) (cursorStream, error) { return s, nil }
	first, err := cursorClaudeRequest(t.Context(), e, false)
	if err != nil {
		t.Fatal(err)
	}
	collectCursorStream(t, first)
	select {
	case <-s.dead:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not released")
	}
	wrong := []byte(`{"model":"cursor-test-model","stream":true,"messages":[{"role":"user","content":"test"},{"role":"assistant","content":[{"type":"tool_use","id":"wrong","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"wrong","content":"no"}]}]}`)
	_, err = e.ExecuteStream(t.Context(), cursorTestAuth(), ex.Request{Model: "cursor-test-model", Payload: wrong},
		ex.Options{SourceFormat: tr.FormatClaude, OriginalRequest: wrong})
	if err == nil {
		t.Fatal("accepted mismatched tool result")
	}
	e.mu.Lock()
	retained := len(e.sessions)
	e.mu.Unlock()
	if retained != 1 {
		t.Fatal("bad result consumed the terminal response")
	}
	next, err := cursorClaudeRequest(t.Context(), e, true)
	if err != nil {
		t.Fatal(err)
	}
	chunks := collectCursorStream(t, next)
	if len(chunks) != 1 || !errors.Is(chunks[0].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected only the parked error, got %+v", chunks)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sessions) != 0 {
		t.Fatal("error delivery retained the dead session")
	}
}

func TestCursorResumeFullOutput(t *testing.T) {
	s := newFakeCursorStream()
	s.data = make(chan []byte, 1)
	frames := append(cursorTestCall(1, "one"), cursorListed(1)...)
	text := cursorUpdate(1, cursorTestField(1, bytes.Repeat([]byte("x"), cursorStreamMaxBatch)))
	s.data <- append(frames, bytes.Repeat(text, 100)...)
	e := newCursorExecutorHarness(processH2SessionFrames)
	e.openStream = func(string) (cursorStream, error) { return s, nil }
	first, err := cursorClaudeRequest(t.Context(), e, false)
	if err != nil {
		t.Fatal(err)
	}
	collectCursorStream(t, first)
	e.mu.Lock()
	var parked *cursorSession
	for _, session := range e.sessions {
		parked = session
	}
	e.mu.Unlock()
	if parked == nil {
		t.Fatal("missing resumable call")
	}
	defer parked.cancel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for len(parked.resumeOutCh) < cap(parked.resumeOutCh) {
		if ctx.Err() != nil {
			t.Fatal("output never reached capacity")
		}
		runtime.Gosched()
	}
	close(s.data)
	close(s.done)
	select {
	case <-s.dead:
	case <-ctx.Done():
		t.Fatal("upstream still open behind a full parked response")
	}
	done := make(chan error, 1)
	go func() {
		next, err := cursorClaudeRequest(ctx, e, true)
		if err == nil {
			var size int
			for chunk := range next.Chunks {
				size += bytes.Count(chunk.Payload, bytes.Repeat([]byte("x"), cursorStreamMaxBatch))
				if chunk.Err != nil {
					err = chunk.Err
				}
			}
			if size != 100 || !errors.Is(err, io.ErrUnexpectedEOF) {
				err = errors.New("resume lost buffered text or terminal EOF")
			} else {
				err = nil
			}
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("resume blocked on a full output buffer")
	}
}

func TestCursorClaudeErrorFlagType(t *testing.T) {
	results := []toolResultInfo{{ToolCallId: "a"}, {ToolCallId: "b"}, {ToolCallId: "c"}}
	restoreClaudeToolErrors(results, []byte(`{"messages":[{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"b","is_error":"true"},
		{"type":"tool_result","tool_use_id":"c","is_error":1},
		{"type":"tool_result","tool_use_id":"a","is_error":true}
	]}]}`))
	if !results[0].IsError || results[1].IsError || results[2].IsError {
		t.Fatalf("only boolean true indicates failure: %+v", results)
	}
}

func TestCursorCanceledResumeStopsUpstream(t *testing.T) {
	s := &cursorResultStream{newFakeCursorStream(), make(chan []byte, 4)}
	s.data = make(chan []byte, 1)
	s.data <- append(cursorTestCall(42, "one"), cursorListed(1)...)
	e := newCursorExecutorHarness(processH2SessionFrames)
	e.openStream = func(string) (cursorStream, error) { return s, nil }
	first, err := cursorClaudeRequest(t.Context(), e, false)
	if err != nil {
		t.Fatal(err)
	}
	collectCursorStream(t, first)
	<-s.writes
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = cursorClaudeRequest(ctx, e, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.writes:
	case <-time.After(2 * time.Second):
		t.Fatal("tool result never reached upstream")
	}
	cancel()
	select {
	case <-s.dead:
	case <-time.After(2 * time.Second):
		close(s.data)
		t.Fatal("canceled resume left the upstream active")
	}
}
