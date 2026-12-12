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

func TestCursorParallelMCP(t *testing.T) {
	for _, layout := range []string{"together", "split"} {
		t.Run(layout, func(t *testing.T) {
			var written []byte
			stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
			stream.inner.data = make(chan []byte, 4)
			one, two := cursorTestCall(42, "one"), cursorTestCall(43, "two")
			if layout == "together" {
				stream.inner.data <- append(one, two...)
			} else {
				stream.inner.data <- one
				stream.inner.data <- two[:3]
				stream.inner.data <- two[3:]
			}
			// Only submit results after the processor has consumed both calls.
			stream.inner.data <- cursorproto.FrameConnectMessage(cursorTestField(3, []byte("checkpoint")), 0)
			ready := make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			results := make(chan []toolResultInfo)
			calls := make(chan pendingMcpExec, 2)
			done := make(chan error, 1)
			go func() {
				done <- processH2SessionFrames(ctx, stream, nil, nil, nil, func(call pendingMcpExec) {
					calls <- call
				}, results, nil, func([]byte) { close(ready) })
			}()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal("checkpoint was not processed")
			}
			var history []toolResultInfo
			for _, name := range []string{"one", "two"} {
				select {
				case call := <-calls:
					if call.ToolCallId != normalizeToolCallID(name) {
						t.Fatalf("wrong call: %+v", call)
					}
					history = append(history, toolResultInfo{ToolCallId: call.ToolCallId, Content: "result-" + name})
				case err := <-done:
					t.Fatalf("ended before %s: %v", name, err)
				case <-ctx.Done():
					t.Fatalf("missing call %s", name)
				}
				select {
				case results <- history:
				case <-ctx.Done():
					t.Fatalf("result for %s not consumed", name)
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
	stream.data <- append(cursorTestCall(42, "one"), cursorproto.FrameConnectMessage(unknown, 0)...)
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
