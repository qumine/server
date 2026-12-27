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
	"math"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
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

// proxyV2Local is a PROXY v2 header with the LOCAL command and no
// addresses, so the receiver keeps the connection's own, as a health check
// wants.
const proxyV2Local = "\r\n\r\n\x00\r\nQUIT\n\x20\x00\x00\x00"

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
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var out bytes.Buffer
	if proxyProtocol {
		out.WriteString(proxyV2Local)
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
	w.Write(binary.AppendUvarint(w.AvailableBuffer(), uint64(uint32(v))))
}

func readVarInt(r io.ByteReader) (int32, error) {
	v, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, err
	}
	if v > math.MaxUint32 {
		return 0, errors.New("VarInt too long")
	}
	return int32(uint32(v)), nil
}

// Legacy pings a server from before 1.7, which answers in a kick packet and
// then closes the connection. withVersion asks as clients do from 1.4 on, and
// gets the version too. Neither answer names players.
func Legacy(ctx context.Context, addr string, withVersion bool) (*Status, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	request := []byte{0xFE}
	if withVersion {
		request = append(request, 0x01)
	}
	if _, err := conn.Write(request); err != nil {
		return nil, err
	}
	var head [3]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return nil, fmt.Errorf("reading status response: %w", err)
	}
	if head[0] != 0xFF {
		return nil, fmt.Errorf("unexpected packet id %#x in status response", head[0])
	}
	units := make([]uint16, binary.BigEndian.Uint16(head[1:]))
	if err := binary.Read(conn, binary.BigEndian, units); err != nil {
		return nil, fmt.Errorf("reading status response: %w", err)
	}
	// The server closes the connection after its answer, and logs an error
	// when it finds it closed already.
	_, _ = io.Copy(io.Discard, conn)
	return parseLegacy(string(utf16.Decode(units)))
}

// parseLegacy reads "§1\0<protocol>\0<version>\0<motd>\0<online>\0<max>", or
// "<motd>§<online>§<max>" from 1.3.
func parseLegacy(text string) (*Status, error) {
	var st Status
	fields := strings.Split(text, "§")
	if rest, ok := strings.CutPrefix(text, "§1\x00"); ok {
		fields = strings.Split(rest, "\x00")
		if len(fields) != 5 {
			return nil, fmt.Errorf("status response %q has %d fields", text, len(fields))
		}
		protocol, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("status response %q: %w", text, err)
		}
		st.Version.Protocol, st.Version.Name = protocol, fields[1]
		fields = fields[2:]
	}
	if len(fields) < 3 {
		return nil, fmt.Errorf("status response %q has no player count", text)
	}
	counts := fields[len(fields)-2:] // 1.3 does not escape a § in the MOTD
	for i, count := range []*int32{&st.Players.Online, &st.Players.Max} {
		n, err := strconv.ParseInt(counts[i], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("status response %q: %w", text, err)
		}
		*count = int32(n)
	}
	return &st, nil
}
