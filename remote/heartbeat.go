package remote

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"time"

	"emperror.dev/errors"
)

// ipv4Grace is how long IPv4 has to be out of use before heartbeats use IPv6 instead.
const ipv4Grace = 10 * time.Minute

// SendHeartbeat tells the Panel that this node is running, and returns the IP address
// that the Panel saw the request come from. It is not retried, since the next
// heartbeat follows soon.
func (c *client) SendHeartbeat(ctx context.Context) (string, error) {
	// Nodes are mostly reached over IPv4, so that is the address worth knowing. A
	// machine that has IPv6 as well would otherwise report that one. A short IPv4 outage
	// must not look like a new address either, so IPv6 is only used if IPv4 did not work
	// for a while, or not at all since Wings started.
	res, err := c.requestOnceWith(c.ipv4Client(), ctx, http.MethodPost, "/heartbeat", nil)
	if err == nil {
		c.ipv4SeenAt.Store(time.Now().Unix())
	} else if ctx.Err() == nil && time.Since(time.Unix(c.ipv4SeenAt.Load(), 0)) > ipv4Grace {
		res, err = c.requestOnce(ctx, http.MethodPost, "/heartbeat", nil)
	}
	if err != nil {
		return "", errors.WithStackIf(err)
	}
	defer res.Body.Close()
	if res.HasError() {
		return "", res.Error()
	}

	var body struct {
		IP string `json:"ip"`
	}
	if err := res.BindJSON(&body); err != nil {
		return "", err
	}
	ip, err := netip.ParseAddr(body.IP)
	if err != nil {
		return "", errors.Wrap(err, "remote: the Panel returned an invalid IP address")
	}
	return ip.Unmap().String(), nil
}

// ipv4Only returns a copy of the client that only connects over IPv4.
func ipv4Only(c *http.Client) *http.Client {
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	t, ok := base.(*http.Transport)
	if !ok {
		return c
	}
	t = t.Clone()
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", addr)
	}
	ipv4 := *c
	ipv4.Transport = t
	return &ipv4
}
