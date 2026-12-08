package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isolate points the installed-packages database at a temp home and returns
// a scratch directory to install into.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, ".config"))
	t.Setenv("EGET_BIN", "")
	return t.TempDir()
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0755); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func record(t *testing.T, target, tool string, files, dirs []string) {
	t.Helper()
	if err := recordInstallation(target, "https://example.com/"+tool+".tar.gz", tool, Flags{}, files, dirs); err != nil {
		t.Fatal(err)
	}
}

func tracked(t *testing.T, key string) bool {
	t.Helper()
	cfg, err := loadInstalledConfig()
	if err != nil {
		t.Fatal(err)
	}
	_, ok := cfg.Installed[key]
	return ok
}

// An --all install into a fresh --to directory: a binary, an accompanying
// directory tree, and a stray temp file. Removal deletes all of it, including
// the directories eget created, and stops tracking the package.
func TestRemoveDeletesAllTraces(t *testing.T) {
	dir := isolate(t)
	opt := filepath.Join(dir, "opt", "nvim")
	bin := filepath.Join(opt, "nvim")
	share := filepath.Join(opt, "share")
	touch(t, bin)
	touch(t, filepath.Join(share, "runtime", "init.lua"))
	touch(t, bin+".eget-tmp")
	record(t, "neovim/neovim", "nvim", []string{bin, share}, []string{opt, filepath.Join(dir, "opt")})

	var out bytes.Buffer
	if err := removeTarget("neovim/neovim", false, &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{bin, bin + ".eget-tmp", share, opt, filepath.Join(dir, "opt")} {
		if exists(p) {
			t.Errorf("%s still exists", p)
		}
	}
	if !exists(dir) {
		t.Error("removed a directory eget did not create")
	}
	if tracked(t, "neovim/neovim") {
		t.Error("package still tracked")
	}
}

// Directories eget created are kept if they hold anything else.
func TestRemoveKeepsNonEmptyCreatedDirs(t *testing.T) {
	dir := isolate(t)
	bindir := filepath.Join(dir, "bin")
	bin := filepath.Join(bindir, "fzf")
	other := filepath.Join(bindir, "other")
	touch(t, bin)
	touch(t, other)
	record(t, "junegunn/fzf", "fzf", []string{bin}, []string{bindir})

	if err := removeTarget("junegunn/fzf", false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if exists(bin) {
		t.Error("binary not removed")
	}
	if !exists(other) {
		t.Error("removed an unrelated file")
	}
}

func TestRemoveLookup(t *testing.T) {
	for name, target := range map[string]func(dir string) string{
		"repo":      func(string) string { return "junegunn/fzf" },
		"url":       func(string) string { return "https://github.com/junegunn/fzf" },
		"tool":      func(string) string { return "fzf" },
		"file name": func(string) string { return "fzf-tmux" },
		"path":      func(dir string) string { return filepath.Join(dir, "fzf-tmux") },
	} {
		t.Run(name, func(t *testing.T) {
			dir := isolate(t)
			bin, extra := filepath.Join(dir, "fzf"), filepath.Join(dir, "fzf-tmux")
			touch(t, bin)
			touch(t, extra)
			record(t, "junegunn/fzf", "fzf", []string{bin, extra}, nil)

			if err := removeTarget(target(dir), false, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			if exists(bin) || exists(extra) {
				t.Error("files not removed")
			}
			if tracked(t, "junegunn/fzf") {
				t.Error("package still tracked")
			}
		})
	}
}

// Relative paths (recorded by older versions) are resolved and stored
// absolute, so removal works from any directory.
func TestRecordStoresAbsolutePaths(t *testing.T) {
	dir := isolate(t)
	t.Chdir(dir)
	touch(t, filepath.Join(dir, "fzf"))
	record(t, "junegunn/fzf", "fzf", []string{"fzf"}, nil)

	t.Chdir(t.TempDir())
	if err := removeTarget("junegunn/fzf", false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "fzf")) {
		t.Error("binary not removed")
	}
}

// Reinstalling keeps files from the previous install that are still on disk
// (e.g. a versioned directory left behind by an upgrade) and forgets the ones
// that are gone.
func TestRecordMergesPreviousInstall(t *testing.T) {
	dir := isolate(t)
	old, gone, cur := filepath.Join(dir, "tool-v1"), filepath.Join(dir, "deleted"), filepath.Join(dir, "tool-v2")
	touch(t, filepath.Join(old, "tool"))
	touch(t, cur)
	record(t, "o/tool", "tool", []string{old, gone}, nil)
	record(t, "o/tool", "tool", []string{cur}, nil)

	cfg, _ := loadInstalledConfig()
	got := strings.Join(cfg.Installed["o/tool"].ExtractedFiles, ",")
	if want := cur + "," + old; got != want {
		t.Fatalf("extracted files = %s, want %s", got, want)
	}

	if err := removeTarget("o/tool", false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if exists(old) || exists(cur) {
		t.Error("files not removed")
	}
}

func TestRemoveDryRun(t *testing.T) {
	dir := isolate(t)
	bin := filepath.Join(dir, "fzf")
	touch(t, bin)
	touch(t, bin+".eget-tmp")
	record(t, "junegunn/fzf", "fzf", []string{bin}, nil)

	var out bytes.Buffer
	if err := removeTarget("fzf", true, &out); err != nil {
		t.Fatal(err)
	}
	if !exists(bin) || !exists(bin+".eget-tmp") || !tracked(t, "junegunn/fzf") {
		t.Error("dry run changed something")
	}
	if !strings.Contains(out.String(), "Would remove `"+bin+"`") {
		t.Errorf("unexpected output: %s", out.String())
	}
}

func TestRemoveAmbiguousName(t *testing.T) {
	dir := isolate(t)
	a, b := filepath.Join(dir, "a", "tool"), filepath.Join(dir, "b", "tool")
	touch(t, a)
	touch(t, b)
	record(t, "a/tool", "tool", []string{a}, nil)
	record(t, "b/tool", "tool", []string{b}, nil)

	err := removeTarget("tool", false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "a/tool, b/tool") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	if !exists(a) || !exists(b) {
		t.Error("removed files despite ambiguity")
	}
}

// Protected paths are never deleted; the package stays tracked with what is
// left so the user can sort it out and retry.
func TestRemoveRefusesProtectedPaths(t *testing.T) {
	dir := isolate(t)
	home, _ := os.UserHomeDir()
	bin := filepath.Join(dir, "tool")
	touch(t, bin)
	touch(t, filepath.Join(home, "keep"))
	record(t, "o/tool", "tool", []string{bin, home}, nil)

	if err := removeTarget("o/tool", false, &bytes.Buffer{}); err == nil {
		t.Fatal("expected an error")
	}
	if exists(bin) {
		t.Error("removable file not removed")
	}
	if !exists(filepath.Join(home, "keep")) {
		t.Fatal("deleted the home directory")
	}
	cfg, _ := loadInstalledConfig()
	if files := cfg.Installed["o/tool"].ExtractedFiles; len(files) != 1 || files[0] != home {
		t.Errorf("remaining files = %v", files)
	}
}

// Untracked binaries are removed from $EGET_BIN as before.
func TestRemoveUntracked(t *testing.T) {
	dir := isolate(t)
	t.Setenv("EGET_BIN", dir)
	bin := filepath.Join(dir, "manual")
	touch(t, bin)

	if err := removeTarget("manual", false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if exists(bin) {
		t.Error("binary not removed")
	}
	if err := removeTarget("manual", false, &bytes.Buffer{}); err == nil {
		t.Error("expected an error removing a missing file")
	}
}

func TestNormalizeRepoName(t *testing.T) {
	for in, want := range map[string]string{
		"junegunn/fzf":                                                 "junegunn/fzf",
		"github.com/junegunn/fzf":                                      "junegunn/fzf",
		"https://github.com/junegunn/fzf":                              "junegunn/fzf",
		"https://github.com/junegunn/fzf/":                             "junegunn/fzf",
		"https://github.com/junegunn/fzf.git":                          "junegunn/fzf",
		"https://github.com/junegunn/fzf/releases/download/v1/fzf.tgz": "junegunn/fzf",
	} {
		if got := normalizeRepoName(in); got != want {
			t.Errorf("normalizeRepoName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A binary inside an extracted directory (bin/nvim in a bundle installed with
// --all) identifies the package, and so does the repository name.
func TestRemoveByBundledExecutable(t *testing.T) {
	for _, target := range []string{"nvim", "neovim"} {
		t.Run(target, func(t *testing.T) {
			dir := isolate(t)
			bindir, share := filepath.Join(dir, "bin"), filepath.Join(dir, "share")
			touch(t, filepath.Join(bindir, "nvim"))
			touch(t, filepath.Join(share, "README"))
			record(t, "neovim/neovim", "", []string{bindir, share}, nil)

			if err := removeTarget(target, false, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			if exists(bindir) || exists(share) {
				t.Error("bundle not removed")
			}
		})
	}
}

// Non-executable files inside a bundle do not identify it.
func TestRemoveIgnoresBundledDataFiles(t *testing.T) {
	dir := isolate(t)
	t.Chdir(dir)
	share := filepath.Join(dir, "share")
	touch(t, filepath.Join(share, "README"))
	os.Chmod(filepath.Join(share, "README"), 0644)
	record(t, "neovim/neovim", "", []string{share}, nil)

	if err := removeTarget("README", false, &bytes.Buffer{}); err == nil {
		t.Fatal("expected README not to match the package")
	}
	if !exists(share) {
		t.Error("bundle removed")
	}
}

func TestParseReleaseURL(t *testing.T) {
	repo, tag, ok := parseReleaseURL("https://github.com/sharkdp/bat/releases/download/v0.27.0/bat-v0.27.0-aarch64-apple-darwin.tar.gz")
	if !ok || repo != "sharkdp/bat" || tag != "v0.27.0" {
		t.Errorf("got %q %q %v", repo, tag, ok)
	}
	for _, u := range []string{"https://example.com/x.tar.gz", "https://github.com/a/b/archive/v1.tar.gz", "https://github.com/a/b"} {
		if _, _, ok := parseReleaseURL(u); ok {
			t.Errorf("parseReleaseURL(%q) should fail", u)
		}
	}
}
