package sftp

import (
	"encoding/binary"
	"io"
	"testing"

	pkgsftp "github.com/pkg/sftp"
)

// captureCmd records the request pkg/sftp hands to FileCmd instead of acting on it.
type captureCmd struct{ got chan *pkgsftp.Request }

func (c captureCmd) Filecmd(r *pkgsftp.Request) error {
	c.got <- r
	return nil
}

type pipeRWC struct {
	io.Reader
	io.WriteCloser
}

// setstatRequest builds a Setstat request the way a real client produces one:
// it sends a raw SSH_FXP_SETSTAT packet through pkg/sftp's RequestServer and
// captures the parsed request. Since pkg/sftp v1.13.13 the attribute flags live
// in an unexported field, so setting Request.Flags by hand no longer works.
func setstatRequest(t *testing.T, path string, flags uint32, attrs []byte) *pkgsftp.Request {
	t.Helper()
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	got := make(chan *pkgsftp.Request, 1)
	rs := pkgsftp.NewRequestServer(pipeRWC{serverR, serverW}, pkgsftp.Handlers{FileCmd: captureCmd{got}})
	go rs.Serve()
	t.Cleanup(func() {
		_ = clientW.Close()
		_ = rs.Close()
	})
	go func() { _, _ = io.Copy(io.Discard, clientR) }()

	send := func(body []byte) {
		pkt := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
		if _, err := clientW.Write(append(pkt, body...)); err != nil {
			t.Fatal(err)
		}
	}
	send([]byte{1, 0, 0, 0, 3}) // SSH_FXP_INIT, version 3

	body := []byte{9}                             // SSH_FXP_SETSTAT
	body = binary.BigEndian.AppendUint32(body, 1) // request id
	body = binary.BigEndian.AppendUint32(body, uint32(len(path)))
	body = append(body, path...)
	body = binary.BigEndian.AppendUint32(body, flags)
	send(append(body, attrs...))

	return <-got
}
