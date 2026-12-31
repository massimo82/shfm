// Copyright (C) 2026 Massimo Cavalleri <massimo.cavalleri@gmail.com>
//
// This file is part of shfm.
//
// shfm is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// shfm is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with shfm.  If not, see <https://www.gnu.org/licenses/>.
package vfs

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"path"
	"strings"
	"sync"
	"testing"

	nfsc "github.com/vmware/go-nfs-client/nfs"
	"github.com/vmware/go-nfs-client/nfs/rpc"
)

// FakeNFS is a minimal read-only NFSv3 server on the loopback, holding a
// synthetic tree in memory. File handles are the paths themselves.
type FakeNFS struct {
	Files map[string][]byte // absolute path → content
	Links map[string]string // absolute path → target
	Dirs  map[string]bool

	// Fragment splits every reply in RPC records of this many bytes at
	// most (RFC 5531, section 11), as some servers do with large ones.
	Fragment int
}

const (
	fakeNFSOK      = 0
	fakeNFSNoEnt   = 2
	fakeNFSNotDir  = 20
	fakeNFSInval   = 22
	fakeNFSNotSupp = 10004
)

// Dial starts the server and returns an NFSFS connected to it.
func (s *FakeNFS) Dial(t *testing.T) *NFSFS {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	dial := func() (*nfsConn, error) {
		c, err := rpc.DialTCP("tcp", nil, ln.Addr().String())
		if err != nil {
			return nil, err
		}
		target, err := nfsc.NewTargetClient(c, rpc.NewAuthUnix("test", 0, 0).Auth(), []byte("/"), "/")
		if err != nil {
			c.Close()
			return nil, err
		}
		return &nfsConn{target: target}, nil
	}
	conn, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(conn, dial, nfsAlive, func(c *nfsConn) { c.target.Close() })
	n := &NFSFS{sess: sess, label: "nfs://test/"}
	t.Cleanup(func() { n.Close() })
	return n
}

func (s *FakeNFS) serve(c net.Conn) {
	defer c.Close()
	var wmu sync.Mutex
	for {
		var hdr uint32
		if binary.Read(c, binary.BigEndian, &hdr) != nil {
			return
		}
		buf := make([]byte, hdr&0x7fffffff)
		if _, err := io.ReadFull(c, buf); err != nil {
			return
		}
		reply := s.reply(&nfsArgs{buf})
		wmu.Lock()
		for {
			n, last := len(reply), uint32(1<<31)
			if s.Fragment > 0 && n > s.Fragment {
				n, last = s.Fragment, 0
			}
			binary.Write(c, binary.BigEndian, uint32(n)|last)
			c.Write(reply[:n])
			reply = reply[n:]
			if last != 0 {
				break
			}
		}
		wmu.Unlock()
	}
}

type nfsArgs struct{ b []byte }

func (a *nfsArgs) u32() uint32 {
	v := binary.BigEndian.Uint32(a.b)
	a.b = a.b[4:]
	return v
}

func (a *nfsArgs) u64() uint64 { return uint64(a.u32())<<32 | uint64(a.u32()) }

func (a *nfsArgs) opaque() string {
	n := int(a.u32())
	v := string(a.b[:n])
	a.b = a.b[(n+3)&^3:]
	return v
}

type nfsReply struct{ bytes.Buffer }

func (r *nfsReply) put(vs ...any) {
	for _, v := range vs {
		if s, ok := v.(string); ok {
			r.put(uint32(len(s)))
			r.WriteString(s)
			r.Write(make([]byte, (4-len(s)%4)%4))
			continue
		}
		binary.Write(r, binary.BigEndian, v)
	}
}

// attr puts a post_op_attr of the entry at p.
func (s *FakeNFS) attr(r *nfsReply, p string) {
	kind, size := uint32(nfsc.NF3Reg), uint64(len(s.Files[p]))
	if s.isDir(p) {
		kind = nfsc.NF3Dir
	} else if l, ok := s.Links[p]; ok {
		kind, size = nfsc.NF3Lnk, uint64(len(l))
	}
	r.put(uint32(1), kind, uint32(0o755), uint32(1), uint32(0), uint32(0), size, size,
		uint64(0), uint64(1), uint64(1), [6]uint32{})
}

func (s *FakeNFS) isDir(p string) bool { return p == "/" || s.Dirs[p] }

func (s *FakeNFS) exists(p string) bool {
	_, file := s.Files[p]
	_, link := s.Links[p]
	return file || link || s.isDir(p)
}

func (s *FakeNFS) children(dir string) []string {
	var out []string
	add := func(p string) {
		if p != "/" && path.Dir(p) == dir {
			out = append(out, p)
		}
	}
	for p := range s.Files {
		add(p)
	}
	for p := range s.Links {
		add(p)
	}
	for p := range s.Dirs {
		add(p)
	}
	return out
}

func (s *FakeNFS) reply(a *nfsArgs) []byte {
	r := &nfsReply{}
	r.put(a.u32(), uint32(1), uint32(0), uint32(0), uint32(0), uint32(0)) // accepted, AUTH_NULL, success
	a.u32()                                                               // call
	a.u32()                                                               // RPC version
	a.u32()                                                               // program
	a.u32()                                                               // version
	proc := a.u32()
	for range 2 { // credentials, verifier
		a.u32()
		a.opaque()
	}
	fh := a.opaque()
	content, isFile := s.Files[fh]
	switch proc {
	case nfsc.NFSProc3FSInfo:
		r.put(uint32(fakeNFSOK), uint32(0), [7]uint32{65536, 65536, 1, 65536, 65536, 1, 4096},
			uint64(1)<<40, [2]uint32{}, uint32(0))
	case nfsc.NFSProc3FSStat:
		r.put(uint32(fakeNFSOK), uint32(0), [6]uint64{}, uint32(0))
	case nfsc.NFSProc3Lookup:
		name := a.opaque()
		p := path.Join(fh, name)
		switch {
		case !s.isDir(fh):
			r.put(uint32(fakeNFSNotDir), uint32(0))
		case !s.exists(p):
			r.put(uint32(fakeNFSNoEnt), uint32(0))
		default:
			r.put(uint32(fakeNFSOK), p)
			s.attr(r, p)
			r.put(uint32(0))
		}
	case nfsc.NFSProc3Readlink:
		if l, ok := s.Links[fh]; ok {
			r.put(uint32(fakeNFSOK), uint32(0), l)
		} else {
			r.put(uint32(fakeNFSInval), uint32(0))
		}
	case nfsc.NFSProc3Read:
		if !isFile {
			r.put(uint32(fakeNFSInval), uint32(0))
			break
		}
		off, count := a.u64(), uint64(a.u32())
		size := uint64(len(content))
		off = min(off, size)
		end := min(off+count, size)
		var eof uint32
		if end == size {
			eof = 1
		}
		r.put(uint32(fakeNFSOK), uint32(0), uint32(end-off), eof, string(content[off:end]))
	case nfsc.NFSProc3ReadDirPlus:
		if !s.isDir(fh) {
			r.put(uint32(fakeNFSNotDir), uint32(0))
			break
		}
		r.put(uint32(fakeNFSOK), uint32(0), uint64(0))
		for i, p := range s.children(fh) {
			r.put(uint32(1), uint64(i+1), strings.TrimPrefix(p, strings.TrimSuffix(fh, "/")+"/"), uint64(i+1))
			s.attr(r, p)
			r.put(uint32(1), p)
		}
		r.put(uint32(0), uint32(1))
	case nfsc.NFSProc3Commit:
		r.put(uint32(fakeNFSOK), uint32(0), uint32(0), uint64(0))
	default:
		r.put(uint32(fakeNFSNotSupp), uint32(0))
	}
	return r.Bytes()
}
