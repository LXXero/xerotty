package guimcp

import (
	"bytes"
	"encoding/json"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func okResp(id json.RawMessage, payload any) *rpcResponse {
	raw, _ := json.Marshal(payload)
	return &rpcResponse{JSONRPC: "2.0", ID: id, Result: raw}
}

func rpcErrResp(id json.RawMessage, code int, msg string) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

// decodeArgs decodes a tool's arguments and refuses any name the tool
// does not take, so a misspelled or unsupported argument is an error
// instead of being dropped.
func decodeArgs(params json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
