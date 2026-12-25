package voice

import (
	"context"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// Media is accepted only from an active registration stream's peer.
// A guessed public UUID cannot replace an existing client's return socket.
func TestPrivateMedia(t *testing.T) {
	listen := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	plugin, udp := listen(), listen()
	b := New(plugin.LocalAddr().(*net.UDPAddr).AddrPort())
	peer := netip.MustParseAddrPort("127.0.0.1:50001")
	token := id{1}
	b.clients[token] = &subscriber{peer.Addr(), make(chan struct{}, 1)}
	b.Observe("voice 00000000-0000-0000-0000-000000000001")
	t.Cleanup(func() { b.Observe("voice "); b.wg.Wait() })
	packet := make([]byte, 64)
	packet[32], packet[48] = 0xff, 1
	b.forward(udp, peer, packet)
	copy(packet, token[:])
	b.forward(udp, netip.MustParseAddrPort("127.0.0.2:50001"), packet)
	packet[48] = 2
	b.forward(udp, peer, packet)
	if b.Status().Flows != 0 {
		t.Fatal("unauthorized frame reached the plugin")
	}
	packet[48] = 1
	for n := range 6 {
		packet[16] = byte(n)
		b.forward(udp, peer, packet)
	}
	if b.Status().Flows != 4 {
		t.Fatal("per-ID candidate bound")
	}
	if err := plugin.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, _, err := plugin.ReadFromUDP(make([]byte, 128)); err != nil || n != 32 {
		t.Fatalf("local packet %d %v", n, err)
	}
	b.Observe("voice ")
	if b.Status().Flows != 0 {
		t.Fatal("removed player still routed")
	}
}

// exhausted is a listener that fails to accept until it is closed.
type exhausted struct {
	net.Listener
	fails int // before it closes, negative for never
}

func (l *exhausted) Accept() (net.Conn, error) {
	if l.fails == 0 {
		return nil, net.ErrClosed
	}
	l.fails--
	return nil, syscall.EMFILE
}

// Running out of file descriptors for a moment must not end the bridge, nor
// may the retry hold up its shutdown.
func TestAcceptRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(netip.AddrPort{})
		l := &exhausted{fails: 2}
		b.accept(t.Context(), l)
		if l.fails != 0 {
			t.Fatal("stopped accepting after an error")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		b.accept(ctx, &exhausted{fails: -1})
		if d := time.Since(start); d != 0 {
			t.Fatalf("shutdown waited %v for the retry", d)
		}
	})
}
