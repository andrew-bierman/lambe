package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// relayMessages copies newline-delimited JSON-RPC messages from in to out.
// The SDK ends the session at the first line it cannot decode, which would
// cost the client every tool over one bad message. Such a line is answered
// with a JSON-RPC error on replies instead, and the session continues.
func relayMessages(out io.Writer, in io.Reader, replies io.Writer) error {
	r := bufio.NewReader(in)
	var batches bool
	for {
		line, tooLong, err := readLine(r, mcp.DefaultMaxLineLength-1)
		if line = bytes.TrimSpace(line); len(line) > 0 || tooLong {
			reject := &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "message is too large"}
			if !tooLong {
				reject = checkMessage(line, &batches)
			}
			if reject != nil {
				writeRejection(replies, line, reject)
			} else if _, werr := out.Write(append(line, '\n')); werr != nil {
				return werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// readLine reads through the next newline or the end of the stream. A line
// over limit bytes is consumed but not returned. Returned slices reserve one
// trailing capacity byte so relayMessages can append '\n' without reallocating.
func readLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	for {
		part, err := r.ReadSlice('\n')
		if tooLong = tooLong || len(line)+len(part) > limit; tooLong {
			line = nil
		} else if line == nil && !errors.Is(err, bufio.ErrBufferFull) {
			if len(part) > 0 {
				line = make([]byte, len(part), len(part)+1)
				copy(line, part)
			}
		} else {
			line = append(line, part...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, tooLong, err
		}
	}
}

// checkMessage reports why the SDK would refuse line, or nil. batches tracks
// whether the protocol version the client asked for has JSON-RPC batches;
// 2025-06-18 removed them.
func checkMessage(line []byte, batches *bool) *jsonrpc.Error {
	if !json.Valid(line) {
		return &jsonrpc.Error{Code: jsonrpc.CodeParseError, Message: "message is not one line of valid JSON"}
	}
	invalid := func(message string) *jsonrpc.Error {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: message}
	}
	if line[0] != '[' {
		msg, err := jsonrpc.DecodeMessage(line)
		if err != nil {
			return invalid(err.Error())
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.Method == "initialize" {
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &params) // the SDK reports bad params
			*batches = params.ProtocolVersion == "2024-11-05" || params.ProtocolVersion == "2025-03-26"
		}
		return nil
	}
	if !*batches {
		return invalid("this protocol version has no JSON-RPC batches")
	}
	var batch []json.RawMessage
	if err := json.Unmarshal(line, &batch); err != nil || len(batch) == 0 {
		return invalid("empty batch")
	}
	seen := map[jsonrpc.ID]bool{}
	for _, raw := range batch {
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return invalid(err.Error())
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			if seen[req.ID] {
				return invalid("duplicate id in batch")
			}
			seen[req.ID] = true
		}
	}
	return nil
}

var jsonIDLeadBytes = []byte(`"-0123456789`)

// writeRejection answers a refused line. The id is the request's own when it
// is readable, so the caller does not wait for an answer, and null otherwise.
func writeRejection(w io.Writer, line []byte, reject *jsonrpc.Error) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	id := json.RawMessage("null")
	if json.Unmarshal(line, &req) == nil && req.Method != "" && len(req.ID) > 0 && bytes.IndexByte(jsonIDLeadBytes, req.ID[0]) >= 0 {
		id = req.ID
	}
	reply, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *jsonrpc.Error  `json:"error"`
	}{"2.0", id, reject})
	if err == nil {
		_, _ = w.Write(append(reply, '\n')) // a client that stopped reading is found by the SDK
	}
}

// lockedWriter keeps rejections and the SDK's own messages, each one Write,
// from interleaving.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// Write forwards one whole message.
func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
