package native

import (
	"crypto/tls"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// phases are the time phases of one request, as k6 measures them. The DNS time is part
// of blocked, so the resolve phase is always 0.
type phases struct {
	blocked, connect, tls, sending, processing, transfer time.Duration
}

// total is the request duration, which leaves out the time to get the connection.
func (p phases) total() time.Duration { return p.sending + p.processing + p.transfer }

// tracer records the times of one request; it is the k6 tracer. Its hooks can run on other
// goroutines, also after the request returned, so each time is atomic. Each time is in Unix
// nanoseconds, 0 when the hook did not run.
type tracer struct {
	getConn, connectStart, connectDone, tlsStart, tlsDone, gotConn, wrote, firstByte atomic.Int64
}

func (t *tracer) trace() *httptrace.ClientTrace {
	now := func() int64 { return time.Now().UnixNano() }
	first := func(v *atomic.Int64) { v.CompareAndSwap(0, now()) } // a hook can run more than once

	return &httptrace.ClientTrace{
		GetConn:      func(string) { t.getConn.Store(now()) },
		ConnectStart: func(string, string) { first(&t.connectStart) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				first(&t.connectDone)
			}
		},
		TLSHandshakeStart: func() { first(&t.tlsStart) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil {
				first(&t.tlsDone)
			}
		},
		GotConn: func(httptrace.GotConnInfo) { t.gotConn.Store(now()) }, // keep-alives are off, so the dial hooks always ran
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.wrote.Store(now())
			}
		},
		GotFirstResponseByte: func() { first(&t.firstByte) },
	}
}

// done gives the phases of a request that ends now: after its body was read, or when it failed.
func (t *tracer) done() phases {
	end := time.Now().UnixNano()
	getConn, connectStart, connectDone := t.getConn.Load(), t.connectStart.Load(), t.connectDone.Load()
	tlsStart, tlsDone, gotConn, wrote, firstByte := t.tlsStart.Load(), t.tlsDone.Load(), t.gotConn.Load(), t.wrote.Load(), t.firstByte.Load()

	var p phases

	between := func(from, to int64) time.Duration {
		if from == 0 || to <= from {
			return 0
		}

		return time.Duration(to - from)
	}

	p.blocked = between(getConn, gotConn)
	p.connect = between(connectStart, connectDone)
	p.tls = between(tlsStart, tlsDone)
	p.sending = between(gotConn, wrote)

	switch {
	case wrote == 0:
	case firstByte == 0:
		p.processing = between(wrote, end) // no reply came
	default:
		p.processing = between(wrote, firstByte) // 0 when the reply started before the request ended
	}

	if firstByte != 0 {
		p.transfer = between(firstByte, end)
	}

	return p
}
