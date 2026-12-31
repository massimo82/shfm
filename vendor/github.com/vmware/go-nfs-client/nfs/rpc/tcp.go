// Copyright © 2017 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-2-Clause
//
package rpc

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"time"
)

type tcpTransport struct {
	r       io.Reader
	wc      net.Conn
	timeout time.Duration

	rlock, wlock sync.Mutex
}

// ReservedPort reports whether the connection originates from a
// reserved (<1024) port, which "secure" NFS exports require.
func (t *tcpTransport) ReservedPort() bool {
	a, ok := t.wc.LocalAddr().(*net.TCPAddr)
	return ok && a.Port < 1024
}

// Get the response from the conn, buffer the contents, and return a reader to
// it.
func (t *tcpTransport) recv() (io.ReadSeeker, error) {
	t.rlock.Lock()
	defer t.rlock.Unlock()
	if t.timeout != 0 {
		deadline := time.Now().Add(t.timeout)
		t.wc.SetReadDeadline(deadline)
	}

	// A reply may be split in several fragments, the last one marked by the
	// top bit of its header (RFC 5531, section 11; local change for shfm:
	// upstream took each fragment for a whole reply).
	var buf []byte
	for {
		var hdr uint32
		if err := binary.Read(t.r, binary.BigEndian, &hdr); err != nil {
			return nil, err
		}

		start := len(buf)
		buf = append(buf, make([]byte, hdr&0x7fffffff)...)
		if _, err := io.ReadFull(t.r, buf[start:]); err != nil {
			return nil, err
		}

		if hdr&0x80000000 != 0 {
			return bytes.NewReader(buf), nil
		}
	}
}

func (t *tcpTransport) Write(buf []byte) (int, error) {
	t.wlock.Lock()
	defer t.wlock.Unlock()

	var hdr uint32 = uint32(len(buf)) | 0x80000000
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, hdr)
	if t.timeout != 0 {
		deadline := time.Now().Add(t.timeout)
		t.wc.SetWriteDeadline(deadline)
	}
	n, err := t.wc.Write(append(b, buf...))

	return n, err
}

func (t *tcpTransport) Close() error {
	return t.wc.Close()
}

func (t *tcpTransport) SetTimeout(d time.Duration) {
	t.timeout = d
	if d == 0 {
		var zeroTime time.Time
		t.wc.SetDeadline(zeroTime)
	}
}
