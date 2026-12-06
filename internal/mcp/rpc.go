// Package mcp serves diskyard's operations to a language model over the Model
// Context Protocol: JSON-RPC 2.0, one message per line on stdin and stdout
// (Serve), or one message per HTTP request (HandleMessage, used by
// internal/web for POST /mcp).
//
// This file is the transport and knows nothing about diskyard; server.go and
// tools.go answer the methods. Keeping them apart lets the tests drive the
// whole protocol through in-memory pipes.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
)

// MaxLine is the longest message accepted. A longer line is answered with a
// parse error and skipped, rather than read into memory without bound.
const MaxLine = 1 << 20

// JSON-RPC error codes.
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
)

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Message }

// Handler answers one request. It returns a result or an error, not both.
type Handler interface {
	Handle(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

var nullID = json.RawMessage("null")

// line is one message read from the input, or the reason there is none.
type line struct {
	data    []byte
	tooLong bool
	err     error
}

// Serve reads messages from in and writes replies to out until in ends or ctx
// is done. Requests are handled one at a time, in the order they arrive.
// Notifications are never answered. Nothing but protocol messages is written
// to out; diagnostics go to logger.
func Serve(ctx context.Context, in io.Reader, out io.Writer, h Handler, logger *log.Logger) error {
	lines := make(chan line)
	// Reading happens in its own goroutine so that a signal can end Serve
	// while it waits for input. It stops after the first error, EOF included.
	go func() {
		r := bufio.NewReaderSize(in, 64<<10)
		for {
			data, tooLong, err := readLine(r)
			if len(data) > 0 || tooLong {
				select {
				case lines <- line{data: data, tooLong: tooLong}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				select {
				case lines <- line{err: err}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()
	for {
		var l line
		select {
		case <-ctx.Done():
			return nil
		case l = <-lines:
		}
		if l.err != nil {
			if errors.Is(l.err, io.EOF) {
				return nil
			}
			return l.err
		}
		reply := handleLine(ctx, h, l, logger)
		if reply == nil {
			continue
		}
		if _, err := out.Write(append(reply, '\n')); err != nil {
			return err
		}
	}
}

// readLine reads up to a newline. Past MaxLine it keeps reading, to find the
// start of the next message, but stops storing.
func readLine(r *bufio.Reader) (data []byte, tooLong bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			// Room for the line ending, which is trimmed below.
			if len(data)+len(chunk) > MaxLine+2 {
				tooLong, data = true, nil
			} else {
				data = append(data, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		data = bytes.TrimRight(data, "\r\n")
		if len(data) > MaxLine {
			tooLong, data = true, nil
		}
		if !tooLong && len(bytes.TrimSpace(data)) == 0 {
			data = nil
		}
		return data, tooLong, err
	}
}

// HandleMessage answers one whole message, as received over HTTP: the same
// rules as a line on stdin, the same limit included. nil means no reply is
// due (a notification or a response).
func HandleMessage(ctx context.Context, h Handler, data []byte, logger *log.Logger) []byte {
	if len(data) > MaxLine {
		return handleLine(ctx, h, line{tooLong: true}, logger)
	}
	return handleLine(ctx, h, line{data: bytes.TrimSpace(data)}, logger)
}

func errorReply(id json.RawMessage, code int, msg string) []byte {
	return encode(response{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: msg}})
}

// encode marshals a reply. encoding/json escapes control characters in
// strings, so the result never holds a newline.
func encode(r response) []byte {
	data, err := json.Marshal(r)
	if err != nil {
		// Only a result that cannot be marshalled gets here.
		data, _ = json.Marshal(response{JSONRPC: "2.0", ID: r.ID, Error: &RPCError{Code: CodeInternal, Message: "The result could not be encoded."}})
	}
	return data
}

// handleLine answers one message; nil means no reply is due.
func handleLine(ctx context.Context, h Handler, l line, logger *log.Logger) []byte {
	if l.tooLong {
		logger.Printf("refused a message longer than %d bytes", MaxLine)
		return errorReply(nullID, CodeParse, fmt.Sprintf("The message is longer than %d bytes.", MaxLine))
	}
	if !json.Valid(l.data) {
		logger.Printf("refused a message that is not valid JSON")
		return errorReply(nullID, CodeParse, "The message is not valid JSON.")
	}
	// Decoded as a map first, so a missing id (a notification) can be told
	// from "id": null.
	var m map[string]json.RawMessage
	if err := json.Unmarshal(l.data, &m); err != nil {
		// A batch, or a value that is not an object. MCP has no batches.
		return errorReply(nullID, CodeInvalidRequest, "The message must be one JSON-RPC request object.")
	}
	id, hasID := m["id"]
	var method string
	methodErr := json.Unmarshal(m["method"], &method)
	if !hasID {
		if _, ok := m["method"]; ok && methodErr == nil {
			return nil // a notification: never answered
		}
		if _, ok := m["result"]; ok {
			return nil // a response; this server sends no requests
		}
		if _, ok := m["error"]; ok {
			return nil
		}
		return errorReply(nullID, CodeInvalidRequest, "The message is not a JSON-RPC request.")
	}
	if !validID(id) {
		return errorReply(nullID, CodeInvalidRequest, "The request id must be a string or a number.")
	}
	var version string
	if err := json.Unmarshal(m["jsonrpc"], &version); err != nil || version != "2.0" {
		return errorReply(id, CodeInvalidRequest, `The request must have "jsonrpc": "2.0".`)
	}
	if _, ok := m["method"]; !ok || methodErr != nil {
		if _, isResp := m["result"]; isResp {
			return nil
		}
		if _, isResp := m["error"]; isResp {
			return nil
		}
		return errorReply(id, CodeInvalidRequest, "The request must have a method, as a string.")
	}
	result, rerr := h.Handle(ctx, method, m["params"])
	if rerr != nil {
		return errorReply(id, rerr.Code, rerr.Message)
	}
	data, err := json.Marshal(result)
	if err != nil {
		logger.Printf("%s: cannot encode the result: %v", method, err)
		return errorReply(id, CodeInternal, "The result could not be encoded.")
	}
	return encode(response{JSONRPC: "2.0", ID: id, Result: data})
}

// validID accepts what JSON-RPC allows for an id: a string, a number or null.
func validID(id json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(id, &v); err != nil {
		return false
	}
	switch v.(type) {
	case string, float64, nil:
		return true
	}
	return false
}
