package executor

import (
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
		{"web fetch", []byte{0x4a, 0}, false, nil},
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
			if err := processH2SessionFrames(t.Context(), stream, nil, nil, nil, func(pendingMcpExec) {}, results, nil, nil); err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if len(written) != 0 {
					t.Fatalf("unexpected approval: %x", written)
				}
				return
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
