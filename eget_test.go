package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBintime(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	t.Setenv("EGET_BIN", "")
	os.MkdirAll(filepath.Join("bin", "sub"), 0755)
	stamp := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, f := range []string{"tool", "other", filepath.Join("bin", "tool"), filepath.Join("bin", "sub", "x")} {
		os.WriteFile(f, nil, 0755)
		os.Chtimes(f, stamp, stamp)
	}

	for _, tt := range []struct {
		to   string
		want bool // true: found the file and got its mtime
	}{
		{"", true},                               // ./tool
		{"bin", true},                            // folder name without slash: bin/tool
		{filepath.Join(dir, "bin"), true},        // folder path: bin/tool
		{"other", true},                          // plain name: ./other
		{filepath.Join("bin", "sub", "x"), true}, // file path
		{"missing", false},
	} {
		got := bintime("tool", tt.to)
		if got.Equal(stamp) != tt.want {
			t.Errorf("bintime(tool, %q) = %v, want found=%v", tt.to, got, tt.want)
		}
	}
}

func TestIsGithubUrl(t *testing.T) {
	for s, want := range map[string]bool{
		"https://github.com/foo/bar.js": true,
		"github.com/foo/bar.git/":       true,
		"https://github.com/foo/bar":    true,
		"https://example.com/foo/bar":   false,
		"https://github.com/foo/bar/x":  false,
	} {
		if IsGithubUrl(s) != want {
			t.Errorf("IsGithubUrl(%q) != %v", s, want)
		}
	}
	var o Flags
	if _, tool := getFinder("https://github.com/foo/bar.js.git", &o); tool != "bar.js" {
		t.Errorf("tool = %q, want bar.js", tool)
	}
}

func TestLocalDirIsNotLocalFile(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	os.MkdirAll(filepath.Join("user", "repo"), 0755)
	var o Flags
	if f, _ := getFinder("user/repo", &o); f == nil {
		t.Fatal("no finder")
	} else if _, ok := f.(*GithubAssetFinder); !ok {
		t.Errorf("got %T, want *GithubAssetFinder", f)
	}
}

func chdir(t *testing.T, dir string) {
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
}
