// Package realtime holds the gateway and serve contract shared by both sides.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
)

const ContractVersion = 1

var ErrContractVersion = errors.New("unsupported contract version")

func CheckVersion(v int) error {
	if v != ContractVersion {
		return ErrContractVersion
	}
	return nil
}

type GatewayRef struct {
	ID   string `json:"id"`
	Boot string `json:"boot"`
	URL  string `json:"url"`
}

type Frame struct {
	JoinRef *string         `json:"join_ref"`
	Ref     *string         `json:"ref"`
	Topic   string          `json:"topic"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload"`
	// PayloadB64 and Binary carry a binary broadcast payload; Payload then holds type, event and meta.
	PayloadB64 string `json:"payload_b64,omitempty"`
	Binary     bool   `json:"binary,omitempty"`
}

type Event struct {
	V       int        `json:"v"`
	Gateway GatewayRef `json:"gateway"`
	Host    string     `json:"host"`
	Conn    string     `json:"conn"`
	APIKey  string     `json:"apikey"`
	Vsn     string     `json:"vsn"`
	Kind    string     `json:"kind"`
	Frame   *Frame     `json:"frame,omitempty"`
	Reason  string     `json:"reason,omitempty"`
}

type Recipient struct {
	Conn    string `json:"c"`
	Topic   string `json:"t"`
	JoinRef string `json:"j"`
	Ref     string `json:"r,omitempty"`
	IDs     []int  `json:"i,omitempty"`
}

type Outbound struct {
	Event     string          `json:"event"`
	Data      json.RawMessage `json:"data"`
	BinaryB64 string          `json:"binary_b64,omitempty"`
	Binary    bool            `json:"binary,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	To        []Recipient     `json:"to"`
}

type Limits struct {
	MaxConnections        int `json:"max_connections,omitempty"`
	MessagesPerSecond     int `json:"messages_per_second,omitempty"`
	MaxPayload            int `json:"max_payload,omitempty"`
	ChannelsPerConnection int `json:"channels_per_connection,omitempty"`
}

type Grant struct {
	Private  bool   `json:"private"`
	Read     bool   `json:"read"`
	Write    bool   `json:"write"`
	Presence bool   `json:"presence"`
	Self     bool   `json:"self"`
	Ack      bool   `json:"ack"`
	Exp      int64  `json:"exp"`
	Vsn      string `json:"vsn"`
	Fanout   string `json:"fanout"`
	Limits   Limits `json:"limits"`
}

// ChannelOp.Op is set, del or fanout.
type ChannelOp struct {
	Op      string `json:"op"`
	Conn    string `json:"conn,omitempty"`
	Topic   string `json:"topic"`
	JoinRef string `json:"join_ref,omitempty"`
	Private bool   `json:"private,omitempty"`
	Fanout  string `json:"fanout,omitempty"`
	Grant   *Grant `json:"grant,omitempty"`
}

type Reject struct {
	Status int    `json:"status"`
	Error  string `json:"error"`
}

type Result struct {
	V        int         `json:"v"`
	Messages []Outbound  `json:"messages,omitempty"`
	Channels []ChannelOp `json:"channels,omitempty"`
	Reject   *Reject     `json:"reject,omitempty"`
	Limits   *Limits     `json:"limits,omitempty"`
}

type LeaseReq struct {
	V        int         `json:"v"`
	Gateway  GatewayRef  `json:"gateway"`
	Host     string      `json:"host"`
	Channels [][3]string `json:"channels"`
}

type LeaseResp struct {
	V        int         `json:"v"`
	LeaseMS  int         `json:"lease_ms"`
	Missing  [][3]string `json:"missing,omitempty"` // conn, topic, join_ref
	Channels []ChannelOp `json:"channels,omitempty"`
}

type Batch struct {
	V        int         `json:"v"`
	Host     string      `json:"host"`
	Messages []Outbound  `json:"messages,omitempty"`
	Channels []ChannelOp `json:"channels,omitempty"`
}

type SendResp struct {
	V       int      `json:"v"`
	Unknown []string `json:"unknown,omitempty"`
}

type Upstream interface {
	Event(context.Context, Event) (Result, error)
	Lease(context.Context, LeaseReq) (LeaseResp, error)
}

type Sender interface {
	Send(ctx context.Context, gatewayURL string, b Batch) (SendResp, error)
}
