package gateway

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/instancez/instancez/internal/realtime"
	"github.com/instancez/instancez/internal/realtime/phx"
)

var errBinaryOnV1 = errors.New("binary broadcast cannot be sent on vsn 1.0.0")

type outFrame struct {
	data   []byte
	binary bool
}

// assembled builds per-recipient frames from one outbound message; not safe for concurrent use.
type assembled struct {
	m         realtime.Outbound
	eventJSON []byte
	bc        *broadcastParts
	bcErr     error
	v1Payload []byte
	kind4     map[string]kind4Frame
	warned    bool
	meta      *msgMeta
}

type msgMeta struct {
	ID       string `json:"id"`
	Replayed bool   `json:"replayed"`
}

// idMeta returns the message id and replay flag, or nil when meta carries no id.
func (a *assembled) idMeta() *msgMeta {
	if a.meta == nil {
		a.meta = &msgMeta{}
		if len(a.m.Meta) > 0 && json.Unmarshal(a.m.Meta, a.meta) != nil {
			*a.meta = msgMeta{}
		}
	}
	if a.meta.ID == "" {
		return nil
	}
	return a.meta
}

type kind4Frame struct {
	data []byte
	err  error
}

type broadcastParts struct {
	event   string
	payload json.RawMessage
	bin     []byte
	isBin   bool
}

func newAssembled(m realtime.Outbound) *assembled {
	return &assembled{m: m, eventJSON: appendJSONString(nil, m.Event)}
}

func (a *assembled) frame(vsn string, r realtime.Recipient) (outFrame, error) {
	if vsn != phx.V1 && vsn != phx.V2 {
		return outFrame{}, fmt.Errorf("unsupported vsn %q", vsn)
	}
	switch a.m.Event {
	case "broadcast":
		return a.broadcast(vsn, r)
	case "postgres_changes":
		data := a.data()
		buf := a.head(make([]byte, 0, 96+len(data)+len(r.Topic)+8*len(r.IDs)), vsn, r)
		buf = append(buf, `{"ids":[`...)
		for i, id := range r.IDs {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = strconv.AppendInt(buf, int64(id), 10)
		}
		buf = append(buf, `],"data":`...)
		buf = append(buf, data...)
		return outFrame{data: tail(append(buf, '}'), vsn)}, nil
	}
	data := a.data()
	buf := a.head(make([]byte, 0, 80+len(data)+len(r.Topic)), vsn, r)
	return outFrame{data: tail(append(buf, data...), vsn)}, nil
}

func (a *assembled) data() []byte {
	if len(a.m.Data) == 0 {
		return []byte("{}")
	}
	return a.m.Data
}

var (
	v1Seps = [5]string{`{"join_ref":`, `,"ref":`, `,"topic":`, `,"event":`, `,"payload":`}
	v2Seps = [5]string{`[`, `,`, `,`, `,`, `,`}
)

func (a *assembled) head(buf []byte, vsn string, r realtime.Recipient) []byte {
	seps := &v2Seps
	if vsn == phx.V1 {
		seps = &v1Seps
	}
	buf = append(buf, seps[0]...)
	buf = appendOptString(buf, r.JoinRef)
	buf = append(buf, seps[1]...)
	buf = appendOptString(buf, r.Ref)
	buf = append(buf, seps[2]...)
	buf = appendJSONString(buf, r.Topic)
	buf = append(buf, seps[3]...)
	buf = append(buf, a.eventJSON...)
	return append(buf, seps[4]...)
}

func tail(buf []byte, vsn string) []byte {
	if vsn == phx.V1 {
		return append(buf, '}')
	}
	return append(buf, ']')
}

func (a *assembled) broadcast(vsn string, r realtime.Recipient) (outFrame, error) {
	if a.bc == nil && a.bcErr == nil {
		a.bc, a.bcErr = parseBroadcast(a.m)
	}
	if a.bcErr != nil {
		return outFrame{}, a.bcErr
	}
	if vsn == phx.V1 {
		if a.bc.isBin {
			return outFrame{}, errBinaryOnV1
		}
		if a.v1Payload == nil {
			p := append([]byte(`{"type":"broadcast","event":`), appendJSONString(nil, a.bc.event)...)
			p = append(append(p, `,"payload":`...), a.bc.payload...)
			if len(a.m.Meta) > 0 {
				p = append(append(p, `,"meta":`...), a.m.Meta...)
			}
			a.v1Payload = append(p, '}')
		}
		buf := a.head(make([]byte, 0, 80+len(a.v1Payload)+len(r.Topic)), vsn, r)
		return outFrame{data: tail(append(buf, a.v1Payload...), vsn)}, nil
	}
	k, ok := a.kind4[r.Topic]
	if !ok {
		payload, isJSON := []byte(a.bc.payload), true
		if a.bc.isBin {
			payload, isJSON = a.bc.bin, false
		}
		k.data, k.err = phx.EncodeUserBroadcast(r.Topic, a.bc.event, a.m.Meta, payload, isJSON)
		if a.kind4 == nil {
			a.kind4 = map[string]kind4Frame{}
		}
		a.kind4[r.Topic] = k
	}
	if k.err != nil {
		return outFrame{}, k.err
	}
	return outFrame{data: k.data, binary: true}, nil
}

func parseBroadcast(m realtime.Outbound) (*broadcastParts, error) {
	var d struct {
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return nil, fmt.Errorf("broadcast data: %w", err)
	}
	if d.Event == "" {
		return nil, errors.New("broadcast data has no event")
	}
	if len(m.Meta) > 0 && !json.Valid(m.Meta) {
		return nil, errors.New("broadcast meta is not JSON")
	}
	bc := &broadcastParts{event: d.Event, payload: d.Payload}
	if m.Binary || m.BinaryB64 != "" {
		bin, err := base64.StdEncoding.DecodeString(m.BinaryB64)
		if err != nil {
			return nil, fmt.Errorf("binary_b64: %w", err)
		}
		bc.bin, bc.isBin = bin, true
	} else if len(bc.payload) == 0 {
		bc.payload = json.RawMessage("null")
	}
	return bc, nil
}

func appendOptString(buf []byte, s string) []byte {
	if s == "" {
		return append(buf, "null"...)
	}
	return appendJSONString(buf, s)
}

// appendJSONString writes s as a JSON string, taking a fast path for plain text.
func appendJSONString(buf []byte, s string) []byte {
	plain := utf8.ValidString(s)
	for i := 0; plain && i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == '"' || c == '\\' {
			plain = false
		}
	}
	if plain {
		return append(append(append(buf, '"'), s...), '"')
	}
	b, _ := json.Marshal(s)
	return append(buf, b...)
}
