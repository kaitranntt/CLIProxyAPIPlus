package executor

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	cursorproto "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cursor/proto"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestCursorMultiFieldFrame(t *testing.T) {
	text := func(s string) []byte {
		return cursorTestField(1, cursorTestField(1, cursorTestField(1, []byte(s))))
	}
	payload := bytes.Join([][]byte{
		cursorTestField(2, append([]byte{8, 11}, cursorTestField(9, nil)...)), // diagnostics
		text("before"),
		cursorTestField(4, append([]byte{8, 12}, cursorTestField(2, nil)...)), // get blob
		cursorTestField(3, []byte("checkpoint")),
		cursorTestField(7, []byte{8, 13, 0x12, 2, 0x0a, 0}), // web search
		text("after"),
	}, nil)
	var written []byte
	stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
	stream.inner.data = make(chan []byte, 1)
	stream.inner.data <- cursorproto.FrameConnectMessage(payload, 0)
	close(stream.inner.data)

	var events []string
	onText := func(s string, _ bool) { events = append(events, s) }
	onCheckpoint := func(data []byte) { events = append(events, string(data)) }
	if err := processH2SessionFrames(t.Context(), stream, nil, nil, onText, cursorMCPHandler{}, nil, nil, onCheckpoint); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(events, []string{"before", "checkpoint", "after"}) {
		t.Errorf("unexpected updates: %q", events)
	}
	for i, field := range []protowire.Number{2, 3, 6} { // exec, KV, interaction response
		_, reply, n, ok := cursorproto.ParseConnectFrame(written)
		if !ok {
			t.Fatalf("missing reply %d", i)
		}
		id := cursorReplyFields(t, cursorReplyFields(t, reply)[field])[1]
		if !bytes.Equal(id, []byte{byte(11 + i)}) {
			t.Fatalf("wrong reply %d: %x", i, reply)
		}
		written = written[n:]
	}
	if len(written) != 0 {
		t.Fatalf("extra replies: %x", written)
	}
}

func TestCursorMultiFieldUnknownExecAfterSearch(t *testing.T) {
	search := cursorTestField(7, []byte{8, 13, 0x12, 2, 0x0a, 0})
	unknown := cursorTestField(2, cursorTestField(99, nil))
	var written []byte
	stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
	stream.inner.data = make(chan []byte, 1)
	stream.inner.data <- cursorproto.FrameConnectMessage(append(search, unknown...), 0)
	close(stream.inner.data)
	err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, cursorMCPHandler{}, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "unsupported Cursor exec request field 99") || len(written) != 0 {
		t.Fatalf("expected unsupported exec without approval, got %v, %x", err, written)
	}
}

func TestCursorEmptyMCPToolCallDoesNotCountAsNative(t *testing.T) {
	stream := newFakeCursorStream()
	stream.data = make(chan []byte, 4)
	stream.data <- cursorListed(2)
	started := cursorTestField(2, cursorTestField(2, cursorTestField(15, nil)))
	stream.data <- cursorproto.FrameConnectMessage(cursorTestField(1, started), 0)
	stream.data <- cursorTestCall(42, "one")
	stream.data <- cursorTestCall(43, "two")
	close(stream.data)
	var calls []pendingMcpExec
	handler := cursorMCPHandler{parallel: true, send: func(batch ...pendingMcpExec) { calls = batch }}
	if err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, handler, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0].ExecMsgId != 42 || calls[1].ExecMsgId != 43 {
		t.Fatalf("expected both calls in one batch, got %+v", calls)
	}
}
