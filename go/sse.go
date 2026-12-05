package kynon

// The chat stream's events and the server-sent-events frame parser (sdk-design §5; x-sdk.stream in the contract).
//
// A frame is `event: <name>` and `data: <json>`. A token's data is a BARE JSON STRING (`event: message`, `data: "Hel"`)
// and becomes a *MessageEvent; every other frame's data is an object carrying its own `type`. An event type this SDK
// does not know arrives as *UnknownEvent, so an older SDK keeps working when the server adds one.

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"iter"
	"strings"
)

// UnknownEvent is a chat event whose type this SDK does not know (or whose data did not fit its type): its raw data.
type UnknownEvent struct {
	Type string
	Data map[string]any
}

// EventType is the unknown event's own type.
func (e *UnknownEvent) EventType() string { return e.Type }

// SSEEvent is a frame of any other event stream (a run's events, a session's): its `event:` name, parsed data and `id:`.
type SSEEvent struct {
	Event string
	Data  any // the parsed JSON, or the raw text when it is not JSON
	ID    string
}

type frame struct{ event, data, id string }

// frameParser is the SSE line grammar, one line at a time.
type frameParser struct {
	event, id string
	data      []string
	has       bool
}

func (p *frameParser) end() (frame, bool) {
	f, ok := frame{p.event, strings.Join(p.data, "\n"), p.id}, len(p.data) > 0
	p.event, p.id, p.data = "", "", nil
	return f, ok
}

func (p *frameParser) feed(line string) (frame, bool) {
	if line == "" {
		return p.end()
	}
	if strings.HasPrefix(line, ":") { // a comment: the server's heartbeat
		return frame{}, false
	}
	name, value, _ := strings.Cut(line, ":")
	value = strings.TrimPrefix(value, " ")
	switch name {
	case "data":
		p.data = append(p.data, value)
	case "event":
		p.event = value
	case "id":
		p.id = value
	}
	return frame{}, false
}

// frames yields the frames of an SSE body.
func frames(r io.Reader) iter.Seq2[frame, error] {
	return func(yield func(frame, error) bool) {
		br := bufio.NewReader(r)
		var p frameParser
		for {
			line, err := br.ReadString('\n')
			if line != "" || err == nil {
				if f, ok := p.feed(strings.TrimRight(line, "\r\n")); ok && !yield(f, nil) {
					return
				}
			}
			if err != nil {
				if f, ok := p.end(); ok && !yield(f, nil) {
					return
				}
				if err != io.EOF {
					yield(frame{}, err)
				}
				return
			}
		}
	}
}

// chatEvent is one chat frame as a typed event.
func chatEvent(event, data string) ChatEvent {
	if data == "[DONE]" {
		return &DoneEvent{Type: "done"}
	}
	var parsed any
	if json.Unmarshal([]byte(data), &parsed) != nil {
		parsed = data
	}
	obj, ok := parsed.(map[string]any)
	if !ok { // a token: the bare string
		text, isString := parsed.(string)
		if !isString {
			text = data
		}
		return &MessageEvent{Type: "message", Content: text}
	}
	typ, _ := obj["type"].(string)
	if typ == "" {
		typ = event
		if typ == "" {
			typ = "unknown"
		}
		obj["type"] = typ
	}
	ev := newChatEvent(typ)
	if ev == nil {
		return &UnknownEvent{Type: typ, Data: obj}
	}
	if err := json.Unmarshal([]byte(data), ev); err != nil {
		return &UnknownEvent{Type: typ, Data: obj}
	}
	return ev
}

func sseEvent(f frame) SSEEvent {
	var parsed any
	if json.Unmarshal([]byte(f.data), &parsed) != nil {
		parsed = f.data
	}
	return SSEEvent{Event: f.event, Data: parsed, ID: f.id}
}

// streamChat yields the chat stream's typed events. It is never re-sent: a stream that drops, or ends without its done,
// yields a *StreamInterruptedError (whose TurnID is the stream's first frame, when it arrived). Breaking out of the loop
// closes the stream.
func streamChat(ctx context.Context, c *Client, op *operation, req request) iter.Seq2[ChatEvent, error] {
	return func(yield func(ChatEvent, error) bool) {
		resp, err := c.do(ctx, op, req, true)
		if err != nil {
			yield(nil, err)
			return
		}
		defer resp.Body.Close()
		turnID, done := "", false
		for f, err := range frames(resp.Body) {
			if err != nil {
				yield(nil, &StreamInterruptedError{Op: op.name, TurnID: turnID, Err: err})
				return
			}
			ev := chatEvent(f.event, f.data)
			switch e := ev.(type) {
			case *TurnEvent:
				turnID = e.TurnID
			case *DoneEvent:
				done = true
			}
			if !yield(ev, nil) {
				return
			}
		}
		if !done {
			yield(nil, &StreamInterruptedError{Op: op.name, TurnID: turnID})
		}
	}
}

// streamSSE yields the frames of any other event stream.
func streamSSE(ctx context.Context, c *Client, op *operation, req request) iter.Seq2[SSEEvent, error] {
	return func(yield func(SSEEvent, error) bool) {
		resp, err := c.do(ctx, op, req, true)
		if err != nil {
			yield(SSEEvent{}, err)
			return
		}
		defer resp.Body.Close()
		for f, err := range frames(resp.Body) {
			if err != nil {
				yield(SSEEvent{}, &StreamInterruptedError{Op: op.name, Err: err})
				return
			}
			if !yield(sseEvent(f), nil) {
				return
			}
		}
	}
}
