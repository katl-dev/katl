package scenarios

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"sync"
	"time"
)

// bgpPeer is the fabric router of a routing test: one eBGP IPv4 unicast session
// that imports what the node advertises and exports nothing. It records routes
// as a router would see them, not as the node reports them.
type bgpPeer struct {
	conn net.Conn
	send sync.Mutex

	mu     sync.Mutex
	routes map[netip.Prefix]netip.Addr
	err    error
}

const (
	bgpOpen         = 1
	bgpUpdate       = 2
	bgpNotification = 3
	bgpKeepalive    = 4

	bgpNextHopAttribute = 3
	bgpExtendedLength   = 0x10
	bgpHoldTime         = 30 * time.Second
)

// dialBGPPeer establishes a session with the speaker at address. asn is the
// peer's own two-octet AS number.
func dialBGPPeer(ctx context.Context, address netip.AddrPort, asn uint16) (*bgpPeer, error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", address.String())
	if err != nil {
		return nil, err
	}
	peer := &bgpPeer{conn: conn, routes: map[netip.Prefix]netip.Addr{}}
	if err := peer.open(asn); err != nil {
		conn.Close()
		return nil, err
	}
	go peer.receive()
	go peer.keepalive()
	return peer, nil
}

func (p *bgpPeer) open(asn uint16) error {
	if err := p.conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	// Version 4, AS, hold time, router ID and no optional parameters.
	body := []byte{4, 0, 0, 0, 0, 192, 0, 2, 100, 0}
	binary.BigEndian.PutUint16(body[1:], asn)
	binary.BigEndian.PutUint16(body[3:], uint16(bgpHoldTime/time.Second))
	if err := p.write(bgpOpen, body); err != nil {
		return err
	}
	if err := p.write(bgpKeepalive, nil); err != nil {
		return err
	}
	for _, want := range []byte{bgpOpen, bgpKeepalive} {
		kind, body, err := p.read()
		if err != nil {
			return err
		}
		if kind != want {
			return fmt.Errorf("BGP message type %d with body %x while waiting for type %d", kind, body, want)
		}
	}
	return p.conn.SetDeadline(time.Time{})
}

// route reports the next hop the peer holds for prefix. An error means the
// session is gone, so a missing route is never mistaken for a withdrawn one.
func (p *bgpPeer) route(prefix netip.Prefix) (netip.Addr, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	nextHop, ok := p.routes[prefix]
	return nextHop, ok, p.err
}

func (p *bgpPeer) table() map[netip.Prefix]netip.Addr {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.routes)
}

func (p *bgpPeer) Close() error { return p.conn.Close() }

func (p *bgpPeer) write(kind byte, body []byte) error {
	message := make([]byte, 19, 19+len(body))
	for i := range 16 {
		message[i] = 0xff
	}
	binary.BigEndian.PutUint16(message[16:], uint16(19+len(body)))
	message[18] = kind
	p.send.Lock()
	defer p.send.Unlock()
	_, err := p.conn.Write(append(message, body...))
	return err
}

func (p *bgpPeer) read() (byte, []byte, error) {
	header := make([]byte, 19)
	if _, err := io.ReadFull(p.conn, header); err != nil {
		return 0, nil, err
	}
	length := int(binary.BigEndian.Uint16(header[16:]))
	if length < len(header) {
		return 0, nil, fmt.Errorf("BGP message length %d", length)
	}
	body := make([]byte, length-len(header))
	_, err := io.ReadFull(p.conn, body)
	return header[18], body, err
}

func (p *bgpPeer) keepalive() {
	ticker := time.NewTicker(bgpHoldTime / 3)
	defer ticker.Stop()
	for range ticker.C {
		if p.write(bgpKeepalive, nil) != nil {
			return
		}
	}
}

func (p *bgpPeer) receive() {
	var err error
	for err == nil {
		// The speaker holds the same timer, so silence means it is gone.
		if err = p.conn.SetReadDeadline(time.Now().Add(bgpHoldTime)); err != nil {
			break
		}
		var kind byte
		var body []byte
		kind, body, err = p.read()
		switch {
		case err != nil:
		case kind == bgpNotification:
			err = fmt.Errorf("BGP notification %x", body)
		case kind == bgpUpdate:
			err = p.update(body)
		}
	}
	p.mu.Lock()
	p.err = fmt.Errorf("BGP session ended: %w", err)
	clear(p.routes)
	p.mu.Unlock()
	p.conn.Close()
}

func (p *bgpPeer) update(body []byte) error {
	malformed := errors.New("malformed BGP update")
	section := func() ([]byte, bool) {
		if len(body) < 2 || len(body) < 2+int(binary.BigEndian.Uint16(body)) {
			return nil, false
		}
		data := body[2 : 2+binary.BigEndian.Uint16(body)]
		body = body[2+len(data):]
		return data, true
	}
	withdrawn, ok := section()
	if !ok {
		return malformed
	}
	attributes, ok := section()
	if !ok {
		return malformed
	}

	var nextHop netip.Addr
	for len(attributes) > 0 {
		header := 3
		if attributes[0]&bgpExtendedLength != 0 {
			header = 4
		}
		if len(attributes) < header {
			return malformed
		}
		length := int(attributes[2])
		if header == 4 {
			length = int(binary.BigEndian.Uint16(attributes[2:]))
		}
		if len(attributes) < header+length {
			return malformed
		}
		if attributes[1] == bgpNextHopAttribute {
			nextHop, ok = netip.AddrFromSlice(attributes[header : header+length])
			if !ok {
				return malformed
			}
		}
		attributes = attributes[header+length:]
	}

	removed, err := bgpPrefixes(withdrawn)
	if err != nil {
		return err
	}
	added, err := bgpPrefixes(body)
	if err != nil {
		return err
	}
	if len(added) > 0 && !nextHop.IsValid() {
		return malformed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, prefix := range removed {
		delete(p.routes, prefix)
	}
	for _, prefix := range added {
		p.routes[prefix] = nextHop
	}
	return nil
}

// bgpPrefixes decodes the length-prefixed IPv4 prefixes of an update.
func bgpPrefixes(data []byte) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for len(data) > 0 {
		bits := int(data[0])
		size := (bits + 7) / 8
		if bits > 32 || len(data) < 1+size {
			return nil, errors.New("malformed BGP prefix")
		}
		var address [4]byte
		copy(address[:], data[1:1+size])
		prefixes = append(prefixes, netip.PrefixFrom(netip.AddrFrom4(address), bits))
		data = data[1+size:]
	}
	return prefixes, nil
}
