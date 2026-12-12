package executor

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	cursorproto "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cursor/proto"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

func cursorTestField(num protowire.Number, data []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), data)
}

func cursorTestCall(id byte, call string) []byte {
	args := append(cursorTestField(1, []byte("lookup")), cursorTestField(3, []byte(call))...)
	exec := append([]byte{8, id}, cursorTestField(11, args)...)
	exec = append(exec, cursorTestField(15, []byte("exec-"+call))...)
	return cursorproto.FrameConnectMessage(cursorTestField(2, exec), 0)
}

func cursorListed(count byte) []byte {
	return cursorproto.FrameConnectMessage(cursorTestField(1, cursorTestField(27, []byte{8, count})), 0)
}

func TestCursorToolBatchResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		format  sdktranslator.Format
		payload string
		want    int
	}{
		{"responses", sdktranslator.FormatOpenAIResponse, `{"input":"test","parallel_tool_calls":true}`, 2},
		{"chat", sdktranslator.FormatOpenAI, `{"messages":[{"role":"user","content":"test"}]}`, 2},
		{"messages", sdktranslator.FormatClaude, `{"messages":[{"role":"user","content":"test"}]}`, 2},
		{"responses serial", sdktranslator.FormatOpenAIResponse, `{"input":"test","parallel_tool_calls":false}`, 1},
		{"messages serial", sdktranslator.FormatClaude, `{"messages":[{"role":"user","content":"test"}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCursorExecutorHarness(processH2SessionFrames)
			e.openStream = func(string) (cursorStream, error) {
				stream := newFakeCursorStream()
				stream.data = make(chan []byte, 3)
				stream.data <- cursorTestCall(42, "one")
				stream.data <- cursorListed(2)
				stream.data <- cursorTestCall(43, "two")
				close(stream.data)
				return stream, nil
			}
			req := cliproxyexecutor.Request{Model: "cursor-test-model", Payload: []byte(tc.payload)}
			opts := cliproxyexecutor.Options{SourceFormat: tc.format, OriginalRequest: req.Payload}
			res, err := e.Execute(t.Context(), cursorTestAuth(), req, opts)
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range []string{"one", "two"} {
				if bytes.Contains(res.Payload, []byte(normalizeToolCallID(id))) != (i < tc.want) {
					t.Fatalf("expected %d calls, got %s", tc.want, res.Payload)
				}
			}
		})
	}
}

func TestCursorRejectsPartialOrDuplicateResults(t *testing.T) {
	calls := []pendingMcpExec{{ToolCallId: "one"}, {ToolCallId: "two"}}
	for _, results := range [][]toolResultInfo{
		{{ToolCallId: "one"}},
		{{ToolCallId: "two"}, {ToolCallId: "one"}, {ToolCallId: "two"}},
	} {
		if _, err := matchCursorResults(calls, results); err == nil {
			t.Fatalf("unexpectedly accepted %v", results)
		}
	}
}

func TestCursorParallelMCP(t *testing.T) {
	one, two := cursorTestCall(42, "one"), cursorTestCall(43, "two")
	heartbeat := cursorproto.FrameConnectMessage(cursorTestField(1, cursorTestField(13, nil)), 0)
	native := cursorproto.FrameConnectMessage(cursorTestField(1, cursorTestField(2, cursorTestField(2, cursorTestField(44, nil)))), 0)
	for _, tc := range []struct {
		name     string
		frames   [][]byte
		parallel bool
		width    int
	}{
		{"listed last", [][]byte{append(one, two...), cursorListed(2)}, true, 2},
		{"listed first", [][]byte{cursorListed(2), one, two[:3], two[3:]}, true, 2},
		{"mixed native", [][]byte{native, one, cursorListed(3), two}, true, 2},
		{"late group", [][]byte{one, cursorListed(1), two, cursorListed(1)}, true, 1},
		{"opt out", [][]byte{one, two, cursorListed(2)}, false, 1},
		{"missing marker", [][]byte{one, heartbeat, two, heartbeat}, true, 1},
		{"listed after heartbeat fallback", [][]byte{one, heartbeat, two, cursorListed(2)}, true, 1},
		{"partial after heartbeat fallback", [][]byte{one, heartbeat, cursorUpdate(7, nil), two, cursorListed(2)}, true, 1},
		{"native-only fallback", [][]byte{native, cursorUpdate(17, nil), cursorListed(1), one, two, cursorListed(2)}, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var written []byte
			stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
			stream.inner.data = make(chan []byte, len(tc.frames)+1)
			for _, frame := range tc.frames {
				stream.inner.data <- frame
			}
			// Only submit results after the processor has consumed both calls.
			stream.inner.data <- cursorproto.FrameConnectMessage(cursorTestField(3, []byte("checkpoint")), 0)
			ready := make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			results := make(chan []toolResultInfo)
			calls := make(chan []pendingMcpExec, 2)
			done := make(chan error, 1)
			go func() {
				handler := cursorMCPHandler{parallel: tc.parallel, send: func(batch ...pendingMcpExec) { calls <- batch }}
				done <- processH2SessionFrames(ctx, stream, nil, nil, nil, handler, results, nil, func([]byte) { close(ready) })
			}()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal("checkpoint was not processed")
			}
			history := []toolResultInfo{
				{ToolCallId: "older", Content: "old"},
				{ToolCallId: normalizeToolCallID("two"), Content: "result-two"},
				{ToolCallId: normalizeToolCallID("one"), Content: "result-one"},
			}
			for i := 0; i < 2; i += tc.width {
				var batch []pendingMcpExec
				select {
				case batch = <-calls:
					if len(batch) != tc.width {
						t.Fatalf("unexpected batch: %+v", batch)
					}
				case err := <-done:
					t.Fatalf("ended before batch %d: %v", i, err)
				case <-ctx.Done():
					t.Fatalf("missing batch %d", i)
				}
				matched, err := matchCursorResults(batch, history)
				if err != nil {
					t.Fatal(err)
				}
				select {
				case results <- matched:
				case <-ctx.Done():
					t.Fatalf("batch %d not consumed", i)
				}
			}
			close(stream.inner.data)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for i, name := range []string{"one", "two"} {
				_, payload, n, ok := cursorproto.ParseConnectFrame(written)
				if !ok {
					t.Fatalf("no response to %s", name)
				}
				reply := cursorReplyFields(t, cursorReplyFields(t, payload)[2])
				if !bytes.Equal(reply[1], []byte{byte(42 + i)}) || string(reply[15]) != "exec-"+name || !bytes.Contains(reply[11], []byte("result-"+name)) {
					t.Fatalf("misrouted %s: %x", name, reply)
				}
				written = written[n:]
			}
			if len(written) != 0 {
				t.Fatalf("extra replies: %x", written)
			}
		})
	}
}

func TestCursorUnsupportedWhileParked(t *testing.T) {
	stream := newFakeCursorStream()
	stream.data = make(chan []byte, 1)
	unknown := cursorTestField(2, append(cursorTestField(19, nil), cursorTestField(99, nil)...))
	listed := append(cursorTestCall(42, "one"), cursorListed(1)...)
	stream.data <- append(listed, cursorproto.FrameConnectMessage(unknown, 0)...)
	close(stream.data)
	e := newCursorExecutorHarness(processH2SessionFrames)
	e.openStream = func(string) (cursorStream, error) { return stream, nil }
	request := func(payload string) []cliproxyexecutor.StreamChunk {
		req := cliproxyexecutor.Request{Model: "cursor-test-model", Payload: []byte(payload)}
		res, err := e.ExecuteStream(t.Context(), cursorTestAuth(), req, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("claude"), OriginalRequest: req.Payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		return collectCursorStream(t, res)
	}
	first := request(`{"model":"cursor-test-model","stream":true,"messages":[{"role":"user","content":"test"}]}`)
	id := normalizeToolCallID("one")
	if !strings.Contains(cursorStreamPayload(first), id) {
		t.Fatal("missing initial call")
	}
	select {
	case <-stream.dead:
	case <-time.After(2 * time.Second):
		t.Fatal("unsupported request left the stream open")
	}
	next := request(`{"model":"cursor-test-model","stream":true,"messages":[{"role":"user","content":"test"},{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"done"}]}]}`)
	if len(next) != 1 || next[0].Err == nil || !strings.Contains(next[0].Err.Error(), "99") {
		t.Fatalf("missing unsupported request error: %+v", next)
	}
}
