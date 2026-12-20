package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

const (
	gatewayEventLimit  = 256 << 10
	gatewayStreamLimit = 8 << 20
)

type gatewayStreamFrame struct {
	Message      json.RawMessage  `json:"message"`
	ToolCalls    json.RawMessage  `json:"tool_calls"`
	FunctionCall json.RawMessage  `json:"function_call"`
	Error        *json.RawMessage `json:"error"`
	Choices      []*struct {
		Error        *json.RawMessage `json:"error"`
		Index        json.RawMessage  `json:"index"`
		Message      json.RawMessage  `json:"message"`
		ToolCalls    json.RawMessage  `json:"tool_calls"`
		FunctionCall json.RawMessage  `json:"function_call"`
		Delta        *struct {
			Error        *json.RawMessage  `json:"error"`
			Role         string            `json:"role"`
			Content      string            `json:"content"`
			ToolCalls    []json.RawMessage `json:"tool_calls"`
			FunctionCall *json.RawMessage  `json:"function_call"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     *int `json:"prompt_tokens"`
		CompletionTokens *int `json:"completion_tokens"`
	} `json:"usage"`
}

type gatewayStreamResult struct {
	text   strings.Builder
	usage  pipedRunUsage
	reason string
	stop   bool
}

func readGatewayStream(body io.Reader, output io.Writer) (string, string, pipedRunUsage, error) {
	state := gatewayStreamResult{usage: pipedRunUsage{Estimated: true}}
	// Bound total wire bytes and each event, even if the gateway ignores max_tokens.
	reader := &io.LimitedReader{R: body, N: gatewayStreamLimit + 1}
	err := consumeGatewayEvents(reader, output, &state)
	return state.text.String(), state.reason, state.usage, err
}

func consumeGatewayEvents(reader *io.LimitedReader, output io.Writer, state *gatewayStreamResult) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), gatewayEventLimit)
	scanner.Split(gatewayEventLineSplitter())
	var data strings.Builder
	var event string
	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\uFEFF")
			firstLine = false
		}
		if line != "" {
			field, value, _ := strings.Cut(line, ":")
			if field == "event" {
				event = strings.TrimPrefix(value, " ")
			}
			if field == "data" {
				if data.Len()+len(value)+1 > gatewayEventLimit {
					return gatewayRequestFailure("gateway completion event exceeded its size limit")
				}
				data.WriteString(strings.TrimPrefix(value, " "))
				data.WriteByte('\n')
			}
			continue
		}
		if event == "error" {
			return gatewayRequestFailure("gateway reported a completion error")
		}
		event = ""
		if data.Len() == 0 {
			continue
		}
		payload := strings.Trim(data.String(), " \t\r\n")
		data.Reset()
		if reader.N == 0 {
			return gatewayRequestFailure("gateway completion exceeded its size limit")
		}
		if payload == "[DONE]" {
			state.stop = true
			break
		}
		if err := state.acceptFrame(output, payload); err != nil {
			return err
		}
	}
	if event == "error" || scanner.Err() != nil || reader.N == 0 || data.Len() != 0 || !state.stop || strings.TrimSpace(state.text.String()) == "" {
		return gatewayRequestFailure("gateway did not return a complete assistant answer")
	}
	return nil
}

func (state *gatewayStreamResult) acceptFrame(output io.Writer, payload string) error {
	var frame gatewayStreamFrame
	raw := []byte(payload)
	if !validGatewayJSON(raw) || json.Unmarshal(raw, &frame) != nil {
		return gatewayRequestFailure("invalid gateway completion frame")
	}
	if frame.Error != nil || frame.Message != nil || frame.ToolCalls != nil || frame.FunctionCall != nil {
		return gatewayRequestFailure("gateway reported a completion error")
	}
	if usage := frame.Usage; usage != nil {
		if usage.PromptTokens == nil || usage.CompletionTokens == nil || *usage.PromptTokens < 0 || *usage.CompletionTokens < 0 {
			return gatewayRequestFailure("invalid gateway usage")
		}
		state.usage = pipedRunUsage{TokensIn: *usage.PromptTokens, TokensOut: *usage.CompletionTokens}
	} else if len(frame.Choices) == 0 {
		return gatewayRequestFailure("invalid gateway completion frame")
	}
	if len(frame.Choices) == 0 {
		return nil
	}
	choice := frame.Choices[0]
	if len(frame.Choices) != 1 || choice == nil || state.stop ||
		(choice.Index != nil && string(choice.Index) != "0") ||
		choice.Error != nil || choice.Message != nil || choice.ToolCalls != nil || choice.FunctionCall != nil ||
		(choice.Delta == nil && choice.FinishReason == "") {
		return gatewayRequestFailure("unexpected choice in gateway completion")
	}
	if delta := choice.Delta; delta != nil {
		if delta.Error != nil {
			return gatewayRequestFailure("gateway reported a delta error")
		}
		if delta.Role != "" && delta.Role != "assistant" {
			return gatewayRequestFailure("gateway returned an unexpected completion role")
		}
		if len(delta.ToolCalls) != 0 || delta.FunctionCall != nil {
			return gatewayRequestFailure("gateway returned unsupported tool calls")
		}
		if delta.Content != "" {
			state.text.WriteString(delta.Content)
			if _, err := io.WriteString(output, delta.Content); err != nil {
				return ExitCodeError{Code: ExitErrIO, Message: "could not write gateway completion"}
			}
		}
	}
	switch choice.FinishReason {
	case "":
		return nil
	case "stop":
		state.stop = true
		return nil
	case "length":
		state.reason = "output_cap"
		return gatewayRequestFailure("gateway completion reached the output limit")
	default:
		return gatewayRequestFailure("gateway completion ended without an answer")
	}
}

// SSE accepts CR, LF, and CRLF. A final CR completes its line immediately,
// even if a peer holds the connection open. Skip its optional LF on the next read.
func gatewayEventLineSplitter() bufio.SplitFunc {
	skipLF := false
	return func(data []byte, atEOF bool) (int, []byte, error) {
		start := 0
		if skipLF && len(data) > 0 {
			skipLF = false
			if data[0] == '\n' {
				start = 1
			}
		}
		index := bytes.IndexAny(data[start:], "\r\n")
		if index < 0 {
			if atEOF && len(data) > start {
				return len(data), data[start:], nil
			}
			return start, nil, nil
		}
		end := start + index
		skipLF = data[end] == '\r'
		return end + 1, data[start:end], nil
	}
}
