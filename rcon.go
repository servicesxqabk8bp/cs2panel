package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// Source RCON protocol (used by CS2 with -usercon).
const (
	rconAuth          = 3
	rconAuthResponse  = 2
	rconExecCommand   = 2
	rconResponseValue = 0
	rconMaxBody       = 400 // CS2 drops the connection for commands over ~1000 bytes
)

type RCON struct {
	addr     string // preferred address; others are tried if it refuses
	password string

	mu      sync.Mutex
	conn    net.Conn
	nextID  int32
	lastErr error // last failed connect, returned quickly while backing off
	errAt   time.Time
}

func NewRCON(addr, password string) *RCON {
	return &RCON{addr: addr, password: password, nextID: 1}
}

// lanAddrs lists this PC's IPv4 addresses with the given port. CS2 can bind
// RCON to the LAN address only, so 127.0.0.1 is not always enough.
// Link-local (169.254.x.x) adapters are skipped: dialing them just times out.
func lanAddrs(port string) []string {
	var out []string
	ifs, _ := net.InterfaceAddrs()
	for _, a := range ifs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
			out = append(out, net.JoinHostPort(ipn.IP.String(), port))
		}
	}
	return out
}

// dialAny dials the preferred address, loopback and every LAN address in
// parallel and returns the first that answers.
func dialAny(preferred string) (net.Conn, string, error) {
	_, port, _ := net.SplitHostPort(preferred)
	cands := append([]string{preferred, net.JoinHostPort("127.0.0.1", port)}, lanAddrs(port)...)
	seen := map[string]bool{}
	type res struct {
		c    net.Conn
		addr string
		err  error
	}
	ch := make(chan res, len(cands))
	n := 0
	for _, a := range cands {
		if seen[a] {
			continue
		}
		seen[a] = true
		n++
		go func(a string) {
			c, err := net.DialTimeout("tcp", a, 1500*time.Millisecond)
			ch <- res{c, a, err}
		}(a)
	}
	var firstErr error
	var win *res
	for i := 0; i < n; i++ {
		r := <-ch
		if r.err == nil && win == nil {
			rr := r
			win = &rr
			continue
		}
		if r.err == nil {
			r.c.Close() // a slower duplicate
		} else if firstErr == nil {
			firstErr = r.err
		}
	}
	if win != nil {
		return win.c, win.addr, nil
	}
	return nil, "", firstErr
}

func (r *RCON) SetPassword(pw string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.password = pw
	r.lastErr = nil
	r.closeLocked()
}

func (r *RCON) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
}

func (r *RCON) closeLocked() {
	if r.conn != nil {
		r.conn.Close()
		r.conn = nil
	}
}

func writePacket(w io.Writer, id, typ int32, body string) error {
	buf := new(bytes.Buffer)
	size := int32(4 + 4 + len(body) + 2)
	binary.Write(buf, binary.LittleEndian, size)
	binary.Write(buf, binary.LittleEndian, id)
	binary.Write(buf, binary.LittleEndian, typ)
	buf.WriteString(body)
	buf.Write([]byte{0, 0})
	_, err := w.Write(buf.Bytes())
	return err
}

func readPacket(r io.Reader) (id, typ int32, body string, err error) {
	var size int32
	if err = binary.Read(r, binary.LittleEndian, &size); err != nil {
		return
	}
	if size < 10 || size > 1<<20 {
		err = fmt.Errorf("rcon: bad packet size %d", size)
		return
	}
	data := make([]byte, size)
	if _, err = io.ReadFull(r, data); err != nil {
		return
	}
	id = int32(binary.LittleEndian.Uint32(data[0:4]))
	typ = int32(binary.LittleEndian.Uint32(data[4:8]))
	body = strings.TrimRight(string(data[8:]), "\x00")
	return
}

func (r *RCON) connectLocked() error {
	if r.conn != nil {
		return nil
	}
	if r.password == "" {
		return errors.New("rcon: no password set")
	}
	// While the server is down, don't redial on every status poll: that
	// kept the lock busy and delayed Start by up to a minute.
	if r.lastErr != nil && time.Since(r.errAt) < 2*time.Second {
		return r.lastErr
	}
	c, addr, err := dialAny(r.addr)
	if err != nil {
		r.lastErr, r.errAt = err, time.Now()
		return err
	}
	r.lastErr = nil
	r.addr = addr
	c.SetDeadline(time.Now().Add(5 * time.Second))
	id := r.nextID
	r.nextID++
	if err := writePacket(c, id, rconAuth, r.password); err != nil {
		c.Close()
		return err
	}
	// Server may send an empty RESPONSE_VALUE before the AUTH_RESPONSE.
	for i := 0; i < 3; i++ {
		rid, typ, _, err := readPacket(c)
		if err != nil {
			c.Close()
			return err
		}
		if typ == rconAuthResponse {
			if rid == -1 {
				c.Close()
				return errors.New("rcon: wrong password")
			}
			c.SetDeadline(time.Time{})
			r.conn = c
			return nil
		}
	}
	c.Close()
	return errors.New("rcon: no auth response")
}

// Exec runs one command and returns the server's reply. It reconnects once on failure.
func (r *RCON) Exec(cmd string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, err := r.execLocked(cmd)
	if err != nil {
		r.closeLocked()
		out, err = r.execLocked(cmd)
		if err != nil {
			r.closeLocked()
		}
	}
	return out, err
}

func (r *RCON) execLocked(cmd string) (string, error) {
	if err := r.connectLocked(); err != nil {
		return "", err
	}
	c := r.conn
	id := r.nextID
	r.nextID++
	c.SetDeadline(time.Now().Add(8 * time.Second))
	if err := writePacket(c, id, rconExecCommand, cmd); err != nil {
		return "", err
	}
	var sb strings.Builder
	got := false
	for {
		if got {
			// After the first reply, collect any continuation packets for a short while.
			c.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		}
		rid, typ, body, err := readPacket(c)
		if err != nil {
			var ne net.Error
			if got && errors.As(err, &ne) && ne.Timeout() {
				break
			}
			return sb.String(), err
		}
		if rid == id && typ == rconResponseValue {
			sb.WriteString(body)
			got = true
		}
	}
	c.SetDeadline(time.Time{})
	return sb.String(), nil
}

// ExecLines sends cfg-style lines, batched with ';' to stay under the packet limit.
func (r *RCON) ExecLines(lines []string) error {
	var batch []string
	n := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		_, err := r.Exec(strings.Join(batch, "; "))
		batch, n = nil, 0
		return err
	}
	for _, l := range lines {
		if n+len(l)+2 > rconMaxBody {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, l)
		n += len(l) + 2
	}
	return flush()
}
