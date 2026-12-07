package remote

import (
	"encoding/json"

	"github.com/benouarets-dev/devmonitor/internal/mail"
)

// ProtocolVersion is the link protocol this package speaks.
const ProtocolVersion = 2

// Frame is one JSON text frame of the v2 link (see PROTOCOL.md). Only the fields of
// its type are set.
//
//	spoke -> hub  {"type":"hello","host":H,"version":2}
//	hub -> spoke  {"type":"welcome","host":HUB,"version":2}
//	spoke -> hub  {"type":"snapshot","files":{"claude-….json":{…}}}   full set, replaces the host's files
//	hub -> spoke  {"type":"snapshot_ok","written":N,"removed":N}
//	both          {"type":"msg","id":ID,"from":A,"to":B,"text":T,"sent_at":S}
//	both          {"type":"ack","id":ID,"status":S,"error":E}       receiver handled (or refused) ID
//	spoke -> hub  {"type":"peers_req","req":R}
//	hub -> spoke  {"type":"peers","req":R,"peers":[{"address":…,"status":…,"cwd":…}]}
//	both          {"type":"error","error":E,"ref":"hello|snapshot|<msg id>|<type>"}
type Frame struct {
	Type    string                     `json:"type"`
	Host    string                     `json:"host,omitempty"`
	Version int                        `json:"version,omitempty"`
	ID      string                     `json:"id,omitempty"`
	From    string                     `json:"from,omitempty"`
	To      string                     `json:"to,omitempty"`
	Text    string                     `json:"text,omitempty"`
	SentAt  float64                    `json:"sent_at,omitempty"`
	Status  string                     `json:"status,omitempty"`
	Error   string                     `json:"error,omitempty"`
	Ref     string                     `json:"ref,omitempty"`
	Req     string                     `json:"req,omitempty"`
	Files   map[string]json.RawMessage `json:"files,omitempty"`
	Written int                        `json:"written,omitempty"`
	Removed int                        `json:"removed,omitempty"`
	Peers   []mail.Peer                `json:"peers,omitempty"`
}

// Frame types.
const (
	TypeHello      = "hello"
	TypeWelcome    = "welcome"
	TypeSnapshot   = "snapshot"
	TypeSnapshotOK = "snapshot_ok"
	TypeMsg        = "msg"
	TypeAck        = "ack"
	TypePeersReq   = "peers_req"
	TypePeers      = "peers"
	TypeError      = "error"
)

func msgFrame(m mail.Message) Frame {
	return Frame{Type: TypeMsg, ID: m.ID, From: m.From, To: m.To, Text: m.Text, SentAt: m.SentAt}
}

// message validates a msg frame like mail.CheckMessage.
func (f Frame) message() (mail.Message, error) {
	return mail.CheckMessage(map[string]any{"id": f.ID, "from": f.From, "to": f.To, "text": f.Text, "sent_at": f.SentAt})
}

func encodeFrame(f Frame) []byte {
	b, _ := json.Marshal(f)
	return b
}
