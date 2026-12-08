package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type entry struct {
	name, link string
	typ        byte
	body       string
}

func makeTar(t *testing.T, entries []entry) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Mode: 0755, Size: int64(len(e.body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, e.body)
	}
	tw.Close()
	return buf.Bytes()
}

func extractDir(t *testing.T, data []byte, to string) error {
	gc, err := NewGlobChooser("pkg")
	if err != nil {
		t.Fatal(err)
	}
	ex := &ArchiveExtractor{File: gc, Ar: NewTarArchive, Decompress: func(r io.Reader) (io.Reader, error) { return r, nil }}
	f, _, err := ex.Extract(data, false)
	if err != nil {
		t.Fatal(err)
	}
	return f.Extract(to)
}

func TestExtractDirRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	to := filepath.Join(root, "a", "out")
	data := makeTar(t, []entry{
		{name: "pkg/", typ: tar.TypeDir},
		{name: "pkg/../../evil", typ: tar.TypeReg, body: "x"},
	})
	if err := extractDir(t, data, to); err == nil {
		t.Fatal("expected error for path escaping target dir")
	}
	if _, err := os.Stat(filepath.Join(root, "evil")); err == nil {
		t.Fatal("file was written outside target dir")
	}
}

func TestExtractDirHardLink(t *testing.T) {
	to := filepath.Join(t.TempDir(), "out")
	data := makeTar(t, []entry{
		{name: "pkg/", typ: tar.TypeDir},
		{name: "pkg/bin/a", typ: tar.TypeReg, body: "hello"},
		{name: "pkg/bin/b", link: "pkg/bin/a", typ: tar.TypeLink},
	})
	if err := extractDir(t, data, to); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(to, "bin", "b"))
	if err != nil || string(b) != "hello" {
		t.Fatalf("hard link: got %q, %v", b, err)
	}
}

func TestGetExtractorNaming(t *testing.T) {
	for _, tt := range []struct {
		asset, tool string
		archive     bool   // expect an ArchiveExtractor
		name        string // expected output name for single files
	}{
		{"https://h/tool.tar.gz?sig=abc", "", true, ""},
		{"https://h/x/tool.zip", "tool", true, ""},
		{"https://h/tool-linux-amd64.gz", "", false, "tool-linux-amd64"},
		{"https://h/tool-linux-amd64.xz?x=1", "", false, "tool-linux-amd64"},
		{"https://h/fd.gz", "fd", false, "fd"},
		{"https://h/tool-linux-amd64", "", false, "tool-linux-amd64"},
		{"./local/tool.tar.xz", "", true, ""},
	} {
		ex, err := getExtractor(tt.asset, tt.tool, &Flags{})
		if err != nil {
			t.Fatal(err)
		}
		_, isArchive := ex.(*ArchiveExtractor)
		if isArchive != tt.archive {
			t.Errorf("%s: got %T", tt.asset, ex)
			continue
		}
		if !isArchive {
			f, _, _ := ex.Extract(nil, false)
			if f.Name != tt.name || f.Mode()&0111 == 0 {
				t.Errorf("%s: got name %q mode %v, want executable %q", tt.asset, f.Name, f.Mode(), tt.name)
			}
		}
	}
}

func TestGzipSingleFile(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	io.WriteString(zw, "binary")
	zw.Close()
	f, _, err := NewExtractor("tool.gz", "", &BinaryChooser{}).Extract(buf.Bytes(), false)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), f.Name)
	if err := f.Extract(out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); string(b) != "binary" {
		t.Errorf("got %q", b)
	}
}
