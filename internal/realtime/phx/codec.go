// Package phx implements the Phoenix channel wire format (vsn 1.0.0 and 2.0.0).
package phx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	V1 = "1.0.0"
	V2 = "2.0.0"
)

const (
	kindUserBroadcastPush = 3
	kindUserBroadcast     = 4
	encodingBinary        = 0
	encodingJSON          = 1
	pushHeaderLen         = 7
	maxFieldLen           = 255
)

var ErrMalformed = errors.New("malformed message")

type Msg struct {
	JoinRef, Ref *string
	Topic, Event string
	Payload      json.RawMessage // nil for binary user broadcasts
	Bin          *UserBroadcast  // set only for kind 3 input
}

type UserBroadcast struct {
	UserEvent string
	JSON      bool
	Meta      json.RawMessage
	Payload   []byte
}

type wireObject struct {
	JoinRef *string         `json:"join_ref"`
	Ref     *string         `json:"ref"`
	Topic   *string         `json:"topic"`
	Event   *string         `json:"event"`
	Payload json.RawMessage `json:"payload"`
}

func Decode(vsn string, data []byte, binary bool) (Msg, error) {
	switch {
	case binary && vsn == V2:
		return decodeUserBroadcastPush(data)
	case binary:
		return Msg{}, ErrMalformed
	case vsn == V1:
		return decodeObject(data)
	case vsn == V2:
		return decodeArray(data)
	}
	return Msg{}, ErrMalformed
}

func decodeObject(data []byte) (Msg, error) {
	var w wireObject
	if err := json.Unmarshal(data, &w); err != nil || w.Topic == nil || w.Event == nil {
		return Msg{}, ErrMalformed
	}
	return Msg{JoinRef: w.JoinRef, Ref: w.Ref, Topic: *w.Topic, Event: *w.Event, Payload: w.Payload}, nil
}

func decodeArray(data []byte) (Msg, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil || len(parts) != 5 {
		return Msg{}, ErrMalformed
	}
	var m Msg
	if json.Unmarshal(parts[0], &m.JoinRef) != nil ||
		json.Unmarshal(parts[1], &m.Ref) != nil ||
		json.Unmarshal(parts[2], &m.Topic) != nil ||
		json.Unmarshal(parts[3], &m.Event) != nil ||
		bytes.Equal(parts[2], []byte("null")) || bytes.Equal(parts[3], []byte("null")) {
		return Msg{}, ErrMalformed
	}
	m.Payload = parts[4]
	return m, nil
}

func decodeUserBroadcastPush(b []byte) (Msg, error) {
	if len(b) < pushHeaderLen || b[0] != kindUserBroadcastPush {
		return Msg{}, ErrMalformed
	}
	enc := b[6]
	if enc != encodingBinary && enc != encodingJSON {
		return Msg{}, ErrMalformed
	}
	off := pushHeaderLen
	field := func(n int) ([]byte, bool) {
		if len(b)-off < n {
			return nil, false
		}
		f := b[off : off+n]
		off += n
		return f, true
	}
	var parts [5][]byte
	for i := range parts {
		f, ok := field(int(b[1+i]))
		if !ok || !utf8.Valid(f) {
			return Msg{}, ErrMalformed
		}
		parts[i] = f
	}
	m := Msg{Topic: string(parts[2]), Event: "broadcast"}
	if len(parts[0]) > 0 {
		m.JoinRef = ptr(string(parts[0]))
	}
	if len(parts[1]) > 0 {
		m.Ref = ptr(string(parts[1]))
	}
	bin := &UserBroadcast{
		UserEvent: string(parts[3]),
		JSON:      enc == encodingJSON,
		Payload:   bytes.Clone(b[off:]),
	}
	if len(parts[4]) > 0 {
		bin.Meta = bytes.Clone(parts[4])
	}
	m.Bin = bin
	return m, nil
}

func ptr(s string) *string { return &s }

func EncodeText(vsn string, m Msg) ([]byte, error) {
	payload := m.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	switch vsn {
	case V1:
		return json.Marshal(struct {
			JoinRef *string         `json:"join_ref"`
			Ref     *string         `json:"ref"`
			Topic   string          `json:"topic"`
			Event   string          `json:"event"`
			Payload json.RawMessage `json:"payload"`
		}{m.JoinRef, m.Ref, m.Topic, m.Event, payload})
	case V2:
		return json.Marshal([]any{m.JoinRef, m.Ref, m.Topic, m.Event, payload})
	}
	return nil, fmt.Errorf("unsupported vsn %q", vsn)
}

func EncodeUserBroadcast(topic, event string, meta json.RawMessage, payload []byte, jsonPayload bool) ([]byte, error) {
	for name, f := range map[string]int{"topic": len(topic), "event": len(event), "meta": len(meta)} {
		if f > maxFieldLen {
			return nil, fmt.Errorf("%s length %d exceeds %d", name, f, maxFieldLen)
		}
	}
	enc := byte(encodingBinary)
	if jsonPayload {
		enc = encodingJSON
	}
	out := make([]byte, 0, 5+len(topic)+len(event)+len(meta)+len(payload))
	out = append(out, kindUserBroadcast, byte(len(topic)), byte(len(event)), byte(len(meta)), enc)
	out = append(out, topic...)
	out = append(out, event...)
	out = append(out, meta...)
	return append(out, payload...), nil
}
