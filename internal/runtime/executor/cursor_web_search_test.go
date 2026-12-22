package executor

import (
	"errors"
	"testing"

	cursorproto "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/cursor/proto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestCursorWebSearchApproval(t *testing.T) {
	// InteractionQuery.web_search_request_query.args.search_term = "nix".
	search := []byte{0x12, 7, 0x0a, 5, 0x0a, 3, 'n', 'i', 'x'}
	id := []byte{0x08, 0xac, 0x02} // 300
	for _, tc := range []struct {
		name   string
		query  []byte
		inline bool
		want   []byte
	}{
		{"default ID", search, false, []byte{0x32, 4, 0x12, 2, 0x0a, 0}},
		{"inline", append(search, id...), true, []byte{0x32, 7, 0x08, 0xac, 2, 0x12, 2, 0x0a, 0}},
		{"unknown query", []byte{0x7a, 0}, true, nil},
		{"search overridden by fetch", append(search, 0x4a, 0), false, nil},
		{"missing arguments", []byte{0x12, 0}, false, nil},
		{"truncated query", search[:4], false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var written []byte
			stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
			stream.inner.data = make(chan []byte, 2)
			var results chan []toolResultInfo
			if tc.inline {
				results = make(chan []toolResultInfo)
				// Park an MCP call before the interaction query arrives.
				stream.inner.data <- cursorproto.FrameConnectMessage([]byte{0x12, 5, 0x5a, 3, 0x0a, 1, 'x'}, 0)
			}
			query := append([]byte{0x3a, byte(len(tc.query))}, tc.query...)
			stream.inner.data <- cursorproto.FrameConnectMessage(query, 0)
			close(stream.inner.data)
			err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, cursorMCPHandler{send: func(...pendingMcpExec) {}}, results, nil, nil)
			if tc.want == nil {
				if err == nil || len(written) != 0 {
					t.Fatalf("expected an error without approval, got %v, %x", err, written)
				}
				return
			}
			if !errors.Is(err, cursorFixtureEOF(tc.inline)) {
				t.Fatal(err)
			}
			flags, payload, n, ok := cursorproto.ParseConnectFrame(written)
			if !ok || flags != 0 || n != len(written) {
				t.Fatalf("expected one approval frame, got %x", written)
			}
			decode := func(data []byte) proto.Message {
				m := dynamicpb.NewMessage(cursorproto.Msg("AgentClientMessage"))
				if err := proto.Unmarshal(data, m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			if !proto.Equal(decode(payload), decode(tc.want)) {
				t.Fatalf("wrote %x, want %x", payload, tc.want)
			}
		})
	}
}

func TestCursorWebFetchRejected(t *testing.T) {
	for _, inline := range []bool{false, true} {
		var written []byte
		stream := &recordingCursorStream{inner: newFakeCursorStream(), capture: &written}
		stream.inner.data = make(chan []byte, 2)
		var results chan []toolResultInfo
		if inline {
			results = make(chan []toolResultInfo)
			stream.inner.data <- cursorTestCall(1, "pending")
		}
		// The embedded schema predates WebFetch. Include skip_approval=true.
		query := cursorTestField(9, []byte{0x0a, 0, 0x10, 1})
		if inline {
			query = append(query, 8, 42)
		}
		stream.inner.data <- cursorproto.FrameConnectMessage(cursorTestField(7, query), 0)
		close(stream.inner.data)
		if err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, cursorMCPHandler{send: func(...pendingMcpExec) {}}, results, nil, nil); !errors.Is(err, cursorFixtureEOF(inline)) {
			t.Fatal(err)
		}
		flags, payload, n, ok := cursorproto.ParseConnectFrame(written)
		if !ok || flags != 0 || n != len(written) {
			t.Fatalf("expected one fetch denial, got %x", written)
		}
		response := cursorReplyFields(t, cursorReplyFields(t, payload)[6])
		fetch := cursorReplyFields(t, response[9])
		if len(fetch) != 1 || len(cursorReplyFields(t, fetch[2])[1]) == 0 || response[2] != nil {
			t.Fatalf("expected only a web fetch rejection, got %x", response)
		}
		if (inline && string(response[1]) != "\x2a") || (!inline && len(response[1]) > 0 && string(response[1]) != "\x00") {
			t.Fatalf("wrong query ID %x", response[1])
		}
	}
}
