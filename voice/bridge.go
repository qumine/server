// Package voice keeps one local UDP association per voice client, even
// when different Gateway replicas receive packets from that client. The
// registration listener is private. Only Gateway Pods may reach it.
package voice

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"maps"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
	"uuid"

	agentv1 "github.com/qumine/server/api/agent/v1"
)

const (
	MaxIDs      = 1024
	maxPacket   = 4096
	maxGateways = 16
	idle        = time.Minute
	acceptRetry = 100 * time.Millisecond
)

type id = [16]byte
type sessionKey struct{ voice, tag id }
type session struct {
	stats   agentv1.VoiceSession
	local   *net.UDPConn
	gateway netip.AddrPort
	token   id
	last    time.Time
}
type subscriber struct {
	ip      netip.Addr
	changed chan struct{}
}

// Bridge shares each client association across Gateway replicas. The
// private control stream determines which IDs may use the UDP socket.
type Bridge struct {
	mu         sync.Mutex
	clients    map[id]*subscriber
	registered map[id]bool
	updated    time.Time
	flows      map[sessionKey]*session
	counts     map[id]int
	voice      netip.AddrPort
	sequence   uint64
	wg         sync.WaitGroup
}

func New(local netip.AddrPort) *Bridge {
	return &Bridge{clients: map[id]*subscriber{}, registered: map[id]bool{}, flows: map[sessionKey]*session{}, counts: map[id]int{}, voice: local}
}

// Status counts all flows but samples at most 32 sessions for diagnostics.
func (b *Bridge) Status() *agentv1.VoiceStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	stats := &agentv1.VoiceStatus{Probe: time.Since(b.updated) < 10*time.Second, Gateways: len(b.clients), Registrations: len(b.registered), Flows: len(b.flows)}
	for _, s := range b.flows {
		if len(stats.Sessions) < 32 {
			stats.Sessions = append(stats.Sessions, s.stats)
		}
		if s.stats.FromPlugin > 0 {
			stats.Bidirectional++
		}
	}
	return stats
}

// Observe replaces registrations. Only the public client-to-server header
// IDs enter the pipe. Repeated full reports repair a lost update.
func (b *Bridge) Observe(line string) {
	if !strings.HasPrefix(line, "voice ") {
		return
	}
	ids := strings.Fields(line[6:])
	if len(ids) > MaxIDs {
		return
	}
	next := make(map[id]bool, len(ids))
	for _, value := range ids {
		key, err := uuid.Parse(value)
		if err != nil || len(value) != 36 || key == uuid.Nil() {
			return
		}
		next[id(key)] = true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.updated = time.Now()
	b.replace(next)
}

func (b *Bridge) replace(next map[id]bool) {
	if maps.Equal(b.registered, next) {
		return
	}
	b.registered = next
	for k, s := range b.flows {
		if !next[k.voice] {
			b.drop(k, s)
		}
	}
	for _, peer := range b.clients {
		select {
		case peer.changed <- struct{}{}:
		default:
		}
	}
}

func (b *Bridge) drop(k sessionKey, s *session) {
	if b.flows[k] != s {
		return
	}
	delete(b.flows, k)
	if b.counts[k.voice] <= 1 {
		delete(b.counts, k.voice)
	} else {
		b.counts[k.voice]--
	}
	s.local.Close()
}

// Run serves control and media on the same private port, never the
// public voice listener or the authenticated management API.
func (b *Bridge) Run(ctx context.Context, addr string) error {
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer tcp.Close()
	udp, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(tcp.Addr().(*net.TCPAddr).AddrPort()))
	if err != nil {
		return err
	}
	return b.serve(ctx, tcp, udp)
}

func (b *Bridge) serve(ctx context.Context, tcp net.Listener, udp *net.UDPConn) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { tcp.Close(); udp.Close() })
	defer stop()
	defer func() {
		cancel()
		tcp.Close()
		udp.Close()
		b.mu.Lock()
		for k, s := range b.flows {
			b.drop(k, s)
		}
		b.mu.Unlock()
		b.wg.Wait()
	}()
	b.wg.Go(func() {
		defer cancel()
		b.accept(ctx, tcp)
	})
	b.wg.Go(func() { b.expire(ctx) })
	var buf [32 + maxPacket + 1]byte
	for {
		n, from, err := udp.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if n < 50 || n > 32+maxPacket || buf[32] != 0xff {
			continue
		}
		b.forward(udp, from, buf[:n])
	}
}

// accept registers gateways until the listener closes or ctx ends.
func (b *Bridge) accept(ctx context.Context, tcp net.Listener) {
	for {
		conn, err := tcp.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Such as too many open files: others can still close theirs.
			select {
			case <-ctx.Done():
				return
			case <-time.After(acceptRetry):
			}
			continue
		}
		var token id
		rand.Read(token[:])
		peer := &subscriber{conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap(), make(chan struct{}, 1)}
		b.mu.Lock()
		if len(b.clients) >= maxGateways {
			b.mu.Unlock()
			conn.Close()
			continue
		}
		b.clients[token] = peer
		b.mu.Unlock()
		b.wg.Go(func() { b.publish(ctx, conn, token, peer) })
	}
}

// expire drops idle sessions, and all of them once the probe goes silent.
func (b *Bridge) expire(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			b.mu.Lock()
			if now.Sub(b.updated) > 10*time.Second && len(b.registered) > 0 {
				b.replace(nil)
			}
			for k, s := range b.flows {
				if now.Sub(s.last) > idle || (s.stats.FromPlugin == 0 && now.Sub(s.last) > 5*time.Second) {
					b.drop(k, s)
				}
			}
			b.mu.Unlock()
		}
	}
}

func (b *Bridge) publish(ctx context.Context, conn net.Conn, token id, peer *subscriber) {
	defer conn.Close()
	defer func() { b.mu.Lock(); delete(b.clients, token); b.mu.Unlock() }()
	t := time.NewTicker(4 * time.Second)
	defer t.Stop()
	for {
		b.mu.Lock()
		msg := make([]byte, 22, 22+16*len(b.registered))
		copy(msg, "QMV1")
		copy(msg[4:], token[:])
		binary.BigEndian.PutUint16(msg[20:], uint16(len(b.registered)))
		for key := range b.registered {
			msg = append(msg, key[:]...)
		}
		b.mu.Unlock()
		if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return
		}
		if _, err := conn.Write(msg); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-peer.changed:
		case <-t.C:
		}
	}
}

func (b *Bridge) forward(udp *net.UDPConn, from netip.AddrPort, packet []byte) {
	token := id(packet[:16])
	k := sessionKey{id(packet[33:49]), id(packet[16:32])}
	b.mu.Lock()
	peer := b.clients[token]
	if peer == nil || from.Addr().Unmap() != peer.ip || !b.registered[k.voice] {
		b.mu.Unlock()
		return
	}
	s := b.flows[k]
	if s == nil {
		// Keep candidate source tuples separate. Guessing an ID must not
		// redirect a connected user's return traffic to another client.
		if b.counts[k.voice] >= 4 || len(b.flows) >= 4096 {
			b.mu.Unlock()
			return
		}
		local, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(b.voice))
		if err != nil {
			b.mu.Unlock()
			return
		}
		b.sequence++
		s = &session{local: local, stats: agentv1.VoiceSession{Number: b.sequence}}
		b.flows[k] = s
		b.counts[k.voice]++
		b.wg.Go(func() { b.reply(udp, k, s) })
	}
	if s.gateway.IsValid() && s.gateway != from {
		s.stats.Handoffs++
	}
	s.stats.ToPlugin++
	s.token, s.gateway, s.last = token, from, time.Now()
	b.mu.Unlock()
	_, _ = s.local.Write(packet[32:])
}

func (b *Bridge) reply(udp *net.UDPConn, k sessionKey, s *session) {
	defer func() { b.mu.Lock(); b.drop(k, s); b.mu.Unlock() }()
	var packet [32 + maxPacket + 1]byte
	copy(packet[16:], k.tag[:])
	for {
		n, err := s.local.Read(packet[32:])
		if err != nil {
			return
		}
		if n < 2 || n > maxPacket || packet[32] != 0xff {
			continue
		}
		b.mu.Lock()
		if b.flows[k] != s {
			b.mu.Unlock()
			return
		}
		s.stats.FromPlugin++
		dest, token := s.gateway, s.token
		peer := b.clients[token]
		b.mu.Unlock()
		if peer == nil {
			continue
		}
		copy(packet[:16], token[:])
		_, _ = udp.WriteToUDPAddrPort(packet[:32+n], dest)
	}
}
