package ntopng

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
)

// We start counters at -1 because zero is valid and the v1 JSON options leave
// numbers unchanged for both missing and null fields. This avoids a pointer per counter.
const missing = -1

func (h *ntopHost) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type host ntopHost
	*h = ntopHost{
		BytesReceived: missing, BytesSent: missing, PacketsReceived: missing, PacketsSent: missing,
		TotalAlerts: missing, TotalFlowsAsClient: missing, TotalFlowsAsServer: missing,
	}
	if err := jsonv2.UnmarshalDecode(dec, (*host)(h)); err != nil {
		return fmt.Errorf("decoding host: %w", err)
	}
	if min(h.BytesReceived, h.BytesSent, h.PacketsReceived, h.PacketsSent,
		h.TotalAlerts, h.TotalFlowsAsClient, h.TotalFlowsAsServer) < 0 {
		return fmt.Errorf("missing or negative counter for host %q", h.IP)
	}
	return nil
}

func (d *ntopDNS) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type dns ntopDNS
	empty := NtopDNSSub{
		NumQueries: missing, NumRepliesError: missing, NumRepliesOK: missing,
		Queries: ntopDNSQueries{
			NumA: missing, NumAAAA: missing, NumAny: missing, NumCName: missing, NumMX: missing,
			NumNS: missing, NumOther: missing, NumPTR: missing, NumSOA: missing, NumTXT: missing,
		},
	}
	d.Received, d.Sent = empty, empty
	if err := jsonv2.UnmarshalDecode(dec, (*dns)(d)); err != nil {
		return fmt.Errorf("decoding DNS counters: %w", err)
	}
	if !d.Received.valid() || !d.Sent.valid() {
		return fmt.Errorf("missing or negative DNS counter")
	}
	return nil
}

func (d *NtopDNSSub) valid() bool {
	q := &d.Queries
	return min(d.NumQueries, d.NumRepliesError, d.NumRepliesOK, q.NumA, q.NumAAAA, q.NumAny,
		q.NumCName, q.NumMX, q.NumNS, q.NumOther, q.NumPTR, q.NumSOA, q.NumTXT) >= 0
}

func (p *ntopL7Protocol) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type protocol ntopL7Protocol
	p.Bytes = ntopL7Bytes{Received: missing, Sent: missing, Total: missing}
	p.Packets = ntopL7Packets{Received: missing, Sent: missing, Total: missing}
	if err := jsonv2.UnmarshalDecode(dec, (*protocol)(p)); err != nil {
		return fmt.Errorf("decoding L7 protocol: %w", err)
	}
	if min(p.Bytes.Received, p.Bytes.Sent, p.Bytes.Total, p.Packets.Received, p.Packets.Sent, p.Packets.Total) < 0 {
		return fmt.Errorf("missing or negative counter for protocol %q", p.Application.Name)
	}
	return nil
}

func (i *ntopInterfaceFull) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type iface ntopInterfaceFull
	*i = ntopInterfaceFull{
		BytesReceived: missing, BytesSent: missing, PacketsReceived: missing, PacketsSent: missing, Drops: missing,
		TCPPacketStats: ntopTCPPacketStats{Lost: missing, OutOfOrder: missing, Retransmissions: missing},
	}
	if err := jsonv2.UnmarshalDecode(dec, (*iface)(i)); err != nil {
		return fmt.Errorf("decoding interface: %w", err)
	}
	tcp := &i.TCPPacketStats
	if min(i.BytesReceived, i.BytesSent, i.PacketsReceived, i.PacketsSent, i.Drops,
		tcp.Lost, tcp.OutOfOrder, tcp.Retransmissions) < 0 {
		return fmt.Errorf("missing or negative counter for interface %q", i.IfName)
	}
	return nil
}
