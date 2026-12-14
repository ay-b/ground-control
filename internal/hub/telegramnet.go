package hub

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// The hub talks to Telegram over two transports, so one stuck connection cannot stall the other kind of call: the long poll
// (getUpdates, held for PollSeconds) has its own, and every send, edit, file download and upload shares the other. Neither
// is http.DefaultTransport. HTTP/2 puts all calls of a host on one connection; if a NAT drops that connection without a reset, the
// default transport has no health check, every call waits for its timeout and the next one reuses the same dead connection. Here
// the connection is pinged when idle for 15 s and dropped after 10 s without an answer, idle connections are closed after 30 s,
// and any call that gets no answer closes the idle connections of its transport, so the next call dials afresh.
const (
	tgDialTimeout  = 10 * time.Second
	tgKeepAlive    = 15 * time.Second
	tgPingIdle     = 15 * time.Second
	tgPingTimeout  = 10 * time.Second
	tgIdleConn     = 30 * time.Second
	tgTLSTimeout   = 10 * time.Second
	tgCallTimeout  = 20 * time.Second // one send, edit or getMe; a poll gets PollSeconds+20, a file upload uploadTimeout
	tgPollGraceSec = 20
)

// tgTransport is the part of http.Transport the bot needs; tests replace it to see the calls.
type tgTransport interface {
	http.RoundTripper
	CloseIdleConnections()
}

func newTGTransport() *http.Transport {
	d := &net.Dialer{Timeout: tgDialTimeout, KeepAlive: tgKeepAlive}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		HTTP2:                 &http.HTTP2Config{SendPingTimeout: tgPingIdle, PingTimeout: tgPingTimeout},
		TLSHandshakeTimeout:   tgTLSTimeout,
		IdleConnTimeout:       tgIdleConn,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		ExpectContinueTimeout: time.Second,
	}
}

// netClient is the client for a call: Client when a test set one, else one on the poll or the send transport.
func (t *Telegram) netClient(poll bool) (*http.Client, tgTransport) {
	if t.Client != nil {
		return t.Client, nil
	}
	t.nm.Lock()
	defer t.nm.Unlock()
	if t.pollTr == nil {
		t.pollTr, t.sendTr = newTGTransport(), newTGTransport()
	}
	if poll {
		return &http.Client{Transport: t.pollTr}, t.pollTr
	}
	return &http.Client{Transport: t.sendTr}, t.sendTr
}

// callTimeout is how long one call may take; a long poll gets its hold time and a grace, an upload uploadTimeout.
func (t *Telegram) callTimeout(method string, bodyLen int) time.Duration {
	switch {
	case method == "getUpdates":
		if t.PollTimeout > 0 {
			return t.PollTimeout
		}
		return time.Duration(t.pollSeconds()+tgPollGraceSec) * time.Second
	case bodyLen > 1<<20:
		return uploadTimeout
	case t.CallTimeout > 0:
		return t.CallTimeout
	}
	return tgCallTimeout
}

// isNoAnswer says whether err is a call that got no answer in time or could not connect, as against one the caller ended.
func isNoAnswer(parent context.Context, err error) bool {
	if err == nil || parent.Err() != nil {
		return false
	}
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne)
}

// reached notes that Telegram answered, and logs the end of a streak of calls without an answer.
func (t *Telegram) reached() {
	t.nm.Lock()
	first := t.deadSince
	t.deadSince = time.Time{}
	t.nm.Unlock()
	if !first.IsZero() {
		t.h.Logf("telegram: answers again after %d s", int(t.h.now().Sub(first).Seconds()))
	}
}

// silent notes a call that got no answer and closes the idle connections of its transport. It logs once per streak.
func (t *Telegram) silent(tr tgTransport, started time.Time) {
	if tr != nil {
		tr.CloseIdleConnections()
	}
	t.nm.Lock()
	first := t.deadSince
	if first.IsZero() {
		t.deadSince = started
	}
	t.nm.Unlock()
	if first.IsZero() {
		t.h.Logf("telegram: no answer from api.telegram.org for %d s (first at %s), reconnecting", int(t.h.now().Sub(started).Seconds()), started.UTC().Format("15:04:05Z"))
	}
}
