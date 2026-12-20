// Package ping checks Java Edition status and Bedrock server cards.
package ping

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"time"
)

type Status struct {
	Version struct {
		Name     string `json:"name"`
		Protocol int    `json:"protocol"`
	} `json:"version"`
	Players struct {
		Online int32 `json:"online"`
		Max    int32 `json:"max"`
		Sample []struct {
			Name string `json:"name"`
		} `json:"sample"`
	} `json:"players"`
}

var proxyV2Signature = []byte("\r\n\r\n\x00\r\nQUIT\n")

// proxyV2Local is a PROXY v2 header with the LOCAL command and no
// addresses, so the receiver keeps the connection's own, as a health check
// wants.
func proxyV2Local() []byte {
	return slices.Concat(proxyV2Signature, []byte{0x20, 0x00, 0x00, 0x00})
}

// maxResponse bounds the status JSON (the protocol allows 32767 chars).
const maxResponse = 1 << 20

// Ping returns the server's status. The context bounds the whole exchange.
func Ping(ctx context.Context, addr string, proxyProtocol bool) (*Status, error) {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var out bytes.Buffer
	if proxyProtocol {
		out.Write(proxyV2Local())
	}
	// Handshake: id 0, protocol version -1 (any), address, port, next
	// state 1 (status). Then a status request: id 0, no fields.
	var hs bytes.Buffer
	writeVarInt(&hs, 0x00)
	writeVarInt(&hs, -1)
	writeString(&hs, "localhost")
	_ = binary.Write(&hs, binary.BigEndian, uint16(port))
	writeVarInt(&hs, 1)
	writePacket(&out, hs.Bytes())
	writePacket(&out, []byte{0x00})
	if _, err := conn.Write(out.Bytes()); err != nil {
		return nil, err
	}

	r := bufio.NewReader(conn)
	length, err := readVarInt(r)
	if err != nil {
		return nil, fmt.Errorf("reading status response: %w", err)
	}
	if length <= 0 || length > maxResponse {
		return nil, fmt.Errorf("status response length %d out of range", length)
	}
	body := io.LimitReader(r, int64(length))
	br := bufio.NewReader(body)
	id, err := readVarInt(br)
	if err != nil {
		return nil, err
	}
	if id != 0x00 {
		return nil, fmt.Errorf("unexpected packet id %#x in status response", id)
	}
	n, err := readVarInt(br)
	if err != nil {
		return nil, err
	}
	if n < 0 || n > maxResponse {
		return nil, fmt.Errorf("status string length %d out of range", n)
	}
	js := make([]byte, n)
	if _, err := io.ReadFull(br, js); err != nil {
		return nil, fmt.Errorf("reading status JSON: %w", err)
	}
	var st Status
	if err := json.Unmarshal(js, &st); err != nil {
		return nil, fmt.Errorf("parsing status JSON: %w", err)
	}
	// Older releases answer with an empty status while generating spawn.
	if st.Version.Name == "" && st.Players.Max == 0 {
		return nil, errors.New("server status is not initialized")
	}
	return &st, nil
}

func writePacket(w *bytes.Buffer, payload []byte) {
	writeVarInt(w, int32(len(payload)))
	w.Write(payload)
}

func writeString(w *bytes.Buffer, s string) {
	writeVarInt(w, int32(len(s)))
	w.WriteString(s)
}

func writeVarInt(w *bytes.Buffer, v int32) {
	u := uint32(v)
	for {
		if u&^0x7f == 0 {
			w.WriteByte(byte(u))
			return
		}
		w.WriteByte(byte(u&0x7f | 0x80))
		u >>= 7
	}
}

func readVarInt(r io.ByteReader) (int32, error) {
	var v uint32
	for i := range 5 {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && i > 0 {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int32(v), nil
		}
	}
	return 0, errors.New("VarInt too long")
}
