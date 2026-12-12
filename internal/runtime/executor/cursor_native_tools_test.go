package executor

import (
	"bytes"
	"errors"
	"testing"

	cursorproto "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cursor/proto"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestCursorNativeToolRejections(t *testing.T) {
	field := func(n protowire.Number, data []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), data)
	}
	// Field numbers from Cursor's wire protocol, independent of the encoder.
	for _, tc := range []struct {
		name                    string
		request, result, denied protowire.Number
	}{
		{"shell", 2, 2, 4},
		{"stream", 14, 14, 5},
		{"background", 16, 16, 3},
		{"stdin", 23, 23, 2},
		{"read", 7, 7, 3},
		{"write", 3, 3, 6},
		{"delete", 4, 4, 6},
		{"ls", 8, 8, 3},
		{"grep", 5, 5, 2},
		{"fetch", 20, 20, 2},
		{"redacted read", 29, 29, 3},
		{"mini bash", 52, 55, 4},
	} {
		for _, inline := range []bool{false, true} {
			name := tc.name
			if inline {
				name += "/awaiting MCP"
			}
			t.Run(name, func(t *testing.T) {
				var written []byte
				stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
				stream.inner.data = make(chan []byte, 2)
				var results chan []toolResultInfo
				var prefix []byte
				if inline {
					results = make(chan []toolResultInfo)
					call := field(2, field(11, field(1, []byte("lookup"))))
					prefix = cursorproto.FrameConnectMessage(call, 0)
					if tc.request != 14 {
						stream.inner.data <- prefix
						prefix = nil
					}
				}
				args := field(1, []byte("example"))
				if tc.request == 14 {
					args = append(args, field(2, []byte("/work"))...)
				}
				exec := append([]byte{8, 42}, field(19, nil)...) // span context
				exec = append(exec, field(tc.request, args)...)
				exec = append(exec, field(15, []byte("exec-id"))...)
				// The shell request can share the HTTP/2 chunk with the MCP call.
				stream.inner.data <- append(prefix, cursorproto.FrameConnectMessage(field(2, exec), 0)...)
				close(stream.inner.data)

				calls := 0
				err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, cursorMCPHandler{send: func(batch ...pendingMcpExec) {
					calls += len(batch)
				}}, results, nil, nil)
				if !errors.Is(err, cursorFixtureEOF(inline)) || calls > 1 || (calls == 1) != inline {
					t.Fatalf("MCP calls = %d, error = %v", calls, err)
				}
				flags, payload, n, ok := cursorproto.ParseConnectFrame(written)
				if !ok || flags != 0 || n != len(written) {
					t.Fatalf("expected one rejection frame, got %x", written)
				}
				reply := cursorReplyFields(t, cursorReplyFields(t, payload)[2])
				if len(reply) != 3 || !bytes.Equal(reply[1], []byte{42}) || string(reply[15]) != "exec-id" {
					t.Fatalf("wrong exec identifiers: %x", reply)
				}
				denied := cursorReplyFields(t, reply[tc.result])[tc.denied]
				if !bytes.Contains(denied, []byte("MCP")) {
					t.Fatalf("missing rejection directing Cursor to MCP: %x", reply)
				}
				if tc.request == 14 {
					shell := cursorReplyFields(t, denied)
					if string(shell[1]) != "example" || string(shell[2]) != "/work" {
						t.Fatalf("lost shell context: %x", shell)
					}
				}
			})
		}
	}
}

func cursorReplyFields(t *testing.T, data []byte) map[protowire.Number][]byte {
	t.Helper()
	fields := make(map[protowire.Number][]byte)
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeField(data)
		if n < 0 {
			t.Fatal(protowire.ParseError(n))
		}
		value := data[protowire.SizeTag(num):n]
		if typ == protowire.BytesType {
			value, _ = protowire.ConsumeBytes(value)
		}
		fields[num] = value
		data = data[n:]
	}
	return fields
}
