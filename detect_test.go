package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSystemDetector(t *testing.T) {
	assets := []string{
		"https://x/fd-v8.7.0-x86_64-unknown-linux-gnu.tar.gz",
		"https://x/fd-v8.7.0-aarch64-unknown-linux-gnu.tar.gz",
		"https://x/fd-v8.7.0-x86_64-apple-darwin.tar.gz",
		"https://x/fd-v8.7.0-x86_64-pc-windows-msvc.zip",
		"https://x/fd-v8.7.0-x86_64-pc-windows-msvc.zip.sha256",
		"https://x/fd-v8.7.0-x86_64-unknown-linux-gnu.tar.gz.sig",
		"https://x/fd-v8.7.0-x86_64-unknown-linux-gnu.tar.gz.sigstore.json",
		"https://x/fd-v8.7.0-x86_64-unknown-linux-gnu.sbom.json",
		"https://x/fd-v8.7.0-x86_64-apple-darwin.tar.gz.asc",
		"https://x/fd-v8.7.0-x86_64-apple-darwin.tar.gz.pem",
	}
	tests := []struct{ os, arch, want string }{
		{"linux", "amd64", assets[0]},
		{"linux", "arm64", assets[1]},
		{"darwin", "amd64", assets[2]},
		{"windows", "amd64", assets[3]},
	}
	for _, tt := range tests {
		d, err := NewSystemDetector(tt.os, tt.arch)
		if err != nil {
			t.Fatal(err)
		}
		got, cands, err := d.Detect(assets)
		if err != nil || got != tt.want {
			t.Errorf("%s/%s: got %q (candidates %v, err %v), want %q", tt.os, tt.arch, got, cands, err, tt.want)
		}
	}
}

func TestGlobalConfigAppliesToRepos(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eget.toml")
	os.WriteFile(path, []byte(`
[global]
system = "linux/arm64"
file = "*.1"

["a/b"]
target = "out"

["c/d"]
system = "darwin/amd64"
`), 0644)
	t.Setenv("EGET_CONFIG", path)

	config, err := InitializeConfig()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ repo, system, file string }{
		{"a/b", "linux/arm64", "*.1"},
		{"c/d", "darwin/amd64", "*.1"},
		{"x/y", "linux/arm64", "*.1"}, // not in config: global only
	} {
		var o Flags
		if err := SetGlobalOptionsFromConfig(config, &o, CliFlags{}); err != nil {
			t.Fatal(err)
		}
		if err := SetProjectOptionsFromConfig(config, &o, CliFlags{}, tt.repo); err != nil {
			t.Fatal(err)
		}
		if o.System != tt.system || o.ExtractFile != tt.file {
			t.Errorf("%s: got system=%q file=%q, want %q %q", tt.repo, o.System, o.ExtractFile, tt.system, tt.file)
		}
	}
}

func TestPriorityRespectsArch(t *testing.T) {
	d, _ := NewSystemDetector("linux", "arm64")
	got, _, err := d.Detect([]string{"https://x/nvim-x86_64.appimage", "https://x/nvim-linux-arm64.tar.gz"})
	if err != nil || got != "https://x/nvim-linux-arm64.tar.gz" {
		t.Errorf("linux/arm64: got %q, %v", got, err)
	}
	d, _ = NewSystemDetector("linux", "amd64")
	got, _, err = d.Detect([]string{"https://x/nvim.appimage", "https://x/nvim-linux64.tar.gz"})
	if err != nil || got != "https://x/nvim.appimage" {
		t.Errorf("linux/amd64: got %q, %v", got, err)
	}
	d, _ = NewSystemDetector("darwin", "arm64")
	got, _, err = d.Detect([]string{"https://x/App-macos.dmg", "https://x/app-darwin-arm64.tar.gz"})
	if err != nil || got != "https://x/app-darwin-arm64.tar.gz" {
		t.Errorf("darwin/arm64: got %q, %v", got, err)
	}
}

func TestProjectOptionsExpandTilde(t *testing.T) {
	config := &Config{Repositories: map[string]ConfigRepository{"a/b": {Target: "out"}}}
	to, bin := "~/bin", "~/bin/b"
	var o Flags
	if err := SetProjectOptionsFromConfig(config, &o, CliFlags{Output: &to, Binary: &bin}, "a/b"); err != nil {
		t.Fatal(err)
	}
	if o.Output[0] == '~' || o.Binary[0] == '~' {
		t.Errorf("tilde not expanded: output=%q binary=%q", o.Output, o.Binary)
	}
}

func TestGlobalTargetIsDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eget.toml")
	os.WriteFile(path, []byte("[global]\ntarget = \"bin\"\n[\"a/b\"]\n"), 0644)
	t.Setenv("EGET_CONFIG", path)
	config, err := InitializeConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := "bin" + string(filepath.Separator)
	if config.Global.Target != want || config.Repositories["a/b"].Target != want {
		t.Errorf("got global %q repo %q, want %q", config.Global.Target, config.Repositories["a/b"].Target, want)
	}
}
