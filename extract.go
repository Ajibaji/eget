package main

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/gobwas/glob"
	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// An Extractor reads in some archive data and extracts a particular file from
// it. If there are multiple candidates it returns a list and an error
// explaining what happened.
type Extractor interface {
	Extract(data []byte, multiple bool) (ExtractedFile, []ExtractedFile, error)
}

// An ExtractedFile contains the data, name, and permissions of a file in the
// archive.
type ExtractedFile struct {
	Name        string // name to extract to
	ArchiveName string // name in archive
	mode        fs.FileMode
	Extract     func(to string) error
	Dir         bool
}

// Mode returns the filemode of the extracted file.
func (e ExtractedFile) Mode() fs.FileMode {
	return modeFrom(e.Name, e.mode)
}

func modeFrom(fname string, mode fs.FileMode) fs.FileMode {
	if isExec(fname, mode) {
		return mode | 0111
	}
	return mode
}

// String returns the archive name of this extracted file
func (e ExtractedFile) String() string {
	return e.ArchiveName
}

// A Chooser selects a file. It may list the file as a direct match (should be
// immediately extracted if found), or a possible match (only extract if it is
// the only match, or if the user manually requests it).
type Chooser interface {
	Choose(name string, dir bool, mode fs.FileMode) (direct bool, possible bool)
}

func gunzip(r io.Reader) (io.Reader, error)   { return gzip.NewReader(r) }
func bunzip2(r io.Reader) (io.Reader, error)  { return bzip2.NewReader(r), nil }
func unxz(r io.Reader) (io.Reader, error)     { return xz.NewReader(bufio.NewReader(r)) }
func unzstd(r io.Reader) (io.Reader, error)   { return zstd.NewReader(r) }
func nodecomp(r io.Reader) (io.Reader, error) { return r, nil }

type format struct {
	suffix     string
	decompress DecompFn
}

// checked in order, so ".tar.gz" wins over ".gz"
var tarFormats = []format{
	{".tar.gz", gunzip}, {".tgz", gunzip},
	{".tar.bz2", bunzip2}, {".tbz", bunzip2},
	{".tar.xz", unxz}, {".txz", unxz},
	{".tar.zst", unzstd},
	{".tar", nodecomp},
}

var compressedFormats = []format{
	{".gz", gunzip}, {".bz2", bunzip2}, {".xz", unxz}, {".zst", unzstd},
}

// NewExtractor constructs an extractor for the given archive file using the
// given chooser. Tar archives (optionally compressed) and zip archives are
// searched with the chooser. A single compressed file is decompressed and
// copied, and any other file is copied as is. With no tool name, a single
// file is named after the asset, minus its compression suffix.
func NewExtractor(filename string, tool string, chooser Chooser) Extractor {
	for _, f := range tarFormats {
		if strings.HasSuffix(filename, f.suffix) {
			return &ArchiveExtractor{File: chooser, Ar: NewTarArchive, Decompress: f.decompress}
		}
	}
	if strings.HasSuffix(filename, ".zip") {
		return &ArchiveExtractor{File: chooser, Ar: NewZipArchive}
	}
	decompress, suffix := DecompFn(nodecomp), ""
	for _, f := range compressedFormats {
		if strings.HasSuffix(filename, f.suffix) {
			decompress, suffix = f.decompress, f.suffix
			break
		}
	}
	if tool == "" {
		tool = strings.TrimSuffix(filename, suffix)
	}
	return &SingleFileExtractor{Rename: tool, Name: filename, Decompress: decompress}
}

type ArchiveFn func(data []byte, decomp DecompFn) (Archive, error)
type DecompFn func(r io.Reader) (io.Reader, error)

type ArchiveExtractor struct {
	File       Chooser
	Ar         ArchiveFn
	Decompress DecompFn
}

type link struct {
	newname string
	oldname string
	sym     bool
}

func (l link) Write() error {
	// remove file if it exists already
	os.Remove(l.newname)
	// make parent directories if necessary
	os.MkdirAll(filepath.Dir(l.newname), 0755)

	if l.sym {
		return os.Symlink(l.oldname, l.newname)
	}
	return os.Link(l.oldname, l.newname)
}

func (a *ArchiveExtractor) Extract(data []byte, multiple bool) (ExtractedFile, []ExtractedFile, error) {
	var candidates []ExtractedFile
	var dirs []string

	ar, err := a.Ar(data, a.Decompress)
	if err != nil {
		return ExtractedFile{}, nil, err
	}
	for {
		f, err := ar.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ExtractedFile{}, nil, fmt.Errorf("extract: %w", err)
		}
		var hasdir bool
		for _, d := range dirs {
			if strings.HasPrefix(f.Name, d) {
				hasdir = true
				break
			}
		}
		if hasdir {
			continue
		}
		direct, possible := a.File.Choose(f.Name, f.Dir(), f.Mode)
		if direct || possible {
			name := rename(f.Name, f.Name)

			fdata, err := ar.ReadAll()
			if err != nil {
				return ExtractedFile{}, nil, fmt.Errorf("extract: %w", err)
			}

			var extract func(to string) error
			if !f.Dir() {
				extract = func(to string) error {
					return writeFile(fdata, to, modeFrom(name, f.Mode))
				}
			} else {
				dirs = append(dirs, f.Name)
				extract = func(to string) error {
					ar, err := a.Ar(data, a.Decompress)
					if err != nil {
						return err
					}
					var links []link
					for {
						subf, err := ar.Next()
						if err == io.EOF {
							break
						} else if err != nil {
							return fmt.Errorf("extract: %w", err)
						} else if !strings.HasPrefix(subf.Name, f.Name) {
							continue
						}
						dest, err := safeJoin(to, subf.Name[len(f.Name):])
						if err != nil {
							return fmt.Errorf("extract: %w", err)
						}
						if subf.Dir() {
							os.MkdirAll(dest, 0755)
							continue
						} else if subf.Type == TypeLink || subf.Type == TypeSymlink {
							newname := dest
							oldname := subf.LinkName
							if subf.Type == TypeLink {
								// tar hard link targets are archive paths, not paths relative to the link
								oldname, err = safeJoin(to, strings.TrimPrefix(subf.LinkName, f.Name))
								if err != nil {
									return fmt.Errorf("extract: %w", err)
								}
							}
							links = append(links, link{
								newname: newname,
								oldname: oldname,
								sym:     subf.Type == TypeSymlink,
							})
							continue
						}

						fdata, err := ar.ReadAll()
						if err != nil {
							return fmt.Errorf("extract: %w", err)
						}
						err = writeFile(fdata, dest, subf.Mode)
						if err != nil {
							return fmt.Errorf("extract: %w", err)
						}
					}
					for _, l := range links {
						if err := l.Write(); err != nil {
							return fmt.Errorf("extract: %w", err)
						}
					}
					return nil
				}
			}

			ef := ExtractedFile{
				Name:        name,
				ArchiveName: f.Name,
				mode:        f.Mode,
				Extract:     extract,
				Dir:         f.Dir(),
			}
			if direct && !multiple {
				return ef, nil, nil
			}
			candidates = append(candidates, ef)
		}
	}
	if len(candidates) == 1 {
		return candidates[0], nil, nil
	} else if len(candidates) == 0 {
		return ExtractedFile{}, candidates, fmt.Errorf("target %v not found in archive", a.File)
	}
	return ExtractedFile{}, candidates, fmt.Errorf("%d candidates for target %v found", len(candidates), a.File)
}

// safeJoin joins an archive entry path onto dir, rejecting paths that escape dir.
func safeJoin(dir, rel string) (string, error) {
	c := filepath.Clean(filepath.FromSlash(rel))
	if c == ".." || strings.HasPrefix(c, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe path in archive: %s", rel)
	}
	return filepath.Join(dir, c), nil
}

// SingleFileExtractor extracts files called 'Name' after decompressing the
// file with 'Decompress'.
type SingleFileExtractor struct {
	Rename     string
	Name       string
	Decompress DecompFn
}

func (sf *SingleFileExtractor) Extract(data []byte, multiple bool) (ExtractedFile, []ExtractedFile, error) {
	name := rename(sf.Name, sf.Rename)
	return ExtractedFile{
		Name:        name,
		ArchiveName: sf.Name,
		mode:        0666,
		Extract: func(to string) error {
			r := bytes.NewReader(data)
			dr, err := sf.Decompress(r)
			if err != nil {
				return err
			}

			decdata, err := io.ReadAll(dr)
			if err != nil {
				return err
			}
			return writeFile(decdata, to, modeFrom(name, 0666))
		},
	}, nil, nil
}

// attempt to rename 'file' to an appropriate executable name
func rename(file string, nameguess string) string {
	if isDefinitelyNotExec(file) {
		return file
	}

	var rename string
	if strings.HasSuffix(file, ".appimage") {
		// remove the .appimage extension
		rename = file[:len(file)-len(".appimage")]
	} else if strings.HasSuffix(file, ".exe") {
		// directly use xxx.exe
		rename = file
	} else {
		// otherwise use the rename guess
		rename = nameguess
	}
	return rename
}

// A BinaryChooser selects executable files. If the executable file has the
// name 'Tool' it is considered a direct match. If the file is only executable,
// it is a possible match.
type BinaryChooser struct {
	Tool string
}

func (b *BinaryChooser) Choose(name string, dir bool, mode fs.FileMode) (bool, bool) {
	if dir {
		return false, false
	}

	fmatch := filepath.Base(name) == b.Tool ||
		filepath.Base(name) == b.Tool+".exe" ||
		filepath.Base(name) == b.Tool+".appimage"

	possible := !mode.IsDir() && isExec(name, mode.Perm())
	return fmatch && possible, possible
}

func (b *BinaryChooser) String() string {
	return fmt.Sprintf("exe `%s`", b.Tool)
}

func isDefinitelyNotExec(file string) bool {
	// file is definitely not executable if it is .deb, .1, or .txt
	return strings.HasSuffix(file, ".deb") || strings.HasSuffix(file, ".1") ||
		strings.HasSuffix(file, ".txt")
}

func isExec(file string, mode os.FileMode) bool {
	if isDefinitelyNotExec(file) {
		return false
	}

	// file is executable if it is one of the following:
	// *.exe, *.appimage, no extension, executable file permissions
	return strings.HasSuffix(file, ".exe") ||
		strings.HasSuffix(file, ".appimage") ||
		!strings.Contains(file, ".") ||
		mode&0111 != 0
}

type GlobChooser struct {
	expr string
	g    glob.Glob
	all  bool
}

func NewGlobChooser(gl string) (*GlobChooser, error) {
	g, err := glob.Compile(gl, '/')
	return &GlobChooser{
		g:    g,
		expr: gl,
		all:  gl == "*" || gl == "/",
	}, err
}

func (gc *GlobChooser) Choose(name string, dir bool, mode fs.FileMode) (bool, bool) {
	if gc.all {
		return true, true
	}
	if len(name) > 0 && name[len(name)-1] == '/' {
		name = name[:len(name)-1]
	}
	return false, gc.g.Match(filepath.Base(name)) || gc.g.Match(name)
}

func (gc *GlobChooser) String() string {
	return fmt.Sprintf("`%s`", gc.expr)
}
