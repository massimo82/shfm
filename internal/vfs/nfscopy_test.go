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
package vfs_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"shfm/internal/fileops"
	"shfm/internal/vfs"
)

func copyFromNFS(t *testing.T, srv *vfs.FakeNFS, paths ...string) string {
	t.Helper()
	nfs := srv.Dial(t)
	dst := t.TempDir()
	var items []fileops.Item
	for _, p := range paths {
		items = append(items, fileops.Item{FS: nfs, Path: p})
	}
	// OnBytes measures the items alongside the copy, on the same connection.
	prog := &fileops.Progress{OnBytes: func(fileops.Bytes) {}}
	res := fileops.Copy(items, vfs.NewLocalFS("local", "/"), dst, prog)
	if len(res.Errors) > 0 {
		t.Fatal(res.Error())
	}
	return dst
}

func wantContent(t *testing.T, file string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: %d bytes, wrong content (want %d bytes)", file, len(got), len(want))
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

// TestNFSCopyWhileMeasuring: the progress scan and the copy use the same
// connection at once, and mustn't get each other's replies.
func TestNFSCopyWhileMeasuring(t *testing.T) {
	srv := &vfs.FakeNFS{Files: map[string][]byte{}, Dirs: map[string]bool{"/d": true}}
	for i := range 200 {
		srv.Files[fmt.Sprintf("/d/f%03d", i)] = randomBytes(100 * i)
	}
	srv.Files["/big"] = randomBytes(5<<20 + 123)
	srv.Files["/chunk"] = randomBytes(1 << 20)
	dst := copyFromNFS(t, srv, "/big", "/chunk", "/d")
	for p, want := range srv.Files {
		wantContent(t, filepath.Join(dst, p), want)
	}
}

// TestNFSFragmentedReplies: a reply may come in several RPC records.
func TestNFSFragmentedReplies(t *testing.T) {
	srv := &vfs.FakeNFS{Files: map[string][]byte{"/big": randomBytes(300_000)}, Fragment: 1000}
	wantContent(t, filepath.Join(copyFromNFS(t, srv, "/big"), "big"), srv.Files["/big"])
}

// TestNFSCopySymlinks: links are copied as what they point to, as on every
// other source.
func TestNFSCopySymlinks(t *testing.T) {
	srv := &vfs.FakeNFS{
		Files: map[string][]byte{"/d/file": randomBytes(1000), "/other/x": randomBytes(500)},
		Dirs:  map[string]bool{"/d": true, "/other": true},
		Links: map[string]string{"/d/link": "file", "/d/chain": "link", "/d/dir": "../other"},
	}
	dst := copyFromNFS(t, srv, "/d")
	wantContent(t, filepath.Join(dst, "d/link"), srv.Files["/d/file"])
	wantContent(t, filepath.Join(dst, "d/chain"), srv.Files["/d/file"])
	wantContent(t, filepath.Join(dst, "d/dir/x"), srv.Files["/other/x"])
}
