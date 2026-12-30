package portcheck

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const nonce = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// freePort returns a port that is free for the protocol.
func freePort(t *testing.T, protocol string) Port {
	t.Helper()
	if protocol == "udp" {
		conn, err := net.ListenPacket("udp", ":0")
		require.NoError(t, err)
		defer conn.Close()
		return Port{Port: conn.LocalAddr().(*net.UDPAddr).Port, Protocol: protocol}
	}
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	defer listener.Close()
	return Port{Port: listener.Addr().(*net.TCPAddr).Port, Protocol: protocol}
}

func respond(t *testing.T, ports ...Port) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := Respond(ctx, "key", ports, w)
		_ = w.CloseWithError(err)
		done <- err
	}()
	t.Cleanup(cancel)
	line, err := bufio.NewReader(r).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, readyLine+"\n", line)
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
}

func ask(t *testing.T, port Port, message string) string {
	t.Helper()
	conn, err := net.Dial(port.Protocol, strings.Split("127.0.0.1:"+port.String(), "/")[0])
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, message)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	buf := make([]byte, 1024)
	n, _ := conn.Read(buf)
	return string(buf[:n])
}

func TestRespond(t *testing.T) {
	tcp, udp := freePort(t, "tcp"), freePort(t, "udp")
	respond(t, tcp, udp)

	for _, port := range []Port{tcp, udp} {
		require.Equal(t, Answer("key", port, nonce), ask(t, port, nonce))
		require.Empty(t, ask(t, port, "hello"))
		require.Empty(t, ask(t, port, strings.Repeat("x", nonceLength)))
	}
	require.Empty(t, ask(t, udp, nonce+"0"), "a longer message is not a nonce")
}

func TestRespondFailsIfAPortIsInUse(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	defer listener.Close()

	port := Port{Port: listener.Addr().(*net.TCPAddr).Port, Protocol: "tcp"}
	require.Error(t, Respond(context.Background(), "key", []Port{port}, io.Discard))
}

func TestAnswer(t *testing.T) {
	port := Port{Port: 25565, Protocol: "tcp"}
	// The Panel calculates the same hash, so it may not change.
	require.Equal(t, "9b8e6eabea8fdd2fd68541e8fd8c524ac244aac972e64205eb7d21f38b7acd4c", Answer("key", port, nonce))
	require.NotEqual(t, Answer("key", port, nonce), Answer("other", port, nonce))
	require.NotEqual(t, Answer("key", port, nonce), Answer("key", Port{Port: 25566, Protocol: "tcp"}, nonce))
	require.NotEqual(t, Answer("key", port, nonce), Answer("key", Port{Port: 25565, Protocol: "udp"}, nonce))
}

func TestParsePort(t *testing.T) {
	port, err := ParsePort("2456/udp")
	require.NoError(t, err)
	require.Equal(t, Port{Port: 2456, Protocol: "udp"}, port)

	for _, s := range []string{"", "2456", "0/tcp", "65536/tcp", "80/sctp", "x/tcp", "80/tcp/udp"} {
		_, err := ParsePort(s)
		require.Error(t, err, s)
	}
}
