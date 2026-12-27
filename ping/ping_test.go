package ping

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"unicode/utf16"
)

// proxyLocal is a PROXY v2 LOCAL header with no addresses, spelled out.
var proxyLocal = []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A, 0x20, 0x00, 0x00, 0x00}

// serveStatus answers one status ping on ln. With proxy it first expects
// exactly a PROXY v2 LOCAL header, like Paper with proxy-protocol on.
func serveStatus(t *testing.T, ln net.Listener, proxy bool) {
	c, err := ln.Accept()
	if err != nil {
		return
	}
	defer c.Close()
	r := bufio.NewReader(c)
	if proxy {
		hdr := make([]byte, len(proxyLocal))
		if _, err := io.ReadFull(r, hdr); err != nil || !bytes.Equal(hdr, proxyLocal) {
			t.Errorf("PROXY header = % x, %v", hdr, err)
			return
		}
	}
	for range 2 { // handshake, status request
		if err := discardPacket(r); err != nil {
			t.Errorf("reading the request: %v", err)
			return
		}
	}
	status, _ := json.Marshal(map[string]any{
		"version": map[string]any{"name": "Fake 26.3", "protocol": 999},
		"players": map[string]any{"online": 3, "max": 20},
	})
	var payload, out bytes.Buffer
	writeVarInt(&payload, 0)
	writeString(&payload, string(status))
	writePacket(&out, payload.Bytes())
	_, _ = c.Write(out.Bytes())
}

func discardPacket(r *bufio.Reader) error {
	n, err := readVarInt(r)
	if err != nil {
		return err
	}
	if n < 0 || n > 1<<16 {
		return errors.New("bad length")
	}
	_, err = r.Discard(int(n))
	return err
}

func TestPing(t *testing.T) {
	for _, proxy := range []bool{false, true} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go serveStatus(t, ln, proxy)
		st, err := Ping(t.Context(), ln.Addr().String(), proxy)
		if err != nil {
			t.Fatalf("proxy %v: %v", proxy, err)
		}
		if st.Players.Online != 3 || st.Players.Max != 20 || st.Version.Name != "Fake 26.3" {
			t.Errorf("proxy %v: status = %+v", proxy, st)
		}
	}
}

// A server that accepts and never answers must not hold the monitor.
func TestPingCancel(t *testing.T) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := ln.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Ping(ctx, ln.Addr().String(), false)
		done <- err
	}()

	// Wait for the handshake and status request. Cancelling on accept can
	// interrupt the dial and leave the blocked response read untested.
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	for range 2 {
		if err := discardPacket(r); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ping without an answer succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling the ping did not interrupt the read")
	}
}

func TestVarInt(t *testing.T) {
	for _, c := range []struct {
		v     int32
		bytes []byte
	}{
		{0, []byte{0x00}},
		{25565, []byte{0xdd, 0xc7, 0x01}},
		{-1, []byte{0xff, 0xff, 0xff, 0xff, 0x0f}},
	} {
		var b bytes.Buffer
		writeVarInt(&b, c.v)
		if !bytes.Equal(b.Bytes(), c.bytes) {
			t.Errorf("write %d = % x, want % x", c.v, b.Bytes(), c.bytes)
		}
		if got, err := readVarInt(bytes.NewReader(c.bytes)); err != nil || got != c.v {
			t.Errorf("read % x = %d, %v", c.bytes, got, err)
		}
	}
	if _, err := readVarInt(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0x01})); err == nil {
		t.Error("a six-byte VarInt was accepted")
	}
}

// A starting Bedrock server can answer with a successful but empty HTTP response.
func TestBedrockReadiness(t *testing.T) {
	for _, body := range []string{"", "{}", `{"version":"1.26.71","protocol":2259,"players":3,"maxPlayers":12}`} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/join" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, body)
		}))
		st, err := Bedrock(t.Context(), s.Listener.Addr().String())
		s.Close()
		if len(body) <= 2 {
			if err == nil {
				t.Fatalf("considered %q ready", body)
			}
		} else if err != nil || st.Version.Protocol != 2259 || st.Players.Online != 3 || st.Players.Max != 12 {
			t.Fatalf("status = %+v, %v", st, err)
		}
	}
}

func TestLegacy(t *testing.T) {
	kick := func(s string) []byte {
		units := utf16.Encode([]rune(s))
		out := binary.BigEndian.AppendUint16([]byte{0xFF}, uint16(len(units)))
		for _, u := range units {
			out = binary.BigEndian.AppendUint16(out, u)
		}
		return out
	}
	for _, tc := range []struct {
		name, request string
		answer        []byte
		version       string
		online, max   int32
		ok            bool
	}{
		{"1.6.4", "\xfe\x01", kick("§1\x0078\x001.6.4\x00§aA world\x003\x0020"), "1.6.4", 3, 20, true},
		{"1.3.2", "\xfe", kick("A §aworld§3§20"), "", 3, 20, true},
		{"starting", "\xfe\x01", nil, "", 0, 0, false},
		{"kicked", "\xfe\x01", kick("Protocol error"), "", 0, 0, false},
		{"cut off", "\xfe\x01", kick("§1\x0078\x001.6.4\x00A world\x003\x0020")[:20], "", 0, 0, false},
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer ln.Close()
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			got := make([]byte, len(tc.request))
			if _, err := io.ReadFull(c, got); err != nil || string(got) != tc.request {
				t.Errorf("%s: request %x, %v", tc.name, got, err)
			}
			_, _ = c.Write(tc.answer)
		}()
		st, err := Legacy(t.Context(), ln.Addr().String(), len(tc.request) == 2)
		if (err == nil) != tc.ok || err == nil && (st.Version.Name != tc.version || st.Players.Online != tc.online || st.Players.Max != tc.max) {
			t.Errorf("%s: %+v, %v", tc.name, st, err)
		}
	}
}
