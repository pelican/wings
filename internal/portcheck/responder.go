package portcheck

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
	"golang.org/x/sync/semaphore"
)

const (
	// nonceLength is the number of hexadecimal characters in a question. An answer
	// is a hexadecimal SHA-256 hash, which has the same length, so a responder can
	// not be used to amplify traffic.
	nonceLength = 64

	// maxConnections limits how many TCP connections are answered at once.
	maxConnections = 64

	connectionTimeout = 5 * time.Second

	// readyLine is printed by the responder once it listens on all of its ports.
	readyLine = "ready"
)

// Port is a single port that is checked.
type Port struct {
	IP       string `json:"ip"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

func (p Port) String() string {
	return strconv.Itoa(p.Port) + "/" + p.Protocol
}

// ParsePort parses a port written as "25565/tcp".
func ParsePort(s string) (Port, error) {
	number, protocol, _ := strings.Cut(s, "/")
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n > 65535 || (protocol != "tcp" && protocol != "udp") {
		return Port{}, errors.Errorf("invalid port %q", s)
	}
	return Port{Port: n, Protocol: protocol}, nil
}

// Answer returns the answer to a nonce that arrives on the given port. The port
// is part of it, so that an answer also shows that the traffic arrived on the
// right port of this machine.
func Answer(key string, port Port, nonce string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, port.String()+":"+nonce)
	return hex.EncodeToString(mac.Sum(nil))
}

// answer returns the answer to a message, or nil if the message is not a nonce.
func answer(key string, port Port, message []byte) []byte {
	if len(message) != nonceLength {
		return nil
	}
	if _, err := hex.DecodeString(string(message)); err != nil {
		return nil
	}
	return []byte(Answer(key, port, string(message)))
}

// Respond listens on all the ports and answers every nonce that is sent to them
// until the context is done. It prints a line to out once it listens on all of
// the ports, and returns an error if one of them is not available.
func Respond(ctx context.Context, key string, ports []Port, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	connections := semaphore.NewWeighted(maxConnections)
	for _, port := range ports {
		address := ":" + strconv.Itoa(port.Port)
		if port.Protocol == "udp" {
			conn, err := net.ListenPacket("udp", address)
			if err != nil {
				return errors.WithStack(err)
			}
			defer conn.Close()
			go respondUDP(ctx, conn, key, port)
			continue
		}

		listener, err := net.Listen("tcp", address)
		if err != nil {
			return errors.WithStack(err)
		}
		defer listener.Close()
		go respondTCP(ctx, listener, connections, key, port)
	}

	if _, err := fmt.Fprintln(out, readyLine); err != nil {
		return errors.WithStack(err)
	}
	<-ctx.Done()
	return nil
}

func respondUDP(ctx context.Context, conn net.PacketConn, key string, port Port) {
	// One more than a nonce, so that a longer message is not mistaken for one.
	buf := make([]byte, nonceLength+1)
	for ctx.Err() == nil {
		n, addr, err := conn.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			continue
		}
		if a := answer(key, port, buf[:n]); a != nil {
			_, _ = conn.WriteTo(a, addr)
		}
	}
}

func respondTCP(ctx context.Context, listener net.Listener, connections *semaphore.Weighted, key string, port Port) {
	for connections.Acquire(ctx, 1) == nil {
		conn, err := listener.Accept()
		if err != nil {
			connections.Release(1)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go func() {
			defer connections.Release(1)
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(connectionTimeout))
			buf := make([]byte, nonceLength)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			if a := answer(key, port, buf); a != nil {
				_, _ = conn.Write(a)
			}
		}()
	}
}
