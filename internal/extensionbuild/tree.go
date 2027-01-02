package extensionbuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/klauspost/compress/zstd"
)

// Image classes by the top-level directory their files live under. A sysext
// carries /usr and /opt, a confext /etc.
const (
	sysextClass  = "sysext"
	confextClass = "confext"
)

func classOf(name string) (string, error) {
	class, ok := extensionrecord.ClassOf(name)
	if !ok {
		return "", fmt.Errorf("%s is outside /usr, /opt and /etc", "/"+name)
	}
	return string(class), nil
}

type item struct {
	mode   fs.FileMode
	size   int64
	link   string
	origin string
	// source names the recipe source an install entry takes the file from,
	// and is empty for every other path.
	source string
	open   func() (io.ReadCloser, error)
	// sha1 and sha256 are the hex digests of a regular file's contents as
	// writeTar wrote them.
	sha1, sha256 string
}

// tree is a set of slash-separated paths without a leading slash, each with
// the only metadata an image carries: type, executable bit, and contents.
type tree map[string]item

// add records one path. rootfs/ and a build script both name the directories
// they put files in, so a directory is shared and anything else has one
// provider.
func (t tree) add(name string, e item) error {
	if previous, exists := t[name]; exists {
		if previous.mode.IsDir() && e.mode == previous.mode {
			return nil
		}
		return fmt.Errorf("%s is provided by both %s and %s", "/"+name, previous.origin, e.origin)
	}
	t[name] = e
	return nil
}

// complete adds the directories above every path, and rejects a path that is
// both a file and a directory.
func (t tree) complete() error {
	for name := range t {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			switch existing, ok := t[dir]; {
			case !ok:
				t[dir] = item{mode: fs.ModeDir | 0o755, origin: "its contents"}
			case !existing.mode.IsDir():
				return fmt.Errorf("%s is provided by %s but is the parent of %s", "/"+dir, existing.origin, "/"+name)
			}
		}
	}
	return nil
}

// writeTar writes the tree as the stream mkfs.erofs reads. Names sort so that
// a directory precedes its contents, and headers carry no owner, time or
// extended attribute. It records the digests of every regular file it writes.
func (t tree) writeTar(w io.Writer) error {
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	names := make([]string, 0, len(t))
	for name := range t {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		e := t[name]
		header := &tar.Header{Name: name, Mode: int64(e.mode.Perm())}
		switch {
		case e.mode.IsDir():
			header.Typeflag = tar.TypeDir
		case e.mode&fs.ModeSymlink != 0:
			header.Typeflag, header.Linkname = tar.TypeSymlink, e.link
		default:
			header.Typeflag, header.Size = tar.TypeReg, e.size
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		sum1, sum256 := sha1.New(), sha256.New()
		if err := copyContents(io.MultiWriter(tw, sum1, sum256), e); err != nil {
			return fmt.Errorf("read %s from %s: %w", "/"+name, e.origin, err)
		}
		e.sha1, e.sha256 = hex.EncodeToString(sum1.Sum(nil)), hex.EncodeToString(sum256.Sum(nil))
		t[name] = e
	}
	return tw.Close()
}

func copyContents(w io.Writer, e item) error {
	body, err := e.open()
	if err != nil {
		return err
	}
	defer body.Close()
	written, err := io.Copy(w, body)
	if err != nil {
		return err
	}
	if written != e.size {
		return fmt.Errorf("read %d bytes, expected %d", written, e.size)
	}
	return nil
}

// fileMode keeps only whether a file is executable. The set-user-ID,
// set-group-ID and sticky bits have no place in an extension.
func fileMode(mode fs.FileMode) (fs.FileMode, error) {
	if mode&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return 0, errors.New("set-user-ID, set-group-ID and sticky modes are not allowed")
	}
	if mode.Perm()&0o111 != 0 {
		return 0o755, nil
	}
	return 0o644, nil
}

// addRootfs adds the files under the recipe's rootfs directory, which may be
// absent.
func (t tree) addRootfs(dir string) error {
	err := t.addDirectory(dir, "", func(relative string) string { return filepath.Join(RootfsDirectory, relative) },
		fmt.Sprintf("; put files under %s/usr, %s/opt or %s/etc", RootfsDirectory, RootfsDirectory, RootfsDirectory))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// addCompiled adds what the build script installed into dir, its DESTDIR.
func (t tree) addCompiled(script *Script, dir string) error {
	err := t.addDirectory(dir, script.Sources[0], func(relative string) string { return script.Script + " (DESTDIR/" + filepath.ToSlash(relative) + ")" },
		"; install only into the extension's paths")
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s has not run: %w", script.Script, err)
	}
	return err
}

// addDirectory adds the files under dir, each with the path it has below dir.
// origin names a file in errors and in the SBOM, and hint completes the refusal
// of a path that no image holds.
func (t tree) addDirectory(dir, source string, originOf func(relative string) string, hint string) error {
	return walkDirectory(dir, func(name, location string, d fs.DirEntry) error {
		origin := originOf(filepath.FromSlash(name))
		if _, err := classOf(name); err != nil {
			return fmt.Errorf("%s: %w%s", origin, err, hint)
		}
		e, err := readItem(location, d)
		if err != nil {
			return fmt.Errorf("%s: %w", origin, err)
		}
		if path.IsAbs(e.link) || filepath.IsAbs(e.link) {
			return fmt.Errorf("%s: symbolic link target %q must be relative", origin, e.link)
		}
		e.origin = origin
		if e.mode.IsRegular() {
			e.source = source
		}
		return t.add(name, e)
	})
}

// walkDirectory calls visit for everything under dir, in a fixed order, with
// its slash-separated path below dir. It never follows a symbolic link, so
// nothing outside the directory is visited.
func walkDirectory(dir string, visit func(name, location string, d fs.DirEntry) error) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return filepath.WalkDir(dir, func(location string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(dir, location)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		return visit(filepath.ToSlash(relative), location, d)
	})
}

// readItem returns what an image or a fingerprint holds of one entry: its type,
// its executable bit and its contents or link target.
func readItem(location string, d fs.DirEntry) (item, error) {
	switch {
	case d.IsDir():
		return item{mode: fs.ModeDir | 0o755}, nil
	case d.Type()&fs.ModeSymlink != 0:
		target, err := os.Readlink(location)
		if err != nil {
			return item{}, err
		}
		return item{mode: fs.ModeSymlink | 0o777, link: target}, nil
	case d.Type().IsRegular():
		info, err := d.Info()
		if err != nil {
			return item{}, err
		}
		mode, err := fileMode(info.Mode())
		if err != nil {
			return item{}, err
		}
		return item{mode: mode, size: info.Size(), open: func() (io.ReadCloser, error) { return os.Open(location) }}, nil
	default:
		return item{}, errors.New("only directories, regular files and symbolic links can be part of an extension")
	}
}

// addInstall adds the file an install entry names, from a source already
// fetched to file. With member set, the source is a tar archive, optionally
// gzip- or zstd-compressed, and the file is that member.
func (t tree) addInstall(source, member, to, file string) error {
	name := strings.TrimPrefix(to, "/")
	if !path.IsAbs(to) || path.Clean(to) != to {
		return fmt.Errorf("install to %q must be a clean absolute path", to)
	}
	if _, err := classOf(name); err != nil {
		return fmt.Errorf("install to %q: %w", to, err)
	}
	origin := "install from " + source

	if member == "" {
		info, err := os.Stat(file)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if programDirectory(path.Dir(to)) {
			mode = 0o755
		}
		return t.add(name, item{mode: mode, size: info.Size(), origin: origin, source: source, open: func() (io.ReadCloser, error) { return os.Open(file) }})
	}

	header, err := findMember(file, member)
	if err != nil {
		return fmt.Errorf("install from %q: %w", source, err)
	}
	mode, err := fileMode(header.FileInfo().Mode())
	if err != nil {
		return fmt.Errorf("install from %q: %s: %w", source, member, err)
	}
	return t.add(name, item{mode: mode, size: header.Size, origin: origin, source: source, open: func() (io.ReadCloser, error) {
		return openMember(file, member)
	}})
}

// programDirectory reports whether dir is where a private prefix holds its
// programs. A raw source installed there is made executable, because the
// download carries no mode.
func programDirectory(dir string) bool {
	rest, ok := strings.CutPrefix(dir, "/"+extensionrecord.PrefixRoot+"/")
	_, sub, _ := strings.Cut(rest, "/")
	first, _, _ := strings.Cut(sub, "/")
	return ok && (sub == "bin" || sub == "sbin" || first == "libexec")
}

var (
	gzipMagic = []byte{0x1f, 0x8b}
	zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}
	// Compressions a tar source may use that this build does not read.
	unsupportedMagic = map[string][]byte{
		"xz":    {0xfd, '7', 'z', 'X', 'Z', 0},
		"bzip2": []byte("BZh"),
	}
)

// openArchive returns the tar stream of a plain, gzip-compressed or
// zstd-compressed archive.
func openArchive(file string) (*tar.Reader, io.Closer, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, err
	}
	head := make([]byte, 6)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, nil, err
	}
	for name, magic := range unsupportedMagic {
		if bytes.HasPrefix(head, magic) {
			f.Close()
			return nil, nil, fmt.Errorf("the archive is %s-compressed; only plain, gzip-compressed and zstd-compressed tar archives are read", name)
		}
	}
	if bytes.HasPrefix(head, gzipMagic) {
		zr, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		return tar.NewReader(zr), multiCloser{zr, f}, nil
	}
	if bytes.HasPrefix(head, zstdMagic) {
		// A single decoder goroutine is enough for a sequential tar read.
		zr, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		decoded := zr.IOReadCloser()
		return tar.NewReader(decoded), multiCloser{decoded, f}, nil
	}
	return tar.NewReader(f), f, nil
}

type multiCloser []io.Closer

func (m multiCloser) Close() error {
	var err error
	for _, c := range m {
		err = errors.Join(err, c.Close())
	}
	return err
}

func seek(file, member string) (*tar.Reader, io.Closer, *tar.Header, error) {
	reader, closer, err := openArchive(file)
	if err != nil {
		return nil, nil, nil, err
	}
	want := strings.TrimPrefix(path.Clean(member), "/")
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			closer.Close()
			return nil, nil, nil, fmt.Errorf("the archive has no member %q", member)
		}
		if err != nil {
			closer.Close()
			return nil, nil, nil, fmt.Errorf("read archive: %w", err)
		}
		if path.Clean(header.Name) != want {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			closer.Close()
			return nil, nil, nil, fmt.Errorf("archive member %q is not a regular file", member)
		}
		return reader, closer, header, nil
	}
}

func findMember(file, member string) (*tar.Header, error) {
	_, closer, header, err := seek(file, member)
	if err != nil {
		return nil, err
	}
	return header, closer.Close()
}

type memberBody struct {
	io.Reader
	io.Closer
}

func openMember(file, member string) (io.ReadCloser, error) {
	reader, closer, _, err := seek(file, member)
	if err != nil {
		return nil, err
	}
	return memberBody{reader, closer}, nil
}
