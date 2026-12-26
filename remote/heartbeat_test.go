package remote

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSendHeartbeat(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/remote/heartbeat", r.URL.Path)
		assert.Equal(t, "Bearer testid.testtoken", r.Header.Get("Authorization"))
		_, _ = rw.Write([]byte(`{"ip":"203.0.113.9"}`))
	}))
	defer s.Close()

	ip, err := New(s.URL, WithCredentials("testid", "testtoken")).SendHeartbeat(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.9", ip)
}

// Whatever the Panel answers ends up as the argument of a command, so only an IP
// address is accepted.
func TestSendHeartbeatOnlyAcceptsAnAddress(t *testing.T) {
	for _, body := range []string{`{"ip":"--help"}`, `{"ip":""}`, `{}`, `{"ip":"example.com"}`, `[]`} {
		s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			_, _ = rw.Write([]byte(body))
		}))
		_, err := New(s.URL).SendHeartbeat(context.Background())
		assert.Error(t, err, body)
		s.Close()
	}
}

func TestSendHeartbeatReportsAnUnsupportedPanel(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()

	_, err := New(s.URL).SendHeartbeat(context.Background())
	rerr := AsRequestError(err)
	require.NotNil(t, rerr)
	assert.Equal(t, http.StatusNotFound, rerr.StatusCode())
}

// A Panel that can only be reached over IPv6 still gets heartbeats.
func TestSendHeartbeatFallsBackToIPv6(t *testing.T) {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("IPv6 is not available")
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte(`{"ip":"2001:db8::1"}`))
	}))
	_ = s.Listener.Close()
	s.Listener = l
	s.Start()
	defer s.Close()

	c := New(s.URL).(*client)
	ip, err := c.SendHeartbeat(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "2001:db8::1", ip)

	// An outage right after IPv4 worked does not make the node change address.
	c.ipv4SeenAt.Store(time.Now().Unix())
	_, err = c.SendHeartbeat(context.Background())
	require.Error(t, err)

	c.ipv4SeenAt.Store(time.Now().Add(-ipv4Grace - 2*time.Second).Unix())
	ip, err = c.SendHeartbeat(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "2001:db8::1", ip)
}
